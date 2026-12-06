package config

import (
	"strings"
	"testing"
	"time"
)

// env sets variables for one test and restores them afterwards. Unless a test
// sets GATEWAY_SOURCES itself, a single source is configured so the
// "at least one source" rule does not mask the behaviour under test.
func env(t *testing.T, values map[string]string) {
	t.Helper()
	if _, ok := values["GATEWAY_SOURCES"]; !ok {
		t.Setenv("GATEWAY_SOURCES", "tinyfish")
	}
	for k, v := range values {
		t.Setenv(k, v)
	}
}

func TestLoadDefaults(t *testing.T) {
	env(t, map[string]string{
		"GATEWAY_API_KEY":  "",
		"TINYFISH_API_KEY": "",
	})

	cfg, _, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.APIKeys) != 0 {
		t.Fatalf("APIKeys = %v, want empty", cfg.APIKeys)
	}
	if len(cfg.Sources) != 1 || cfg.Sources[0] != "tinyfish" {
		t.Fatalf("Sources = %v", cfg.Sources)
	}
	if cfg.Strategy != StrategyPrimaryFallback {
		t.Fatalf("Strategy = %q, want primary_fallback", cfg.Strategy)
	}
	if cfg.LogLevel != "warn" {
		t.Fatalf("LogLevel = %q, want warn", cfg.LogLevel)
	}
	if cfg.SearchTimeout != 15*time.Second || cfg.FetchTimeout != 60*time.Second {
		t.Fatalf("timeouts = %v, %v", cfg.SearchTimeout, cfg.FetchTimeout)
	}
}

// Endpoint paths are API surface and must not be configurable.
func TestEndpointPathsAreFixed(t *testing.T) {
	env(t, map[string]string{
		"GATEWAY_SEARCH_PATH": "/custom-search",
		"GATEWAY_FETCH_PATH":  "/custom-fetch",
		"GATEWAY_HEALTH_PATH": "/custom-health",
	})

	// Unknown GATEWAY_*_PATH variables are simply not read, so the fixed paths
	// still apply.
	if SearchPath != "/search" || FetchPath != "/fetch" || HealthPath != "/healthz" {
		t.Fatalf("paths = %q, %q, %q", SearchPath, FetchPath, HealthPath)
	}
}

func TestLoadRandomStrategy(t *testing.T) {
	env(t, map[string]string{"GATEWAY_STRATEGY": "random"})

	cfg, _, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Strategy != StrategyRandom {
		t.Fatalf("Strategy = %q, want random", cfg.Strategy)
	}
}

func TestLoadRejectsUnknownStrategy(t *testing.T) {
	env(t, map[string]string{"GATEWAY_STRATEGY": "round_robin"})

	if _, _, err := Load(); err == nil {
		t.Fatal("expected an error for an unknown strategy")
	}
}

func TestLoadRejectsUnknownLogLevel(t *testing.T) {
	env(t, map[string]string{"GATEWAY_LOG_LEVEL": "verbose"})

	if _, _, err := Load(); err == nil {
		t.Fatal("expected an error for an unknown log level")
	}
}

// Multiple inbound keys are accepted so a key can be rotated without downtime.
func TestLoadSplitsAPIKeyList(t *testing.T) {
	env(t, map[string]string{"GATEWAY_API_KEY": "first, second ,third"})

	cfg, _, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.APIKeys) != 3 {
		t.Fatalf("APIKeys = %v, want 3 entries", cfg.APIKeys)
	}
	if cfg.APIKeys[0] != "first" || cfg.APIKeys[1] != "second" || cfg.APIKeys[2] != "third" {
		t.Fatalf("APIKeys = %v", cfg.APIKeys)
	}
}

func TestLoadRejectsEmptyKeyEntries(t *testing.T) {
	env(t, map[string]string{"GATEWAY_API_KEY": "a,,b"})

	if _, _, err := Load(); err == nil {
		t.Fatal("expected an error for a stray comma")
	}
}

func TestLoadRejectsDuplicateSources(t *testing.T) {
	env(t, map[string]string{"GATEWAY_SOURCES": "tinyfish,tinyfish"})

	if _, _, err := Load(); err == nil {
		t.Fatal("expected an error for duplicate sources")
	}
}

