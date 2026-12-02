// Package orchestrate routes Open WebUI calls to one or more upstream sources.
//
// Two strategies are available:
//
//   - primary_fallback tries sources in the configured order and the first one
//     that answers wins;
//   - random shuffles the order on every request, spreading load and quota
//     across sources.
//
// Both stop at the first non-empty search result set. Fetch is different: it
// keeps asking later sources for the URLs that earlier ones could not deliver,
// so a partial upstream failure still yields as much content as possible.
package orchestrate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/77taibai/openwebui-gateway/internal/provider"
)

// Strategy selects the order sources are tried in.
type Strategy string

// Supported strategies.
const (
	StrategyPrimaryFallback Strategy = "primary_fallback"
	StrategyRandom          Strategy = "random"
)

// Source binds a name to the capabilities it implements. Any capability may be
// nil when the source does not support that operation.
type Source struct {
	Name     string
	Searcher provider.Searcher
	Fetcher  provider.Fetcher
	// ImageGenerator creates images from a prompt.
	ImageGenerator provider.ImageGenerator
	// ImageEditor modifies existing images.
	ImageEditor provider.ImageEditor
}

// Options controls routing behaviour and per-attempt timeouts.
type Options struct {
	// Strategy selects the source order. The zero value means primary_fallback.
	Strategy Strategy
	// SearchTimeout bounds a single source's search attempt.
	SearchTimeout time.Duration
	// FetchTimeout bounds a single source's fetch attempt for one batch.
	FetchTimeout time.Duration
	// ImageTimeout bounds a single source's image attempt.
	ImageTimeout time.Duration
	// MaxResultsPerSource caps how many hits a single source may return.
	// Zero means no cap.
	MaxResultsPerSource int
}

// Orchestrator applies a routing strategy across the configured sources.
type Orchestrator struct {
	sources []Source
	opts    Options
	log     *slog.Logger
	// pick orders returns the source indexes to try for one request.
	pick func(n int) []int
}

// New returns an orchestrator over sources.
func New(sources []Source, opts Options, log *slog.Logger) *Orchestrator {
	if log == nil {
		log = slog.Default()
	}
	if opts.Strategy == "" {
		opts.Strategy = StrategyPrimaryFallback
	}

	o := &Orchestrator{sources: sources, opts: opts, log: log}
	switch opts.Strategy {
	case StrategyRandom:
		o.pick = shuffled
	default:
		o.pick = inOrder
	}
	return o
}

// Sources returns the configured source names in order.
func (o *Orchestrator) Sources() []string {
	out := make([]string, 0, len(o.sources))
	for _, s := range o.sources {
		out = append(out, s.Name)
	}
	return out
}

// Strategy returns the active routing strategy.
func (o *Orchestrator) Strategy() Strategy { return o.opts.Strategy }

// inOrder returns 0..n-1.
func inOrder(n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = i
	}
	return out
}

// shuffled returns a random permutation of 0..n-1.
func shuffled(n int) []int {
	return rand.Perm(n)
}

// Search queries sources in strategy order until one returns results.
func (o *Orchestrator) Search(ctx context.Context, req provider.SearchRequest) ([]provider.Result, error) {
	if strings.TrimSpace(req.Query) == "" {
		return nil, errors.New("search query is empty")
	}

	var attempted []string
	var lastErr error
	for _, idx := range o.pick(len(o.sources)) {
		src := o.sources[idx]
		if src.Searcher == nil {
			continue
		}
		attempted = append(attempted, src.Name)

		results, err := o.searchOne(ctx, src, req)
		if err != nil {
			lastErr = err
			if ctx.Err() != nil {
				break
			}
			continue
		}
		results = dedupe(results)
		if len(results) == 0 {
			continue
		}
		if req.Count > 0 && len(results) > req.Count {
			results = results[:req.Count]
		}
		return results, nil
	}

	if len(attempted) == 0 {
		return nil, errors.New("no configured source supports search")
	}
	if lastErr != nil && ctx.Err() == nil {
		return nil, fmt.Errorf("all sources failed (tried %s): %w", strings.Join(attempted, ", "), lastErr)
	}
	return nil, nil
}

