// Package siliconflow adapts SiliconFlow's embeddings API to the gateway.
//
// The upstream is OpenAI compatible, so this package mostly forwards the
// request. Three things are not forwarded:
//
//   - model is always the configured one, because the gateway exposes a single
//     embedding model and silently serving a different one would make stored
//     vectors incomparable;
//   - dimensions is dropped, because bge-m3 has a fixed 1024 dimensions and the
//     parameter only applies to the Qwen3 family;
//   - encoding_format is forced to float, so the response shape does not depend
//     on an undocumented base64 byte order. The protocol layer encodes base64
//     itself when a caller asks for it.
//
// Rate limiting is deliberately not handled here: 429 is returned to the caller
// unchanged so the queue can pause the whole worker pool instead of each request
// retrying on its own.
package siliconflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/77taibai/openwebui-gateway/internal/httpx"
	"github.com/77taibai/openwebui-gateway/internal/provider"
)

// Name is the identifier used in GATEWAY_EMBEDDING_SOURCES.
const Name = "siliconflow"

// BaseURL is the documented embeddings endpoint
// (https://docs.siliconflow.cn/docs/api/embeddings-post). It is fixed rather
// than configurable for the same reason as the other sources: a deployment that
// silently points elsewhere is both a credential risk and an unexplained
// failure mode.
const BaseURL = "https://api.siliconflow.cn"

// DefaultModel is the model the gateway always requests.
const DefaultModel = "BAAI/bge-m3"

// Options is the resolved SiliconFlow configuration.
type Options struct {
	APIKeys []string
	Model   string
	// Truncate is forwarded as-is: "left", "right" or empty. Empty leaves the
	// behaviour to the upstream.
	Truncate string
	Timeout  time.Duration
}

// Provider is a configured SiliconFlow source.
type Provider struct {
	opts   Options
	client *httpx.Client
	log    *slog.Logger

	// baseURL is a field rather than a constant at the call site so tests can
	// target a local server; New always sets it to BaseURL.
	baseURL string
}

// New builds the source from its environment namespace, e.g.
// SILICONFLOW_API_KEY.
func New(env provider.Env) (provider.Provider, error) {
	opts := Options{
		APIKeys:  apiKeys(env),
		Model:    env.String("EMBEDDING_MODEL", DefaultModel),
		Truncate: env.OneOf("EMBEDDING_TRUNCATE", "", "", "left", "right"),
		Timeout:  env.Duration("EMBEDDING_TIMEOUT", 60*time.Second),
	}

	if opts.Model == "" {
		env.Addf("%s must not be empty", env.Key("EMBEDDING_MODEL"))
	}
	if opts.Timeout <= 0 {
		env.Addf("%s must be positive", env.Key("EMBEDDING_TIMEOUT"))
	}

	if err := env.Err(); err != nil {
		return nil, err
	}

	return &Provider{
		opts:    opts,
		client:  httpx.NewClient(opts.Timeout),
		log:     slog.Default(),
		baseURL: BaseURL,
	}, nil
}

// apiKeys reads the key pool. Duplicates are dropped so a repeated key does not
// cause a pointless retry.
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

// Name implements provider.Provider.
func (p *Provider) Name() string { return Name }

// Model returns the model every request is rewritten to.
func (p *Provider) Model() string { return p.opts.Model }

// Embed implements provider.Embedder.
func (p *Provider) Embed(ctx context.Context, req provider.EmbeddingRequest) ([]provider.EmbeddingResult, provider.EmbeddingUsage, error) {
	if len(req.Input) == 0 {
		return nil, provider.EmbeddingUsage{}, errors.New("siliconflow: no input to embed")
	}

	body := apiEmbeddingRequest{
		Model:          p.opts.Model,
		Input:          req.Input,
		EncodingFormat: "float",
		User:           req.User,
		Truncate:       firstNonEmpty(req.Truncate, p.opts.Truncate),
	}

	var lastErr error
	for i, key := range p.opts.APIKeys {
		out, err := p.call(ctx, key, body)
		if err == nil {
			return results(out), usage(out), nil
		}
		lastErr = err

		// Only a rejected key is worth trying the next one for. A 429 is an
		// account-wide budget, and a 5xx is transient, so both go back to the
		// queue which retries with proper backoff.
		if !keyRejected(err) || i == len(p.opts.APIKeys)-1 {
			return nil, provider.EmbeddingUsage{}, err
		}
		p.log.Warn("retrying embeddings with next api key",
			"source", Name,
			"key_index", i,
			"error", err,
		)
	}

	return nil, provider.EmbeddingUsage{}, lastErr
}

