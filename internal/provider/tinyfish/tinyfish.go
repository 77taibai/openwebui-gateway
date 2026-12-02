// Package tinyfish adapts the TinySearch and TinyFetch APIs to the gateway's
// provider interfaces.
//
// TinySearch is a GET endpoint that returns a fixed page of results and has no
// count parameter, so a request for more hits is served by walking pages.
// TinyFetch accepts at most ten URLs per call, so larger batches are split on
// this side.
package tinyfish

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/77taibai/openwebui-gateway/internal/httpx"
	"github.com/77taibai/openwebui-gateway/internal/keypool"
	"github.com/77taibai/openwebui-gateway/internal/provider"
)

// Name is the identifier used in GATEWAY_SOURCES.
const Name = "tinyfish"

// Canonical endpoints, fixed by the provider's documented API
// (https://docs.tinyfish.ai). They are deliberately not configurable: a
// deployment that silently points somewhere else is both a credentials risk and
// an unexplained failure mode.
const (
	SearchURL = "https://api.search.tinyfish.ai"
	FetchURL  = "https://api.fetch.tinyfish.ai"
)

// Upstream limits.
const (
	// pageSize is the fixed number of hits TinySearch returns per page.
	pageSize = 10
	// maxPage is the highest page index TinySearch accepts.
	maxPage = 10
	// maxFetchURLsPerCall is TinyFetch's per-request URL limit.
	maxFetchURLsPerCall = 10
	// maxDetailChars caps page text forwarded to Open WebUI.
	maxDetailChars = 200_000
)

// Options is the resolved TinyFish configuration.
type Options struct {
	// APIKeys is the key pool. The first usable key is tried first and later
	// keys take over when one is rejected or rate limited.
	APIKeys       []string
	Location      string
	Language      string
	DomainType    string
	Purpose       string
	IncludeDomain []string
	ExcludeDomain []string
	RecencyMin    *int
	AfterDate     string
	BeforeDate    string
	PubYearMin    *int
	PubYearMax    *int
	Format        string
	TTL           *int
	PerURLTimeout *int
	SearchTimeout time.Duration
	FetchTimeout  time.Duration
}

// Provider is a configured TinyFish source.
type Provider struct {
	opts   Options
	client *httpx.Client
	log    *slog.Logger

	// searchURL and fetchURL hold the fixed endpoints. They are fields rather
	// than constants at the call site only so tests can target a local server;
	// New always sets them to the constants above.
	searchURL string
	fetchURL  string
}

// New builds the source from its environment namespace, e.g. TINYFISH_API_KEY.
func New(env provider.Env) (provider.Provider, error) {
	opts := Options{
		APIKeys:       apiKeys(env),
		Location:      env.String("LOCATION", ""),
		Language:      env.String("LANGUAGE", ""),
		DomainType:    env.OneOf("DOMAIN_TYPE", "web", "web", "news", "research_paper"),
		Purpose:       env.String("PURPOSE", ""),
		IncludeDomain: env.JSONList("INCLUDE_DOMAINS", nil, ","),
		ExcludeDomain: env.JSONList("EXCLUDE_DOMAINS", nil, ","),
		RecencyMin:    env.IntPtr("RECENCY_MINUTES"),
		AfterDate:     env.String("AFTER_DATE", ""),
		BeforeDate:    env.String("BEFORE_DATE", ""),
		PubYearMin:    env.IntPtr("PUB_YEAR_MIN"),
		PubYearMax:    env.IntPtr("PUB_YEAR_MAX"),
		Format:        env.OneOf("FETCH_FORMAT", "markdown", "markdown", "html", "json"),
		TTL:           env.IntPtr("FETCH_TTL"),
		PerURLTimeout: env.IntPtr("FETCH_PER_URL_TIMEOUT_MS"),
		SearchTimeout: env.Duration("SEARCH_TIMEOUT", 15*time.Second),
		FetchTimeout:  env.Duration("FETCH_TIMEOUT", 90*time.Second),
	}

	validate(env, opts)

	if err := env.Err(); err != nil {
		return nil, err
	}

	return &Provider{
		opts:      opts,
		client:    httpx.NewClient(max(opts.SearchTimeout, opts.FetchTimeout)),
		log:       slog.Default(),
		searchURL: SearchURL,
		fetchURL:  FetchURL,
	}, nil
}

// apiKeys reads the key pool. A JSON array or a comma-separated list are both
// accepted; duplicates are dropped so a repeated key does not cause a pointless
// retry.
func apiKeys(env provider.Env) []string {
	keys := env.JSONList("API_KEY", nil, ",")
	if len(keys) == 0 {
		env.Addf("%s is required", env.Key("API_KEY"))
		return nil
	}
	out := make([]string, 0, len(keys))
	seen := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, k)
	}
	return out
}

