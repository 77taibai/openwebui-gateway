// Package config loads the gateway's environment configuration.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/77taibai/openwebui-gateway/internal/envx"
)

// Strategy names the routing strategy used across sources.
type Strategy string

// Supported strategies. A new strategy only has to be added to validStrategies
// and to the switch in the orchestrator.
const (
	// StrategyPrimaryFallback tries sources in the configured order.
	StrategyPrimaryFallback Strategy = "primary_fallback"
	// StrategyRandom shuffles the source order on every request, which spreads
	// load and quota across sources while still falling back on failure.
	StrategyRandom Strategy = "random"
)

// validStrategies is the accepted GATEWAY_STRATEGY values, in help order.
var validStrategies = []string{string(StrategyPrimaryFallback), string(StrategyRandom)}

// Config is the fully resolved gateway configuration.
type Config struct {
	ListenAddr string
	// APIKeys are the bearer tokens Open WebUI may present. Any one of them is
	// accepted; an empty list disables inbound authentication.
	APIKeys []string

	Sources  []string
	Strategy Strategy

	// ImageSources is the ordered list of upstreams serving image generation
	// and editing. Empty disables the image endpoints.
	ImageSources []string
	// ImageModels is advertised on /models and /model/info so Open WebUI can
	// list this connection's models.
	ImageModels []string

	// EmbeddingSources is the ordered list of upstreams serving embeddings.
	// Empty disables the embeddings endpoints.
	EmbeddingSources []string
	// EmbeddingModel is the model advertised to clients and requested upstream.
	EmbeddingModel string
	// EmbeddingRPM and EmbeddingTPM are the shared per-minute budgets. The
	// upstream applies them per account, not per key, so one limiter covers
	// the whole key pool.
	EmbeddingRPM int
	EmbeddingTPM int
	// EmbeddingWorkers bounds how many upstream calls run at once.
	EmbeddingWorkers int
	// EmbeddingQueueDepth bounds how many requests may wait.
	EmbeddingQueueDepth int
	// EmbeddingMaxAttempts caps retries; zero retries until the caller leaves.
	EmbeddingMaxAttempts int
	EmbeddingRetryBase   time.Duration
	EmbeddingRetryMax    time.Duration
	EmbeddingTimeout     time.Duration
	// EmbeddingMaxInputs caps how many texts one request may carry; zero means
	// no cap.
	EmbeddingMaxInputs int
	// EmbeddingTruncate forwards "left"/"right" so the upstream truncates
	// over-long texts; empty leaves the behaviour to the upstream.
	EmbeddingTruncate string

	SearchTimeout time.Duration
	FetchTimeout  time.Duration
	ImageTimeout  time.Duration

	MaxBodyBytes        int64
	MaxSearchCount      int
	MaxResultsPerSource int
	MaxFetchURLs        int
	MaxSnippetChars     int

	MaxImageBodyBytes   int64
	MaxImageMemoryBytes int64
	MaxImageBytes       int64
	MaxEditImages       int

	LogLevel string
}