// call performs one embeddings request with one key.
func (p *Provider) call(ctx context.Context, key string, body apiEmbeddingRequest) (*apiEmbeddingResponse, error) {
	target := strings.TrimRight(p.baseURL, "/") + "/v1/embeddings"
	httpReq, err := httpx.NewJSONRequest(ctx, http.MethodPost, target, body)
	if err != nil {
		return nil, fmt.Errorf("siliconflow: cannot build request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+key)

	var out apiEmbeddingResponse
	if err := p.doJSON(httpReq, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// doJSON performs the request and decodes the response, preserving the
// upstream status and any Retry-After hint.
//
// httpx.DoJSON is not used because the retry hint lives in a response header
// that the shared helper discards, and because SiliconFlow reports some errors
// as a bare JSON string rather than an object.
func (p *Provider) doJSON(req *http.Request, out any) error {
	resp, err := p.client.Do(req)
	if err != nil {
		return fmt.Errorf("siliconflow: request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return newUpstreamError(resp)
	}
	return decodeJSON(resp.Body, out)
}

// results maps the upstream vectors onto the provider type, restoring the input
// order so the protocol layer does not have to trust the upstream ordering.
func results(resp *apiEmbeddingResponse) []provider.EmbeddingResult {
	out := make([]provider.EmbeddingResult, 0, len(resp.Data))
	for _, item := range resp.Data {
		out = append(out, provider.EmbeddingResult{Index: item.Index, Embedding: item.Embedding})
	}
	return out
}

// usage maps the upstream accounting.
func usage(resp *apiEmbeddingResponse) provider.EmbeddingUsage {
	return provider.EmbeddingUsage{
		PromptTokens: resp.Usage.PromptTokens,
		TotalTokens:  resp.Usage.TotalTokens,
	}
}

// upstreamError wraps provider.HTTPError with the Retry-After hint.
type upstreamError struct {
	*provider.HTTPError
	hint time.Duration
	has  bool
}

// Unwrap exposes the embedded HTTPError to errors.As, so queue.Retryable can
// classify the status.
func (e *upstreamError) Unwrap() error { return e.HTTPError }

// RetryAfter reports the delay the upstream asked for, if any.
func (e *upstreamError) RetryAfter() (time.Duration, bool) { return e.hint, e.has }

// newUpstreamError builds an error carrying the status, a readable message and
// the Retry-After hint.
//
// SiliconFlow reports errors in two shapes: a JSON object with message/data, and
// a bare JSON string ("Invalid token"). Both are unwrapped into a plain message,
// because the gateway forwards it to the client and Open WebUI shows it to the
// user verbatim.
func newUpstreamError(resp *http.Response) error {
	raw := readLimited(resp.Body)
	err := &provider.HTTPError{
		Source:     Name,
		StatusCode: resp.StatusCode,
		Body:       errorMessage(raw),
	}
	hint, ok := parseRetryAfter(resp.Header.Get("Retry-After"))
	return &upstreamError{HTTPError: err, hint: hint, has: ok}
}

// errorMessage turns an upstream error body into one readable line.
func errorMessage(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}

	var env apiError
	if err := json.Unmarshal([]byte(raw), &env); err == nil && env.Message != "" {
		if env.Data != "" {
			return env.Message + ": " + env.Data
		}
		return env.Message
	}

	var bare string
	if err := json.Unmarshal([]byte(raw), &bare); err == nil {
		return bare
	}

	// Not JSON at all: keep a squashed prefix so the reason is still visible.
	return httpx.Squash(raw)
}

// parseRetryAfter reads a Retry-After header in either documented form: a number
// of seconds or an HTTP date.
func parseRetryAfter(v string) (time.Duration, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, false
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs < 0 {
			return 0, false
		}
		return time.Duration(secs) * time.Second, true
	}
	if when, err := http.ParseTime(v); err == nil {
		d := time.Until(when)
		if d <= 0 {
			return 0, false
		}
		return d, true
	}
	return 0, false
}

// keyRejected reports whether the failure means "this key is unusable", so the
// next key in the pool is worth trying.
func keyRejected(err error) bool {
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) {
		return false
	}
	switch httpErr.StatusCode {
	case http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusForbidden:
		return true
	default:
		return false
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}
