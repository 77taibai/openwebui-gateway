package owui

import (
	"crypto/subtle"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// Handler serves the two endpoints Open WebUI calls.

// Searcher answers a query with normalised hits.
type Searcher interface {
	Search(r *http.Request, req SearchRequest) ([]SearchResult, error)
}

// Fetcher loads page content for a batch of URLs.
type Fetcher interface {
	Fetch(r *http.Request, req FetchRequest) ([]FetchResult, error)
}

// Options configures the HTTP layer.
type Options struct {
	// APIKeys are accepted as bearer tokens. Empty means inbound
	// authentication is disabled.
	APIKeys []string
	// MaxBodyBytes caps request bodies.
	MaxBodyBytes int64
	// MaxSearchCount caps the result count a caller may ask for.
	MaxSearchCount int
	// MaxFetchURLs caps how many URLs one fetch call may request.
	MaxFetchURLs int
	// MaxSnippetChars truncates snippets forwarded to Open WebUI.
	MaxSnippetChars int
	// MaxImageBodyBytes caps the whole multipart body of an image edit.
	MaxImageBodyBytes int64
	// MaxImageMemoryBytes is how much of a multipart body is kept in memory
	// before spilling to disk.
	MaxImageMemoryBytes int64
	// MaxImageBytes caps a single uploaded image.
	MaxImageBytes int64
	// MaxEditImages caps how many reference images one edit forwards upstream.
	MaxEditImages int
	// ImageModels is the model list advertised on /models and /model/info.
	// Empty disables those endpoints.
	ImageModels []string
	// MaxEmbeddingInputs caps how many texts one embeddings request may carry.
	// Zero means no cap.
	MaxEmbeddingInputs int
	// ImagePrefix is prepended to the image paths, so one process can serve
	// search and images from separate URL trees if a deployment needs it.
	ImagePrefix string
	Log         *slog.Logger
}

// Handler is the Open WebUI protocol adapter.
type Handler struct {
	searcher   Searcher
	fetcher    Fetcher
	images     *ImageService
	embedder   Embedder
	embedModel string
	created    int64
	opts       Options
	keys       []string
	log        *slog.Logger
}

// NewHandler builds a handler. Either dependency may be nil when that endpoint
// should answer with an empty array.
func NewHandler(searcher Searcher, fetcher Fetcher, opts Options) *Handler {
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}
	if opts.MaxBodyBytes <= 0 {
		opts.MaxBodyBytes = 1 << 20
	}
	if opts.MaxImageBodyBytes <= 0 {
		opts.MaxImageBodyBytes = 32 << 20
	}
	if opts.MaxImageMemoryBytes <= 0 {
		opts.MaxImageMemoryBytes = 8 << 20
	}
	if opts.MaxImageBytes <= 0 {
		opts.MaxImageBytes = 10 << 20
	}
	if opts.MaxEditImages <= 0 {
		opts.MaxEditImages = 5
	}
	return &Handler{
		searcher: searcher,
		fetcher:  fetcher,
		opts:     opts,
		keys:     dedupeKeys(opts.APIKeys),
		log:      log,
		created:  time.Now().Unix(),
	}
}

// WithImages enables the image endpoints. Passing nil leaves them disabled,
// which makes /images/generations and /images/edits answer 503.
func (h *Handler) WithImages(images *ImageService) *Handler {
	h.images = images
	return h
}

// dedupeKeys drops empty and repeated tokens so a stray comma cannot create an
// empty accepted key.
func dedupeKeys(in []string) []string {
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, k := range in {
		if k = strings.TrimSpace(k); k == "" {
			continue
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, k)
	}
	return out
}

// Routes returns the mux serving /search, /fetch and /healthz.
func (h *Handler) Routes(searchPath, fetchPath, healthPath string) *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle(searchPath, h.authenticate(http.HandlerFunc(h.handleSearch)))
	mux.Handle(fetchPath, h.authenticate(http.HandlerFunc(h.handleFetch)))
	if healthPath != "" {
		mux.HandleFunc(healthPath, h.handleHealth)
	}
	return mux
}

// ImageRoutes registers the OpenAI-compatible image endpoints on mux.
//
// Paths match what Open WebUI appends to the configured base URL:
// {url}/images/generations, {url}/images/edits, {url}/models and
// {url}/model/info.
func (h *Handler) ImageRoutes(mux *http.ServeMux) {
	mux.Handle(h.imagePath(ImageGenerationsPath), h.authenticate(http.HandlerFunc(h.handleImageGenerations)))
	mux.Handle(h.imagePath(ImageEditsPath), h.authenticate(http.HandlerFunc(h.handleImageEdits)))
	if len(h.opts.ImageModels) > 0 {
		mux.Handle(h.imagePath(ModelsPath), h.authenticate(http.HandlerFunc(h.handleModels)))
		mux.Handle(h.imagePath(ModelInfoPath), h.authenticate(http.HandlerFunc(h.handleModelInfo)))
	}
}

// imagePath joins the image prefix with a fixed suffix.
func (h *Handler) imagePath(suffix string) string {
	prefix := strings.TrimRight(h.opts.ImagePrefix, "/")
	if prefix == "" {
		return suffix
	}
	return prefix + suffix
}

func (h *Handler) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// authenticate enforces the bearer token when at least one key is configured.
// Any configured key is accepted, which allows rolling a key over without
// reconfiguring Open WebUI first.
//
// Open WebUI always sends the Authorization header, using the literal value
// "Bearer " when no key is set, so an empty key list disables the check
// entirely rather than rejecting that empty token.
func (h *Handler) authenticate(next http.Handler) http.Handler {
	if len(h.keys) == 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !h.authorized(r.Header.Get("Authorization")) {
			h.log.Warn("rejected request with invalid credentials",
				"path", r.URL.Path,
				"remote", r.RemoteAddr,
			)
			w.Header().Set("WWW-Authenticate", `Bearer realm="openwebui-gateway"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// authorized reports whether the Authorization header matches any configured
// key. Comparison is constant time so a wrong key cannot be probed by timing.
func (h *Handler) authorized(header string) bool {
	token, ok := strings.CutPrefix(header, "Bearer ")
	if !ok {
		return false
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return false
	}

	var match bool
	for _, key := range h.keys {
		if subtle.ConstantTimeCompare([]byte(token), []byte(key)) == 1 {
			match = true
		}
	}
	return match
}

// readCaller extracts the identity headers Open WebUI forwards.
func readCaller(r *http.Request) UserHeaders {
	return UserHeaders{
		Name:   strings.TrimSpace(r.Header.Get(HeaderUserName)),
		ID:     strings.TrimSpace(r.Header.Get(HeaderUserID)),
		Email:  strings.TrimSpace(r.Header.Get(HeaderUserEmail)),
		Role:   strings.TrimSpace(r.Header.Get(HeaderUserRole)),
		ChatID: strings.TrimSpace(r.Header.Get(HeaderChatID)),
	}
}
