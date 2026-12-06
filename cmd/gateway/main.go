// Command gateway bridges Open WebUI's `external` web search provider to one
// or more upstream search sources.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/77taibai/openwebui-gateway/internal/config"
	"github.com/77taibai/openwebui-gateway/internal/dotenv"
	"github.com/77taibai/openwebui-gateway/internal/envx"
	"github.com/77taibai/openwebui-gateway/internal/orchestrate"
	"github.com/77taibai/openwebui-gateway/internal/owui"
	"github.com/77taibai/openwebui-gateway/internal/provider"
	"github.com/77taibai/openwebui-gateway/internal/provider/sensenova"
	"github.com/77taibai/openwebui-gateway/internal/provider/siliconflow"
	"github.com/77taibai/openwebui-gateway/internal/provider/tinyfish"
	"github.com/77taibai/openwebui-gateway/internal/queue"
	"github.com/77taibai/openwebui-gateway/internal/ratelimit"
)

// gatewayName is the binary name and the prefix of every environment variable.
const gatewayName = "openwebui-gateway"

// version is overridden at build time with -ldflags.
var version = "dev"

func main() {
	if isHealthcheckArgs(os.Args[1:]) {
		if err := selfHealthcheck(); err != nil {
			fmt.Fprintln(os.Stderr, "healthcheck:", err)
			os.Exit(1)
		}
		return
	}

	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "fatal:", err)
		os.Exit(1)
	}
}

// isHealthcheckArgs reports whether the process was started as a self-probe.
//
// The runtime image is distroless, so it ships no shell, no curl and no wget.
// A container health check therefore has to be the gateway binary itself:
// `["CMD", "/gateway", "-healthcheck"]` exits 0 only when /healthz answers 200.
func isHealthcheckArgs(args []string) bool {
	if len(args) != 1 {
		return false
	}
	return args[0] == "-healthcheck" || args[0] == "--healthcheck"
}

// selfHealthcheck probes the local /healthz endpoint and returns nil on 200.
func selfHealthcheck() error {
	target, err := healthcheckURL(os.Getenv("GATEWAY_LISTEN_ADDR"))
	if err != nil {
		return err
	}

	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(target)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s returned %s", target, resp.Status)
	}
	return nil
}

// healthcheckURL turns the listen address into a loopback URL. Wildcard hosts
// such as "" (from ":8000"), "0.0.0.0" and "::" are not dialable, so they map
// to loopback while an explicit host is kept as configured.
func healthcheckURL(listenAddr string) (string, error) {
	addr := strings.TrimSpace(listenAddr)
	if addr == "" {
		addr = ":8000"
	}

	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", fmt.Errorf("parse GATEWAY_LISTEN_ADDR %q: %w", addr, err)
	}
	switch host {
	case "", "0.0.0.0", "::":
		host = "127.0.0.1"
	}

	return (&url.URL{
		Scheme: "http",
		Host:   net.JoinHostPort(host, port),
		Path:   config.HealthPath,
	}).String(), nil
}