func TestLoadAcceptsBareSecondDurations(t *testing.T) {
	env(t, map[string]string{"GATEWAY_SEARCH_TIMEOUT": "30"})

	cfg, _, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.SearchTimeout != 30*time.Second {
		t.Fatalf("SearchTimeout = %v", cfg.SearchTimeout)
	}
}

// A source sees its own prefix, so a factory asking for API_KEY reads
// TINYFISH_API_KEY and cannot accidentally read another source's value.
func TestScopedEnvIsolatesSources(t *testing.T) {
	env(t, map[string]string{
		"TINYFISH_API_KEY": "tf",
		"OTHER_API_KEY":    "other",
	})

	_, reader, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if got := Scoped(reader, "tinyfish").String("API_KEY", ""); got != "tf" {
		t.Fatalf("scoped value = %q, want tf", got)
	}
	if got := Scoped(reader, "tinyfish").Key("API_KEY"); got != "TINYFISH_API_KEY" {
		t.Fatalf("key = %q", got)
	}
}

func TestLoadImageDefaults(t *testing.T) {
	env(t, map[string]string{
		"GATEWAY_IMAGE_SOURCES": "",
		"GATEWAY_IMAGE_MODELS":  "",
	})

	cfg, _, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.ImageSources) != 0 {
		t.Fatalf("ImageSources = %v, want empty", cfg.ImageSources)
	}
	if cfg.ImageTimeout != 180*time.Second {
		t.Fatalf("ImageTimeout = %v", cfg.ImageTimeout)
	}
	if cfg.MaxEditImages != 5 {
		t.Fatalf("MaxEditImages = %d", cfg.MaxEditImages)
	}
}

func TestLoadImageSources(t *testing.T) {
	env(t, map[string]string{
		"GATEWAY_IMAGE_SOURCES": "sensenova",
		"GATEWAY_IMAGE_MODELS":  "sensenova-u1.6-lite",
	})

	cfg, _, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.ImageSources) != 1 || cfg.ImageSources[0] != "sensenova" {
		t.Fatalf("ImageSources = %v", cfg.ImageSources)
	}
	if len(cfg.ImageModels) != 1 || cfg.ImageModels[0] != "sensenova-u1.6-lite" {
		t.Fatalf("ImageModels = %v", cfg.ImageModels)
	}
}

// Open WebUI cannot list models without at least one advertised id, so an
// image source without models is a configuration error rather than a silent
// empty model list.
func TestLoadRequiresImageModels(t *testing.T) {
	env(t, map[string]string{"GATEWAY_IMAGE_SOURCES": "sensenova"})

	if _, _, err := Load(); err == nil {
		t.Fatal("expected an error when GATEWAY_IMAGE_MODELS is empty")
	}
}

func TestLoadRejectsOversizedImageLimits(t *testing.T) {
	env(t, map[string]string{
		"GATEWAY_MAX_IMAGE_BODY_BYTES":   "1024",
		"GATEWAY_MAX_IMAGE_BYTES":        "2048",
		"GATEWAY_MAX_IMAGE_MEMORY_BYTES": "512",
	})

	if _, _, err := Load(); err == nil {
		t.Fatal("expected an error when an image limit exceeds the body cap")
	}
}

// A deployment may serve only one of the two feature sets, but not neither.
func TestLoadRequiresAtLeastOneSource(t *testing.T) {
	env(t, map[string]string{
		"GATEWAY_SOURCES":           "",
		"GATEWAY_IMAGE_SOURCES":     "",
		"GATEWAY_EMBEDDING_SOURCES": "",
	})

	if _, _, err := Load(); err == nil {
		t.Fatal("expected an error when no source is configured")
	}
}

// Embeddings can run on their own, so a vector-only deployment needs no search
// or image configuration.
func TestLoadAllowsEmbeddingOnlyDeployment(t *testing.T) {
	env(t, map[string]string{
		"GATEWAY_SOURCES":           "",
		"GATEWAY_IMAGE_SOURCES":     "",
		"GATEWAY_EMBEDDING_SOURCES": "siliconflow",
	})

	cfg, _, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.EmbeddingSources) != 1 || cfg.EmbeddingSources[0] != "siliconflow" {
		t.Fatalf("embedding sources = %v", cfg.EmbeddingSources)
	}
}

