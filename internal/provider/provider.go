// Package provider defines the contract every upstream search source
// implements, plus the registry used to build sources from configuration.
//
// Adding a new source means implementing Searcher and/or Fetcher in its own
// package and registering its factory in cmd/gateway. Nothing else in the
// gateway needs to change.
package provider

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// ErrUnsupported reports that a source cannot serve the requested operation.
var ErrUnsupported = errors.New("operation not supported by source")

// Result is a single search hit, already normalised for Open WebUI.
type Result struct {
	URL     string
	Title   string
	Snippet string
}

// Document is the extracted body of one page, keyed by the URL that was
// requested. URL must be the caller's original string so that Open WebUI can
// match it against its search results.
type Document struct {
	URL     string
	Title   string
	Content string
}

// Caller describes the Open WebUI user that triggered a request. It is
// informational only: sources must never use it for authentication.
type Caller struct {
	Name   string
	ID     string
	Email  string
	Role   string
	ChatID string
}

// Empty reports whether no caller information was forwarded.
func (c Caller) Empty() bool {
	return c == Caller{}
}

// ImageRequest is a normalised image generation or edit request. The fields
// mirror the OpenAI images API, which is what Open WebUI speaks.
type ImageRequest struct {
	// Prompt is the text instruction, required.
	Prompt string
	// Model is the upstream model id requested by the caller. Empty means the
	// source's configured default.
	Model string
	// Size is the requested "WIDTHxHEIGHT" string. Empty means the source
	// chooses.
	Size string
	// N is the requested image count.
	N int
	// Images are the reference images for an edit, as data URLs or public
	// URLs. Empty for generation.
	Images []string
	Caller Caller
}

// ImageResult is one generated image. Exactly one of B64JSON and URL is set.
type ImageResult struct {
	B64JSON string
	URL     string
	Format  string
	Size    string
}

// EmbeddingRequest is a normalised embedding request. The gateway always sends
// a batch of strings; token-array inputs are rejected at the protocol layer
// because they cannot be recovered without the model's vocabulary.
type EmbeddingRequest struct {
	// Input holds the texts to embed, in caller order.
	Input []string
	// User is the optional end-user identifier forwarded upstream for
	// accounting and abuse detection.
	User string
	// Truncate asks the upstream to truncate over-long texts instead of
	// failing. Empty leaves the behaviour to the upstream.
	Truncate string
	Caller   Caller
}

// EmbeddingResult is one embedding vector. Index is the position in the
// request's Input slice, so a caller can restore order even when the upstream
// returns the vectors out of order.
type EmbeddingResult struct {
	Index     int
	Embedding []float32
}

// EmbeddingUsage is the token accounting reported by the upstream.
type EmbeddingUsage struct {
	PromptTokens int
	TotalTokens  int
}

// SearchRequest is a normalised search query.
type SearchRequest struct {
	Query  string
	Count  int
	Caller Caller
}

// FetchRequest asks for the main content of up to len(URLs) pages.
type FetchRequest struct {
	URLs   []string
	Caller Caller
}

// Env is the environment namespace owned by a single source. Keys are passed
// without the source prefix, so a factory registered as "tinyfish" asking for
// "API_KEY" reads TINYFISH_API_KEY.
type Env interface {
	// Key returns the fully qualified variable name for a source-local key,
	// for use in validation messages.
	Key(key string) string
	// Optional returns the trimmed value and whether it is set.
	Optional(key string) (string, bool)
	String(key, def string) string
	Required(key string) string
	Int(key string, def int) int
	IntPtr(key string) *int
	Bool(key string, def bool) bool
	Duration(key string, def time.Duration) time.Duration
	List(key string, def []string, sep string) []string
	JSONList(key string, def []string, sep string) []string
	OneOf(key, def string, allowed ...string) string
	// Addf records a configuration error against the source.
	Addf(format string, args ...any)
	// Err returns the configuration errors recorded so far.
	Err() error
}

// Factory builds a source from its environment namespace.
type Factory func(env Env) (Provider, error)

// Provider is the identity every source exposes.
type Provider interface {
	// Name returns the identifier used in GATEWAY_SOURCES.
	Name() string
}

// Searcher can answer search queries.
type Searcher interface {
	Provider
	Search(ctx context.Context, req SearchRequest) ([]Result, error)
}

// Fetcher can extract page content from URLs.
type Fetcher interface {
	Provider
	Fetch(ctx context.Context, req FetchRequest) ([]Document, error)
}

// ImageGenerator can create images from a text prompt.
type ImageGenerator interface {
	Provider
	Generate(ctx context.Context, req ImageRequest) ([]ImageResult, error)
}

// ImageEditor can modify images from a text prompt and reference images.
type ImageEditor interface {
	Provider
	Edit(ctx context.Context, req ImageRequest) ([]ImageResult, error)
}

// Embedder turns text into embedding vectors.
type Embedder interface {
	Provider
	Embed(ctx context.Context, req EmbeddingRequest) ([]EmbeddingResult, EmbeddingUsage, error)
}

// HTTPError describes a rejected upstream call so callers can log the status
// and decide whether the failure is retryable.
type HTTPError struct {
	Source     string
	StatusCode int
	Body       string
}

func (e *HTTPError) Error() string {
	if e.Body == "" {
		return fmt.Sprintf("%s: upstream returned status %d", e.Source, e.StatusCode)
	}
	return fmt.Sprintf("%s: upstream returned status %d: %s", e.Source, e.StatusCode, e.Body)
}