func run() error {
	if err := loadEnvFile(); err != nil {
		return err
	}

	cfg, reader, err := config.Load()
	if err != nil {
		return fmt.Errorf("invalid configuration:\n%w", err)
	}

	log := newLogger(cfg.LogLevelValue())
	slog.SetDefault(log)

	registry := provider.NewRegistry()
	if err := registerSources(registry); err != nil {
		return err
	}

	sources := make([]orchestrate.Source, 0, len(cfg.Sources))
	for _, name := range cfg.Sources {
		built, err := registry.Build(name, config.Scoped(reader, name))
		if err != nil {
			return err
		}
		src := orchestrate.Source{Name: built.Name()}
		if s, ok := built.(provider.Searcher); ok {
			src.Searcher = s
		}
		if f, ok := built.(provider.Fetcher); ok {
			src.Fetcher = f
		}
		if src.Searcher == nil && src.Fetcher == nil {
			return fmt.Errorf("source %q supports neither search nor fetch", name)
		}
		sources = append(sources, src)
	}

	// Image sources are built separately so the same upstream can serve search
	// and images, or only one of them, without duplicating its configuration.
	imageSources := make([]orchestrate.Source, 0, len(cfg.ImageSources))
	for _, name := range cfg.ImageSources {
		built, err := registry.Build(name, config.Scoped(reader, name))
		if err != nil {
			return err
		}
		src := orchestrate.Source{Name: built.Name()}
		if g, ok := built.(provider.ImageGenerator); ok {
			src.ImageGenerator = g
		}
		if e, ok := built.(provider.ImageEditor); ok {
			src.ImageEditor = e
		}
		if src.ImageGenerator == nil && src.ImageEditor == nil {
			return fmt.Errorf("image source %q supports neither generation nor editing", name)
		}
		imageSources = append(imageSources, src)
	}

	orch := orchestrate.New(sources, orchestrate.Options{
		Strategy:            orchestrate.Strategy(cfg.Strategy),
		SearchTimeout:       cfg.SearchTimeout,
		FetchTimeout:        cfg.FetchTimeout,
		MaxResultsPerSource: cfg.MaxResultsPerSource,
	}, log)

	imageOrch := orchestrate.New(imageSources, orchestrate.Options{
		Strategy:     orchestrate.Strategy(cfg.Strategy),
		ImageTimeout: cfg.ImageTimeout,
	}, log)

	// Embeddings bypass the orchestrator: the upstream is rate limited per
	// account, so a single provider sits behind a shared queue instead of a
	// fallback chain.
	embedder, dispatcher, err := buildEmbeddings(cfg, reader, log)
	if err != nil {
		return err
	}
	if dispatcher != nil {
		// Stop the queue after the HTTP server drains, so in-flight requests
		// can still finish.
		defer dispatcher.Close()
	}

	service := owui.NewService(orch.Search, orch.Fetch)
	handler := owui.NewHandler(service, service, owui.Options{
		APIKeys:             cfg.APIKeys,
		MaxBodyBytes:        cfg.MaxBodyBytes,
		MaxSearchCount:      cfg.MaxSearchCount,
		MaxFetchURLs:        cfg.MaxFetchURLs,
		MaxSnippetChars:     2000,
		MaxImageBodyBytes:   cfg.MaxImageBodyBytes,
		MaxImageMemoryBytes: cfg.MaxImageMemoryBytes,
		MaxImageBytes:       cfg.MaxImageBytes,
		MaxEditImages:       cfg.MaxEditImages,
		ImageModels:         cfg.ImageModels,
		MaxEmbeddingInputs:  cfg.EmbeddingMaxInputs,
		Log:                 log,
	})
	if len(imageSources) > 0 {
		handler.WithImages(owui.NewImageService(imageOrch.Generate, imageOrch.Edit))
	}
	if embedder != nil {
		handler.WithEmbeddings(embedder, cfg.EmbeddingModel)
	}

	mux := handler.Routes(config.SearchPath, config.FetchPath, config.HealthPath)
	handler.ImageRoutes(mux)
	handler.EmbeddingRoutes(mux)

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           accessLog(log, mux),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		// Fetch calls can wait on several upstream batches, so the write
		// timeout stays above the per-source fetch budget. The embeddings
		// handler clears its own deadline, because a request may legitimately
		// wait in the rate-limit queue for longer than any fixed budget.
		WriteTimeout: cfg.FetchTimeout + 30*time.Second,
		IdleTimeout:  120 * time.Second,
		ErrorLog:     slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}

	log.Info("starting "+gatewayName,
		"version", version,
		"config", cfg.Describe(),
		"sources", orch.Sources(),
	)

	return serve(srv, log)
}