// validate reports contradictory or out-of-range options.
func validate(env provider.Env, opts Options) {
	if opts.RecencyMin != nil && (opts.AfterDate != "" || opts.BeforeDate != "") {
		env.Addf("%s cannot be combined with %s or %s", env.Key("RECENCY_MINUTES"), env.Key("AFTER_DATE"), env.Key("BEFORE_DATE"))
	}
	if opts.RecencyMin != nil && (*opts.RecencyMin < 1 || *opts.RecencyMin > 5_256_000) {
		env.Addf("%s must be between 1 and 5256000", env.Key("RECENCY_MINUTES"))
	}
	if opts.PubYearMin != nil && (*opts.PubYearMin < 0 || *opts.PubYearMin > 9999) {
		env.Addf("%s must be between 0 and 9999", env.Key("PUB_YEAR_MIN"))
	}
	if opts.PubYearMax != nil && (*opts.PubYearMax < 0 || *opts.PubYearMax > 9999) {
		env.Addf("%s must be between 0 and 9999", env.Key("PUB_YEAR_MAX"))
	}
	if opts.PubYearMin != nil && opts.PubYearMax != nil && *opts.PubYearMin > *opts.PubYearMax {
		env.Addf("%s must not be greater than %s", env.Key("PUB_YEAR_MIN"), env.Key("PUB_YEAR_MAX"))
	}
	if opts.AfterDate != "" && opts.BeforeDate != "" && opts.AfterDate > opts.BeforeDate {
		env.Addf("%s must not be later than %s (YYYY-MM-DD)", env.Key("AFTER_DATE"), env.Key("BEFORE_DATE"))
	}
	if (opts.PubYearMin != nil || opts.PubYearMax != nil) && opts.DomainType != "research_paper" {
		env.Addf("%s and %s only apply when %s=research_paper", env.Key("PUB_YEAR_MIN"), env.Key("PUB_YEAR_MAX"), env.Key("DOMAIN_TYPE"))
	}
	if opts.PerURLTimeout != nil && (*opts.PerURLTimeout < 1 || *opts.PerURLTimeout > 110_000) {
		env.Addf("%s must be between 1 and 110000", env.Key("FETCH_PER_URL_TIMEOUT_MS"))
	}
	if opts.TTL != nil && *opts.TTL < 0 {
		env.Addf("%s must not be negative", env.Key("FETCH_TTL"))
	}
	if opts.DomainType == "research_paper" && (opts.RecencyMin != nil || opts.AfterDate != "" || opts.BeforeDate != "") {
		env.Addf("date filters are not supported when %s=research_paper; use %s and %s", env.Key("DOMAIN_TYPE"), env.Key("PUB_YEAR_MIN"), env.Key("PUB_YEAR_MAX"))
	}
	if len(opts.Purpose) > 2000 {
		env.Addf("%s must be at most 2000 characters", env.Key("PURPOSE"))
	}
}

// Name implements provider.Provider.
func (p *Provider) Name() string { return Name }

// Search implements provider.Searcher.
func (p *Provider) Search(ctx context.Context, req provider.SearchRequest) ([]provider.Result, error) {
	want := req.Count
	if want <= 0 {
		want = pageSize
	}

	var out []provider.Result
	for page := 0; page <= maxPage && len(out) < want; page++ {
		hits, err := p.searchPage(ctx, req.Query, page)
		if err != nil {
			if len(out) > 0 {
				break
			}
			return nil, err
		}
		out = append(out, hits...)
		if len(hits) < pageSize {
			break
		}
	}

	if len(out) > want {
		out = out[:want]
	}
	return out, nil
}

func (p *Provider) searchPage(ctx context.Context, query string, page int) ([]provider.Result, error) {
	endpoint, err := url.Parse(p.searchURL)
	if err != nil {
		return nil, fmt.Errorf("tinyfish: invalid search endpoint: %w", err)
	}

	q := endpoint.Query()
	q.Set("query", query)
	if page > 0 {
		q.Set("page", strconv.Itoa(page))
	}
	p.applySearchOptions(q)
	endpoint.RawQuery = q.Encode()

	target := endpoint.String()
	payload, err := keypool.Do(ctx, p.log, Name, "search", p.opts.APIKeys, func(key string) (*apiSearchResponse, error) {
		req, err := httpx.NewRequest(ctx, http.MethodGet, target)
		if err != nil {
			return nil, fmt.Errorf("tinyfish: cannot build search request: %w", err)
		}
		req.Header.Set("X-API-Key", key)
		req.Header.Set("Accept", "application/json")

		var out apiSearchResponse
		if err := httpx.DoJSON(p.client, req, Name, &out); err != nil {
			return nil, err
		}
		return &out, nil
	})
	if err != nil {
		return nil, err
	}

	results := make([]provider.Result, 0, len(payload.Results))
	for _, hit := range payload.Results {
		if strings.TrimSpace(hit.URL) == "" {
			continue
		}
		results = append(results, provider.Result{
			URL:     hit.URL,
			Title:   hit.Title,
			Snippet: hit.Snippet,
		})
	}
	return results, nil
}