func (o *Orchestrator) searchOne(ctx context.Context, src Source, req provider.SearchRequest) ([]provider.Result, error) {
	attemptCtx, cancel := o.attemptContext(ctx, o.opts.SearchTimeout)
	defer cancel()

	start := time.Now()
	results, err := src.Searcher.Search(attemptCtx, req)
	elapsed := time.Since(start)

	if err != nil {
		o.log.Warn("search source failed",
			"source", src.Name,
			"query", req.Query,
			"duration", elapsed.Round(time.Millisecond),
			"error", err,
		)
		return nil, wrapSourceError(src.Name, err)
	}

	o.log.Info("search source answered",
		"source", src.Name,
		"query", req.Query,
		"results", len(results),
		"duration", elapsed.Round(time.Millisecond),
	)

	if o.opts.MaxResultsPerSource > 0 && len(results) > o.opts.MaxResultsPerSource {
		results = results[:o.opts.MaxResultsPerSource]
	}
	return results, nil
}

// Fetch returns content for req.URLs, asking later sources only for the URLs
// that earlier sources did not return.
func (o *Orchestrator) Fetch(ctx context.Context, req provider.FetchRequest) ([]provider.Document, error) {
	pending := make([]string, 0, len(req.URLs))
	seen := make(map[string]struct{}, len(req.URLs))
	for _, u := range req.URLs {
		if u == "" {
			continue
		}
		if _, dup := seen[u]; dup {
			continue
		}
		seen[u] = struct{}{}
		pending = append(pending, u)
	}
	if len(pending) == 0 {
		return nil, nil
	}

	var (
		docs      []provider.Document
		filled    = make(map[string]struct{}, len(pending))
		attempted []string
		lastErr   error
	)

	for _, idx := range o.pick(len(o.sources)) {
		if len(pending) == 0 {
			break
		}
		src := o.sources[idx]
		if src.Fetcher == nil {
			continue
		}
		attempted = append(attempted, src.Name)

		got, err := o.fetchOne(ctx, src, provider.FetchRequest{URLs: pending, Caller: req.Caller})
		if err != nil {
			lastErr = err
			if ctx.Err() != nil {
				break
			}
			continue
		}

		for _, doc := range got {
			if _, dup := filled[doc.URL]; dup {
				continue
			}
			filled[doc.URL] = struct{}{}
			docs = append(docs, doc)
		}

		remaining := pending[:0]
		for _, u := range pending {
			if _, ok := filled[u]; !ok {
				remaining = append(remaining, u)
			}
		}
		pending = remaining
	}

	if len(pending) > 0 {
		o.log.Warn("fetch finished with missing pages",
			"missing", len(pending),
			"urls", pending,
			"last_error", lastErr,
		)
	}
	if len(docs) == 0 {
		if len(attempted) == 0 {
			return nil, errors.New("no configured source supports fetch")
		}
		if lastErr != nil && ctx.Err() == nil {
			return nil, fmt.Errorf("all sources failed (tried %s): %w", strings.Join(attempted, ", "), lastErr)
		}
	}
	return docs, nil
}

func (o *Orchestrator) fetchOne(ctx context.Context, src Source, req provider.FetchRequest) ([]provider.Document, error) {
	attemptCtx, cancel := o.attemptContext(ctx, o.opts.FetchTimeout)
	defer cancel()

	start := time.Now()
	docs, err := src.Fetcher.Fetch(attemptCtx, req)
	elapsed := time.Since(start)

	if err != nil {
		o.log.Warn("fetch source failed",
			"source", src.Name,
			"urls", len(req.URLs),
			"duration", elapsed.Round(time.Millisecond),
			"error", err,
		)
		return nil, wrapSourceError(src.Name, err)
	}

	o.log.Info("fetch source answered",
		"source", src.Name,
		"requested", len(req.URLs),
		"pages", len(docs),
		"duration", elapsed.Round(time.Millisecond),
	)
	return docs, nil
}

