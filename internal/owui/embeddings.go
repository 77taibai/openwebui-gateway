package owui

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/77taibai/openwebui-gateway/internal/provider"
)

// Embedder turns texts into vectors.
type Embedder interface {
	Embed(r *http.Request, req EmbeddingRequest) ([]provider.EmbeddingResult, provider.EmbeddingUsage, error)
}

// EmbeddingService adapts the queue to the HTTP-facing interface.
//
// The queue is what enforces the upstream rate limit, so a request here blocks
// until it is accepted or the client goes away; that is why the handler passes
// the request context straight through.
type EmbeddingService struct {
	embed func(ctx context.Context, req provider.EmbeddingRequest) ([]provider.EmbeddingResult, provider.EmbeddingUsage, error)
	// model is the model id advertised to clients, which is also the model the
	// upstream is asked for.
	model string
}

// NewEmbeddingService wires the handler to the given routing function. A nil
// function disables the endpoint, which then answers 503.
func NewEmbeddingService(
	model string,
	embed func(ctx context.Context, req provider.EmbeddingRequest) ([]provider.EmbeddingResult, provider.EmbeddingUsage, error),
) *EmbeddingService {
	return &EmbeddingService{embed: embed, model: model}
}

// Embed implements Embedder.
func (s *EmbeddingService) Embed(r *http.Request, req EmbeddingRequest) ([]provider.EmbeddingResult, provider.EmbeddingUsage, error) {
	if s.embed == nil {
		return nil, provider.EmbeddingUsage{}, errors.New("embeddings are not configured")
	}
	inputs, err := decodeInput(req.Input)
	if err != nil {
		return nil, provider.EmbeddingUsage{}, err
	}
	return s.embed(RequestContext(r), provider.EmbeddingRequest{
		Input:  inputs,
		User:   strings.TrimSpace(req.User),
		Caller: CallerFrom(r),
	})
}

// WithEmbeddings enables the embeddings endpoint. Passing nil leaves it
// disabled, which makes the route answer 503.
func (h *Handler) WithEmbeddings(embedder Embedder, model string) *Handler {
	h.embedder = embedder
	h.embedModel = model
	return h
}

// EmbeddingRoutes registers the OpenAI-compatible embeddings routes on mux.
func (h *Handler) EmbeddingRoutes(mux *http.ServeMux) {
	mux.Handle(EmbeddingPath, h.authenticate(http.HandlerFunc(h.handleEmbeddings)))
	mux.Handle(EmbeddingLegacyPath, h.authenticate(http.HandlerFunc(h.handleEmbeddings)))
	if h.embedModel != "" {
		mux.Handle(ModelsV1Path, h.authenticate(http.HandlerFunc(h.handleV1Models)))
	}
}

// handleEmbeddings serves POST /v1/embeddings and POST /embeddings.
//
// Unlike search, a failure is reported honestly: OpenAI clients show the error
// and retry on 429, so masking it as an empty success would silently corrupt a
// knowledge base.
func (h *Handler) handleEmbeddings(w http.ResponseWriter, r *http.Request) {
	start := time.Now()

	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		h.writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	if h.embedder == nil {
		h.writeError(w, http.StatusServiceUnavailable, "invalid_request_error", "embeddings are not configured")
		return
	}

	// A request may wait in the rate-limit queue until the client leaves, which
	// can be longer than the server's write timeout. Clearing the deadline here
	// keeps a queued request from being cut off mid-wait; the request context
	// still bounds it.
	if err := http.NewResponseController(w).SetWriteDeadline(time.Time{}); err != nil && !errors.Is(err, http.ErrNotSupported) {
		h.log.Debug("cannot clear write deadline", "error", err)
	}

	var req EmbeddingRequest
	if err := h.decode(w, r, &req); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid request body: "+err.Error())
		return
	}

	inputs, err := decodeInput(req.Input)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	if h.opts.MaxEmbeddingInputs > 0 && len(inputs) > h.opts.MaxEmbeddingInputs {
		h.writeError(w, http.StatusBadRequest, "invalid_request_error",
			"too many inputs: "+itoa(len(inputs))+" (limit "+itoa(h.opts.MaxEmbeddingInputs)+")")
		return
	}

	format := normaliseEncodingFormat(req.EncodingFormat)
	if format == "" {
		h.writeError(w, http.StatusBadRequest, "invalid_request_error",
			"encoding_format must be float or base64")
		return
	}

	caller := readCaller(r)
	h.log.Debug("embedding request",
		"inputs", len(inputs),
		"encoding_format", format,
		"user", caller.Name,
	)

	results, usage, err := h.embedder.Embed(r, req)
	if err != nil {
		h.log.Error("embedding failed", "inputs", len(inputs), "error", err)
		h.writeUpstreamError(w, err)
		return
	}
	if len(results) == 0 {
		h.writeError(w, http.StatusBadGateway, "upstream_error", "upstream returned no embeddings")
		return
	}

	// Order by index so the response matches the request even if the upstream
	// returned the vectors out of order.
	sort.SliceStable(results, func(i, j int) bool { return results[i].Index < results[j].Index })

	out := EmbeddingResponse{
		Object: "list",
		Model:  h.embedModel,
		Data:   make([]EmbeddingDatum, 0, len(results)),
		Usage: EmbeddingUsage{
			PromptTokens: usage.PromptTokens,
			TotalTokens:  usage.TotalTokens,
		},
	}
	if out.Usage.TotalTokens == 0 {
		// The upstream omits usage on some plans; fall back to the local
		// estimate so the field is never zero when it is required.
		estimated := EstimateTokens(strings.Join(inputs, "\n"))
		out.Usage.PromptTokens = estimated
		out.Usage.TotalTokens = estimated
	}
	for _, res := range results {
		datum := EmbeddingDatum{Object: "embedding", Index: res.Index}
		if format == "base64" {
			datum.Embedding = encodeBase64(res.Embedding)
		} else {
			datum.Embedding = res.Embedding
		}
		out.Data = append(out.Data, datum)
	}

	h.log.Info("embedding response",
		"inputs", len(inputs),
		"tokens", out.Usage.TotalTokens,
		"duration", time.Since(start).Round(time.Millisecond),
	)
	writeJSON(w, http.StatusOK, out)
}