// Load reads configuration and returns every validation error at once.
func Load() (Config, *envx.Reader, error) {
	r := envx.New()

	cfg := Config{
		ListenAddr:           r.String("GATEWAY_LISTEN_ADDR", ":8000"),
		APIKeys:              r.JSONList("GATEWAY_API_KEY", nil, ","),
		Sources:              r.List("GATEWAY_SOURCES", nil, ","),
		Strategy:             Strategy(r.OneOf("GATEWAY_STRATEGY", string(StrategyPrimaryFallback), validStrategies...)),
		ImageSources:         r.List("GATEWAY_IMAGE_SOURCES", nil, ","),
		ImageModels:          r.List("GATEWAY_IMAGE_MODELS", nil, ","),
		EmbeddingSources:     r.List("GATEWAY_EMBEDDING_SOURCES", nil, ","),
		EmbeddingModel:       r.String("GATEWAY_EMBEDDING_MODEL", "BAAI/bge-m3"),
		EmbeddingRPM:         r.Int("GATEWAY_EMBEDDING_RPM", 2000),
		EmbeddingTPM:         r.Int("GATEWAY_EMBEDDING_TPM", 500000),
		EmbeddingWorkers:     r.Int("GATEWAY_EMBEDDING_WORKERS", 8),
		EmbeddingQueueDepth:  r.Int("GATEWAY_EMBEDDING_QUEUE_DEPTH", 512),
		EmbeddingMaxAttempts: r.Int("GATEWAY_EMBEDDING_MAX_ATTEMPTS", 0),
		EmbeddingRetryBase:   r.Duration("GATEWAY_EMBEDDING_RETRY_BASE", time.Second),
		EmbeddingRetryMax:    r.Duration("GATEWAY_EMBEDDING_RETRY_MAX", 30*time.Second),
		EmbeddingTimeout:     r.Duration("GATEWAY_EMBEDDING_TIMEOUT", 60*time.Second),
		EmbeddingMaxInputs:   r.Int("GATEWAY_EMBEDDING_MAX_INPUTS", 0),
		EmbeddingTruncate:    r.OneOf("GATEWAY_EMBEDDING_TRUNCATE", "", "", "left", "right"),
		SearchTimeout:        r.Duration("GATEWAY_SEARCH_TIMEOUT", 15*time.Second),
		FetchTimeout:         r.Duration("GATEWAY_FETCH_TIMEOUT", 60*time.Second),
		ImageTimeout:         r.Duration("GATEWAY_IMAGE_TIMEOUT", 180*time.Second),
		MaxBodyBytes:         int64(r.Int("GATEWAY_MAX_BODY_BYTES", 1<<20)),
		MaxSearchCount:       r.Int("GATEWAY_MAX_SEARCH_COUNT", 20),
		MaxResultsPerSource:  r.Int("GATEWAY_MAX_RESULTS_PER_SOURCE", 0),
		MaxFetchURLs:         r.Int("GATEWAY_MAX_FETCH_URLS", 50),
		MaxSnippetChars:      r.Int("GATEWAY_MAX_SNIPPET_CHARS", 2000),
		MaxImageBodyBytes:    int64(r.Int("GATEWAY_MAX_IMAGE_BODY_BYTES", 32<<20)),
		MaxImageMemoryBytes:  int64(r.Int("GATEWAY_MAX_IMAGE_MEMORY_BYTES", 8<<20)),
		MaxImageBytes:        int64(r.Int("GATEWAY_MAX_IMAGE_BYTES", 10<<20)),
		MaxEditImages:        r.Int("GATEWAY_MAX_EDIT_IMAGES", 5),
		LogLevel:             r.OneOf("GATEWAY_LOG_LEVEL", "warn", "debug", "info", "warn", "error"),
	}

	if len(cfg.Sources) == 0 && len(cfg.ImageSources) == 0 && len(cfg.EmbeddingSources) == 0 {
		r.Addf("GATEWAY_SOURCES, GATEWAY_IMAGE_SOURCES and GATEWAY_EMBEDDING_SOURCES cannot all be empty")
	}
	if dup := duplicate(cfg.Sources); dup != "" {
		r.Addf("GATEWAY_SOURCES lists %q more than once", dup)
	}
	if cfg.SearchTimeout <= 0 {
		r.Addf("GATEWAY_SEARCH_TIMEOUT must be positive")
	}
	if cfg.FetchTimeout <= 0 {
		r.Addf("GATEWAY_FETCH_TIMEOUT must be positive")
	}
	if cfg.MaxBodyBytes <= 0 {
		r.Addf("GATEWAY_MAX_BODY_BYTES must be positive")
	}
	if cfg.MaxSearchCount <= 0 {
		r.Addf("GATEWAY_MAX_SEARCH_COUNT must be positive")
	}
	if cfg.MaxFetchURLs <= 0 {
		r.Addf("GATEWAY_MAX_FETCH_URLS must be positive")
	}
	if raw, ok := r.Optional("GATEWAY_API_KEY"); ok && !strings.HasPrefix(raw, "[") {
		// A stray comma in a plain list would otherwise be silently ignored, and
		// an operator would believe a key is configured when it is not.
		if len(strings.Split(raw, ",")) != len(cfg.APIKeys) {
			r.Addf("GATEWAY_API_KEY contains empty entries; remove the stray commas")
		}
	}
	if cfg.MaxSnippetChars < 0 {
		r.Addf("GATEWAY_MAX_SNIPPET_CHARS must not be negative")
	}
	if cfg.ImageTimeout <= 0 {
		r.Addf("GATEWAY_IMAGE_TIMEOUT must be positive")
	}
	if cfg.MaxImageBodyBytes <= 0 {
		r.Addf("GATEWAY_MAX_IMAGE_BODY_BYTES must be positive")
	}
	if cfg.MaxImageMemoryBytes <= 0 || cfg.MaxImageMemoryBytes > cfg.MaxImageBodyBytes {
		r.Addf("GATEWAY_MAX_IMAGE_MEMORY_BYTES must be positive and not larger than GATEWAY_MAX_IMAGE_BODY_BYTES")
	}
	if cfg.MaxImageBytes <= 0 || cfg.MaxImageBytes > cfg.MaxImageBodyBytes {
		r.Addf("GATEWAY_MAX_IMAGE_BYTES must be positive and not larger than GATEWAY_MAX_IMAGE_BODY_BYTES")
	}
	if cfg.MaxEditImages <= 0 {
		r.Addf("GATEWAY_MAX_EDIT_IMAGES must be positive")
	}
	if dup := duplicate(cfg.ImageSources); dup != "" {
		r.Addf("GATEWAY_IMAGE_SOURCES lists %q more than once", dup)
	}
	if dup := duplicate(cfg.ImageModels); dup != "" {
		r.Addf("GATEWAY_IMAGE_MODELS lists %q more than once", dup)
	}
	if len(cfg.ImageSources) > 0 && len(cfg.ImageModels) == 0 {
		r.Addf("GATEWAY_IMAGE_MODELS must list at least one model when GATEWAY_IMAGE_SOURCES is set")
	}
	if dup := duplicate(cfg.EmbeddingSources); dup != "" {
		r.Addf("GATEWAY_EMBEDDING_SOURCES lists %q more than once", dup)
	}
	if cfg.EmbeddingModel == "" {
		r.Addf("GATEWAY_EMBEDDING_MODEL must not be empty")
	}
	if cfg.EmbeddingRPM <= 0 {
		r.Addf("GATEWAY_EMBEDDING_RPM must be positive")
	}
	if cfg.EmbeddingTPM <= 0 {
		r.Addf("GATEWAY_EMBEDDING_TPM must be positive")
	}
	if cfg.EmbeddingWorkers <= 0 {
		r.Addf("GATEWAY_EMBEDDING_WORKERS must be positive")
	}
	if cfg.EmbeddingQueueDepth <= 0 {
		r.Addf("GATEWAY_EMBEDDING_QUEUE_DEPTH must be positive")
	}
	if cfg.EmbeddingMaxAttempts < 0 {
		r.Addf("GATEWAY_EMBEDDING_MAX_ATTEMPTS must not be negative")
	}
	if cfg.EmbeddingRetryBase <= 0 {
		r.Addf("GATEWAY_EMBEDDING_RETRY_BASE must be positive")
	}
	if cfg.EmbeddingRetryMax < cfg.EmbeddingRetryBase {
		r.Addf("GATEWAY_EMBEDDING_RETRY_MAX must not be smaller than GATEWAY_EMBEDDING_RETRY_BASE")
	}
	if cfg.EmbeddingTimeout <= 0 {
		r.Addf("GATEWAY_EMBEDDING_TIMEOUT must be positive")
	}
	if cfg.EmbeddingMaxInputs < 0 {
		r.Addf("GATEWAY_EMBEDDING_MAX_INPUTS must not be negative")
	}

	return cfg, r, r.Err()
}