func TestLoadEmbeddingDefaults(t *testing.T) {
	env(t, map[string]string{"GATEWAY_EMBEDDING_SOURCES": "siliconflow"})

	cfg, _, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.EmbeddingModel != "BAAI/bge-m3" {
		t.Errorf("EmbeddingModel = %q", cfg.EmbeddingModel)
	}
	if cfg.EmbeddingRPM != 2000 || cfg.EmbeddingTPM != 500000 {
		t.Errorf("budgets = %d/%d, want 2000/500000", cfg.EmbeddingRPM, cfg.EmbeddingTPM)
	}
	if cfg.EmbeddingWorkers != 8 || cfg.EmbeddingQueueDepth != 512 {
		t.Errorf("workers/depth = %d/%d", cfg.EmbeddingWorkers, cfg.EmbeddingQueueDepth)
	}
	if cfg.EmbeddingMaxAttempts != 0 {
		t.Errorf("EmbeddingMaxAttempts = %d, want 0 (unlimited)", cfg.EmbeddingMaxAttempts)
	}
	if cfg.EmbeddingMaxInputs != 0 || cfg.EmbeddingTruncate != "" {
		t.Errorf("max inputs/truncate = %d/%q", cfg.EmbeddingMaxInputs, cfg.EmbeddingTruncate)
	}
}

func TestLoadRejectsBadEmbeddingLimits(t *testing.T) {
	cases := map[string]map[string]string{
		"zero rpm":        {"GATEWAY_EMBEDDING_RPM": "0"},
		"zero tpm":        {"GATEWAY_EMBEDDING_TPM": "0"},
		"zero workers":    {"GATEWAY_EMBEDDING_WORKERS": "0"},
		"zero depth":      {"GATEWAY_EMBEDDING_QUEUE_DEPTH": "0"},
		"negative tries":  {"GATEWAY_EMBEDDING_MAX_ATTEMPTS": "-1"},
		"zero timeout":    {"GATEWAY_EMBEDDING_TIMEOUT": "0"},
		"negative inputs": {"GATEWAY_EMBEDDING_MAX_INPUTS": "-1"},
		"retry max small": {
			"GATEWAY_EMBEDDING_RETRY_BASE": "10s",
			"GATEWAY_EMBEDDING_RETRY_MAX":  "1s",
		},
	}
	for name, values := range cases {
		t.Run(name, func(t *testing.T) {
			values["GATEWAY_EMBEDDING_SOURCES"] = "siliconflow"
			env(t, values)
			if _, _, err := Load(); err == nil {
				t.Fatal("expected a validation error")
			}
		})
	}
}

func TestLoadRejectsBadEmbeddingTruncate(t *testing.T) {
	env(t, map[string]string{
		"GATEWAY_EMBEDDING_SOURCES":  "siliconflow",
		"GATEWAY_EMBEDDING_TRUNCATE": "middle",
	})
	if _, _, err := Load(); err == nil {
		t.Fatal("expected a validation error")
	}
}

func TestLoadRejectsDuplicateEmbeddingSource(t *testing.T) {
	env(t, map[string]string{
		"GATEWAY_EMBEDDING_SOURCES": "siliconflow,siliconflow",
	})
	if _, _, err := Load(); err == nil {
		t.Fatal("expected a validation error")
	}
}

func TestDescribeIncludesEmbeddings(t *testing.T) {
	env(t, map[string]string{"GATEWAY_EMBEDDING_SOURCES": "siliconflow"})

	cfg, _, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	got := cfg.Describe()
	for _, want := range []string{"embedding_sources=siliconflow", "embedding_model=BAAI/bge-m3", "embedding_rpm=2000"} {
		if !strings.Contains(got, want) {
			t.Errorf("Describe missing %q:\n%s", want, got)
		}
	}
}

// Images can run without search sources, which keeps an image-only deployment
// from needing a TinyFish key.
func TestLoadAllowsImageOnlyDeployment(t *testing.T) {
	env(t, map[string]string{
		"GATEWAY_SOURCES":       "",
		"GATEWAY_IMAGE_SOURCES": "sensenova",
		"GATEWAY_IMAGE_MODELS":  "sensenova-u1.6-lite",
	})

	cfg, _, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.Sources) != 0 || len(cfg.ImageSources) != 1 {
		t.Fatalf("sources = %v, image sources = %v", cfg.Sources, cfg.ImageSources)
	}
}