// handleV1Models serves GET /v1/models so an OpenAI client can discover the
// embedding model.
func (h *Handler) handleV1Models(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		h.writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	writeJSON(w, http.StatusOK, ImageModelList{
		Object: "list",
		Data: []ImageModel{{
			ID:      h.embedModel,
			Object:  "model",
			Created: h.created,
			OwnedBy: "siliconflow",
		}},
	})
}

// writeUpstreamError maps an upstream failure onto an OpenAI error envelope.
func (h *Handler) writeUpstreamError(w http.ResponseWriter, err error) {
	status := http.StatusBadGateway
	kind := "upstream_error"
	message := err.Error()

	var httpErr *provider.HTTPError
	if errors.As(err, &httpErr) {
		message = httpErr.Body
		if message == "" {
			message = httpErr.Error()
		}
		switch {
		case httpErr.StatusCode == http.StatusTooManyRequests:
			status = http.StatusTooManyRequests
			kind = "rate_limit_error"
		case httpErr.StatusCode >= 400 && httpErr.StatusCode < 500:
			// A 400 means the input itself was rejected (for example an
			// over-long text), so report it as a client error rather than a
			// gateway fault.
			status = httpErr.StatusCode
			kind = "invalid_request_error"
		}
	}
	if errors.Is(err, context.Canceled) {
		// The client is gone; writing a body would fail anyway.
		return
	}
	h.writeError(w, status, kind, message)
}

// writeError writes an OpenAI error envelope.
func (h *Handler) writeError(w http.ResponseWriter, status int, kind, message string) {
	writeJSON(w, status, ErrorResponse{Error: ErrorDetail{
		Message: message,
		Type:    kind,
		Code:    status,
	}})
}

// decodeInput turns the raw input field into the texts to embed.
//
// The string form and the array-of-strings form are accepted. An
// array-of-token-arrays is rejected because recovering the text would need the
// model's vocabulary, which the gateway deliberately does not ship.
func decodeInput(raw json.RawMessage) ([]string, error) {
	if len(raw) == 0 {
		return nil, errors.New("input is required")
	}

	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		if strings.TrimSpace(single) == "" {
			return nil, errors.New("input must not be empty")
		}
		return []string{single}, nil
	}

	var many []json.RawMessage
	if err := json.Unmarshal(raw, &many); err != nil {
		return nil, errors.New("input must be a string or an array of strings")
	}
	if len(many) == 0 {
		return nil, errors.New("input must contain at least one string")
	}

	out := make([]string, 0, len(many))
	for _, item := range many {
		var s string
		if err := json.Unmarshal(item, &s); err != nil {
			return nil, errors.New("input must be a string or an array of strings; token arrays are not supported")
		}
		if strings.TrimSpace(s) == "" {
			return nil, errors.New("input must not contain empty strings")
		}
		out = append(out, s)
	}
	return out, nil
}

// normaliseEncodingFormat canonicalises the format field. An empty value means
// float, which is the documented default. An unrecognised value returns "".
func normaliseEncodingFormat(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "float":
		return "float"
	case "base64":
		return "base64"
	default:
		return ""
	}
}

// encodeBase64 renders a vector the way the OpenAI API does: little-endian
// float32 bytes, base64 encoded. Doing it locally keeps the output independent
// of how the upstream implements its own base64 mode.
func encodeBase64(v []float32) string {
	buf := make([]byte, 4*len(v))
	for i, f := range v {
		binary.LittleEndian.PutUint32(buf[i*4:], math.Float32bits(f))
	}
	return base64.StdEncoding.EncodeToString(buf)
}

// EstimateTokens approximates how many tokens a text costs, for the local TPM
// budget only.
//
// It is not a length check: deciding whether a text fits in the model's context
// needs the model's own vocabulary, which the gateway does not ship. The
// estimate deliberately over-counts, because under-counting would let the
// gateway exceed the upstream budget.
func EstimateTokens(s string) int {
	if s == "" {
		return 0
	}

	cjk, other := 0, 0
	for _, r := range s {
		switch {
		case unicode.Is(unicode.Han, r), unicode.Is(unicode.Hangul, r),
			unicode.Is(unicode.Hiragana, r), unicode.Is(unicode.Katakana, r),
			isFullWidth(r):
			cjk++
		default:
			other += utf8.RuneLen(r)
		}
	}

	// CJK: roughly one token per character for XLM-R style vocabularies.
	// Everything else: roughly four bytes per token.
	tokens := cjk + (other+3)/4
	if tokens == 0 {
		tokens = 1
	}
	// A 10% margin absorbs punctuation and subword splits.
	return tokens + tokens/10
}

// isFullWidth reports whether r is a full-width or wide character, which
// tokenises like CJK in practice.
func isFullWidth(r rune) bool {
	switch {
	case r >= 0x3000 && r <= 0x303F: // CJK punctuation
		return true
	case r >= 0xFF00 && r <= 0xFFEF: // full-width forms
		return true
	case r >= 0xAC00 && r <= 0xD7AF: // Hangul syllables
		return true
	}
	return false
}

// itoa avoids importing strconv in this file for two calls.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}