// buildEmbeddings wires the SiliconFlow provider behind a shared rate limiter
// and queue.
//
// Both return values are nil when no embedding source is configured, which
// leaves the endpoints disabled.
func buildEmbeddings(cfg config.Config, reader *envx.Reader, log *slog.Logger) (owui.Embedder, *queue.Dispatcher, error) {
	if len(cfg.EmbeddingSources) == 0 {
		return nil, nil, nil
	}
	if len(cfg.EmbeddingSources) > 1 {
		// The budget is per account, so a second upstream would share the same
		// limit and only make the queue's accounting wrong.
		return nil, nil, fmt.Errorf(
			"GATEWAY_EMBEDDING_SOURCES must list exactly one source, got %v",
			cfg.EmbeddingSources,
		)
	}

	name := cfg.EmbeddingSources[0]
	if name != siliconflow.Name {
		return nil, nil, fmt.Errorf(
			"unknown embedding source %q (available: %s)",
			name, siliconflow.Name,
		)
	}

	built, err := siliconflow.New(config.Scoped(reader, name))
	if err != nil {
		return nil, nil, err
	}
	embed, ok := built.(provider.Embedder)
	if !ok {
		return nil, nil, fmt.Errorf("embedding source %q does not implement embeddings", name)
	}

	limit := ratelimit.New(cfg.EmbeddingRPM, cfg.EmbeddingTPM)
	dispatcher := queue.New(limit, queue.Options{
		Workers:     cfg.EmbeddingWorkers,
		Depth:       cfg.EmbeddingQueueDepth,
		MaxAttempts: cfg.EmbeddingMaxAttempts,
		BaseBackoff: cfg.EmbeddingRetryBase,
		MaxBackoff:  cfg.EmbeddingRetryMax,
		Log:         log,
	})
	dispatcher.SetRetryAfter(queue.RetryAfterFromError)

	log.Info("embeddings enabled",
		"source", name,
		"model", cfg.EmbeddingModel,
		"rpm", cfg.EmbeddingRPM,
		"tpm", cfg.EmbeddingTPM,
		"workers", cfg.EmbeddingWorkers,
		"queue_depth", cfg.EmbeddingQueueDepth,
		"truncate", cfg.EmbeddingTruncate,
	)

	service := owui.NewEmbeddingService(cfg.EmbeddingModel, func(ctx context.Context, req provider.EmbeddingRequest) ([]provider.EmbeddingResult, provider.EmbeddingUsage, error) {
		// Estimate the token charge once, outside the retry loop, so every
		// attempt is billed the same amount.
		tokens := 0
		for _, in := range req.Input {
			tokens += owui.EstimateTokens(in)
		}
		req.Truncate = cfg.EmbeddingTruncate

		var results []provider.EmbeddingResult
		var usage provider.EmbeddingUsage
		err := dispatcher.Submit(ctx, tokens, func(ctx context.Context) error {
			var callErr error
			results, usage, callErr = embed.Embed(ctx, req)
			return callErr
		})
		if err != nil {
			return nil, provider.EmbeddingUsage{}, err
		}
		return results, usage, nil
	})

	return service, dispatcher, nil
}

// registerSources is the single place a new upstream is added.
func registerSources(r *provider.Registry) error {
	if err := r.Register(tinyfish.Name, tinyfish.New); err != nil {
		return err
	}
	if err := r.Register(sensenova.Name, sensenova.New); err != nil {
		return err
	}
	return r.Register(siliconflow.Name, siliconflow.New)
}

// loadEnvFile applies a .env file before configuration is read.
//
// The default is ".env" in the working directory and a missing file is fine, so
// the same binary works unchanged in a container where variables come from the
// runtime. A file named explicitly with GATEWAY_ENV_FILE must exist, because
// asking for one and silently getting none is a configuration bug.
func loadEnvFile() error {
	path, explicit := os.LookupEnv("GATEWAY_ENV_FILE")
	path = strings.TrimSpace(path)
	if path == "" {
		path = ".env"
		explicit = false
	}

	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, fs.ErrNotExist) && !explicit {
			return nil
		}
		return fmt.Errorf("cannot read env file: %w", err)
	}

	res, err := dotenv.Load(dotenv.Options{Path: path})
	if err != nil {
		return fmt.Errorf("invalid env file: %w", err)
	}
	if res.Loaded > 0 || res.Skipped > 0 {
		// The logger is configured from the file being loaded, so this line still
		// goes through the default logger and uses its format.
		slog.Info("loaded env file",
			"path", res.Path,
			"applied", res.Loaded,
			"kept_from_environment", res.Skipped,
		)
	}
	return nil
}

func serve(srv *http.Server, log *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		log.Info("shutdown requested")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("graceful shutdown failed: %w", err)
	}
	log.Info("stopped")
	return nil
}

func newLogger(level slog.Level) *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: level}))
}

// accessLog records one line per request at debug level and promotes 5xx
// responses to warnings.
func accessLog(log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)

		attrs := []any{
			"method", r.Method,
			"path", r.URL.Path,
			"status", rec.status,
			"duration", time.Since(start).Round(time.Millisecond),
		}
		if rec.status >= http.StatusInternalServerError {
			log.Warn("request", attrs...)
			return
		}
		log.Debug("request", attrs...)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}