func (p *Provider) applySearchOptions(q url.Values) {
	setIf := func(key, value string) {
		if value != "" {
			q.Set(key, value)
		}
	}

	setIf("location", p.opts.Location)
	setIf("language", p.opts.Language)
	setIf("purpose", p.opts.Purpose)
	setIf("after_date", p.opts.AfterDate)
	setIf("before_date", p.opts.BeforeDate)
	if p.opts.DomainType != "" && p.opts.DomainType != "web" {
		q.Set("domain_type", p.opts.DomainType)
	}
	if len(p.opts.IncludeDomain) > 0 {
		q.Set("include_domains", strings.Join(p.opts.IncludeDomain, ","))
	}
	if len(p.opts.ExcludeDomain) > 0 {
		q.Set("exclude_domains", strings.Join(p.opts.ExcludeDomain, ","))
	}
	if p.opts.RecencyMin != nil {
		q.Set("recency_minutes", strconv.Itoa(*p.opts.RecencyMin))
	}
	if p.opts.PubYearMin != nil {
		q.Set("pub_year_min", strconv.Itoa(*p.opts.PubYearMin))
	}
	if p.opts.PubYearMax != nil {
		q.Set("pub_year_max", strconv.Itoa(*p.opts.PubYearMax))
	}
}

// Fetch implements provider.Fetcher.
func (p *Provider) Fetch(ctx context.Context, req provider.FetchRequest) ([]provider.Document, error) {
	if len(req.URLs) == 0 {
		return nil, nil
	}

	var (
		docs    []provider.Document
		lastErr error
	)
	for start := 0; start < len(req.URLs); start += maxFetchURLsPerCall {
		end := min(start+maxFetchURLsPerCall, len(req.URLs))
		batch, err := p.fetchBatch(ctx, req.URLs[start:end])
		if err != nil {
			lastErr = err
			if ctx.Err() != nil {
				break
			}
			continue
		}
		docs = append(docs, batch...)
	}

	if len(docs) == 0 && lastErr != nil {
		return nil, lastErr
	}
	return docs, nil
}

func (p *Provider) fetchBatch(ctx context.Context, urls []string) ([]provider.Document, error) {
	body := apiFetchRequest{
		URLs:            urls,
		Format:          p.opts.Format,
		TTL:             p.opts.TTL,
		PerURLTimeoutMS: p.opts.PerURLTimeout,
	}
	if p.opts.Purpose != "" {
		body.Purpose = p.opts.Purpose
	}

	payload, err := keypool.Do(ctx, p.log, Name, "fetch", p.opts.APIKeys, func(key string) (*apiFetchResponse, error) {
		req, err := httpx.NewJSONRequest(ctx, http.MethodPost, p.fetchURL, body)
		if err != nil {
			return nil, fmt.Errorf("tinyfish: cannot build fetch request: %w", err)
		}
		req.Header.Set("X-API-Key", key)

		var out apiFetchResponse
		if err := httpx.DoJSON(p.client, req, Name, &out); err != nil {
			return nil, err
		}
		return &out, nil
	})
	if err != nil {
		return nil, err
	}

	for _, e := range payload.Errors {
		p.log.Warn("tinyfish could not fetch url",
			"url", e.URL,
			"error", e.Error,
			"status", e.Status,
		)
	}

	byURL := make(map[string]apiFetchResult, len(payload.Results))
	for _, r := range payload.Results {
		byURL[r.URL] = r
	}

	out := make([]provider.Document, 0, len(urls))
	for _, requested := range urls {
		r, ok := byURL[requested]
		if !ok {
			continue
		}
		text := r.Text.String()
		if strings.TrimSpace(text) == "" {
			continue
		}
		if len(text) > maxDetailChars {
			text = text[:maxDetailChars]
		}
		out = append(out, provider.Document{
			URL:     requested,
			Title:   r.Title,
			Content: text,
		})
	}
	return out, nil
}