func (o *Orchestrator) attemptContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, timeout)
}

// Generate creates an image, trying sources in strategy order until one
// returns at least one image. An error or an empty result set moves on to the
// next source, the same way search does.
func (o *Orchestrator) Generate(ctx context.Context, req provider.ImageRequest) ([]provider.ImageResult, error) {
	return o.runImage(ctx, "generate", req, func(src Source) func(context.Context, provider.ImageRequest) ([]provider.ImageResult, error) {
		if src.ImageGenerator == nil {
			return nil
		}
		return src.ImageGenerator.Generate
	})
}

// Edit modifies an image, trying sources in strategy order until one returns at
// least one image.
func (o *Orchestrator) Edit(ctx context.Context, req provider.ImageRequest) ([]provider.ImageResult, error) {
	return o.runImage(ctx, "edit", req, func(src Source) func(context.Context, provider.ImageRequest) ([]provider.ImageResult, error) {
		if src.ImageEditor == nil {
			return nil
		}
		return src.ImageEditor.Edit
	})
}

// runImage applies the shared fallback rules for image calls. pick returns the
// capability for a source, or nil when that source cannot serve the operation.
func (o *Orchestrator) runImage(
	ctx context.Context,
	op string,
	req provider.ImageRequest,
	pick func(Source) func(context.Context, provider.ImageRequest) ([]provider.ImageResult, error),
) ([]provider.ImageResult, error) {
	if strings.TrimSpace(req.Prompt) == "" {
		return nil, errors.New("image prompt is empty")
	}

	var (
		attempted []string
		lastErr   error
	)
	for _, idx := range o.pick(len(o.sources)) {
		src := o.sources[idx]
		call := pick(src)
		if call == nil {
			continue
		}
		attempted = append(attempted, src.Name)

		results, err := o.imageOne(ctx, src, op, req, call)
		if err != nil {
			lastErr = err
			if ctx.Err() != nil {
				break
			}
			continue
		}
		if len(results) == 0 {
			continue
		}
		return results, nil
	}

	if len(attempted) == 0 {
		return nil, fmt.Errorf("no configured source supports image %s", op)
	}
	if lastErr != nil && ctx.Err() == nil {
		return nil, fmt.Errorf("all sources failed (tried %s): %w", strings.Join(attempted, ", "), lastErr)
	}
	return nil, nil
}

func (o *Orchestrator) imageOne(
	ctx context.Context,
	src Source,
	op string,
	req provider.ImageRequest,
	call func(context.Context, provider.ImageRequest) ([]provider.ImageResult, error),
) ([]provider.ImageResult, error) {
	attemptCtx, cancel := o.attemptContext(ctx, o.opts.ImageTimeout)
	defer cancel()

	start := time.Now()
	results, err := call(attemptCtx, req)
	elapsed := time.Since(start)

	if err != nil {
		o.log.Warn("image source failed",
			"source", src.Name,
			"op", op,
			"duration", elapsed.Round(time.Millisecond),
			"error", err,
		)
		return nil, wrapSourceError(src.Name, err)
	}

	o.log.Info("image source answered",
		"source", src.Name,
		"op", op,
		"images", len(results),
		"duration", elapsed.Round(time.Millisecond),
	)
	return results, nil
}

// wrapSourceError adds the source name unless the error already names it, so
// messages read "tinyfish: ..." instead of "tinyfish: tinyfish: ...".
func wrapSourceError(source string, err error) error {
	if strings.HasPrefix(err.Error(), source+":") {
		return err
	}
	return fmt.Errorf("%s: %w", source, err)
}
func dedupe(in []provider.Result) []provider.Result {
	out := in[:0]
	seen := make(map[string]struct{}, len(in))
	for _, r := range in {
		key := strings.TrimSpace(r.URL)
		if key == "" {
			continue
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, r)
	}
	return out
}