// LogLevelValue converts the configured level to slog's type.
func (c Config) LogLevelValue() slog.Level {
	switch strings.ToLower(c.LogLevel) {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func duplicate(items []string) string {
	seen := make(map[string]struct{}, len(items))
	for _, item := range items {
		if _, ok := seen[item]; ok {
			return item
		}
		seen[item] = struct{}{}
	}
	return ""
}

// Scoped returns a provider.Env view restricted to a source prefix, so a source
// named "tinyfish" reading "API_KEY" sees TINYFISH_API_KEY.
func Scoped(r *envx.Reader, prefix string) *ScopedEnv {
	return &ScopedEnv{reader: r, name: strings.ToLower(prefix), prefix: strings.ToUpper(prefix) + "_"}
}

// ScopedEnv prefixes every key lookup with a source name and keeps its own
// error list, so one source's bad configuration is reported against that
// source.
type ScopedEnv struct {
	reader *envx.Reader
	name   string
	prefix string
	errs   []error
}

func (s *ScopedEnv) key(key string) string { return s.prefix + key }

// Optional implements provider.Env.
func (s *ScopedEnv) Optional(key string) (string, bool) { return s.reader.Optional(s.key(key)) }

// String implements provider.Env.
func (s *ScopedEnv) String(key, def string) string { return s.reader.String(s.key(key), def) }

// Required implements provider.Env.
func (s *ScopedEnv) Required(key string) string { return s.reader.Required(s.key(key)) }

// Int implements provider.Env.
func (s *ScopedEnv) Int(key string, def int) int { return s.reader.Int(s.key(key), def) }

// IntPtr implements provider.Env.
func (s *ScopedEnv) IntPtr(key string) *int { return s.reader.IntPtr(s.key(key)) }

// Bool implements provider.Env.
func (s *ScopedEnv) Bool(key string, def bool) bool { return s.reader.Bool(s.key(key), def) }

// Duration implements provider.Env.
func (s *ScopedEnv) Duration(key string, def time.Duration) time.Duration {
	return s.reader.Duration(s.key(key), def)
}

// List implements provider.Env.
func (s *ScopedEnv) List(key string, def []string, sep string) []string {
	return s.reader.List(s.key(key), def, sep)
}

// JSONList implements provider.Env.
func (s *ScopedEnv) JSONList(key string, def []string, sep string) []string {
	return s.reader.JSONList(s.key(key), def, sep)
}

// OneOf implements provider.Env.
func (s *ScopedEnv) OneOf(key, def string, allowed ...string) string {
	return s.reader.OneOf(s.key(key), def, allowed...)
}

// Key returns the fully qualified variable name for a source-local key, so a
// validation message can name the variable a user actually has to set.
func (s *ScopedEnv) Key(key string) string { return s.prefix + key }

// Addf implements provider.Env. Messages are tagged with the source name rather
// than the variable prefix, because they are sentences, not identifiers.
func (s *ScopedEnv) Addf(format string, args ...any) {
	s.errs = append(s.errs, fmt.Errorf("%s: "+format, append([]any{s.name}, args...)...))
}

// Err implements provider.Env. Errors are joined with the reader's own, so a
// missing required value reported through the shared reader still fails the
// source that asked for it.
func (s *ScopedEnv) Err() error {
	return errors.Join(errors.Join(s.errs...), s.reader.Err())
}

// Endpoint paths are fixed rather than configurable: Open WebUI asks for the
// full URL, so a mismatch between the two sides is a deployment error that
// should surface immediately instead of becoming a silent 404. They are API
// surface, not configuration.
const (
	SearchPath = "/search"
	FetchPath  = "/fetch"
	HealthPath = "/healthz"
	// EmbeddingPath is the OpenAI-compatible embeddings route. The legacy
	// /embeddings path is registered alongside it so a base URL with or
	// without the /v1 suffix both work.
	EmbeddingPath = "/v1/embeddings"
)

// Describe renders the effective configuration with secrets masked, for the
// startup log.
func (c Config) Describe() string {
	auth := "disabled"
	if len(c.APIKeys) > 0 {
		auth = fmt.Sprintf("bearer(%d keys)", len(c.APIKeys))
	}
	return fmt.Sprintf(
		"listen=%s sources=%s strategy=%s auth=%s paths=%s,%s,%s search_timeout=%s fetch_timeout=%s max_search_count=%d max_fetch_urls=%d image_sources=%s image_models=%s image_timeout=%s embedding_sources=%s embedding_model=%s embedding_rpm=%d embedding_tpm=%d embedding_workers=%d embedding_queue_depth=%d embedding_truncate=%s log_level=%s",
		c.ListenAddr, strings.Join(c.Sources, "+"), c.Strategy, auth,
		SearchPath, FetchPath, HealthPath,
		c.SearchTimeout, c.FetchTimeout, c.MaxSearchCount, c.MaxFetchURLs,
		strings.Join(c.ImageSources, "+"), strings.Join(c.ImageModels, "+"), c.ImageTimeout,
		strings.Join(c.EmbeddingSources, "+"), c.EmbeddingModel, c.EmbeddingRPM, c.EmbeddingTPM,
		c.EmbeddingWorkers, c.EmbeddingQueueDepth, c.EmbeddingTruncate,
		c.LogLevel,
	)
}
