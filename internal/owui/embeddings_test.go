package owui

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/77taibai/openwebui-gateway/internal/provider"
)

// fakeEmbedder records the request and returns a canned answer.
type fakeEmbedder struct {
	results []provider.EmbeddingResult
	usage   provider.EmbeddingUsage
	err     error
	got     provider.EmbeddingRequest
}

func (f *fakeEmbedder) Embed(_ *http.Request, req EmbeddingRequest) ([]provider.EmbeddingResult, provider.EmbeddingUsage, error) {
	inputs, err := decodeInput(req.Input)
	if err != nil {
		return nil, provider.EmbeddingUsage{}, err
	}
	f.got = provider.EmbeddingRequest{Input: inputs, User: req.User}
	return f.results, f.usage, f.err
}

func newEmbeddingHandler(e Embedder, model string, opts Options) *Handler {
	h := NewHandler(nil, nil, opts)
	if e != nil {
		h.WithEmbeddings(e, model)
	}
	mux := http.NewServeMux()
	h.EmbeddingRoutes(mux)
	return h
}

func serveEmbedding(t *testing.T, h *Handler, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	h.EmbeddingRoutes(mux)
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func TestEmbeddingsAcceptsStringInput(t *testing.T) {
	e := &fakeEmbedder{
		results: []provider.EmbeddingResult{{Index: 0, Embedding: []float32{0.5, -0.5}}},
		usage:   provider.EmbeddingUsage{PromptTokens: 2, TotalTokens: 2},
	}
	h := newEmbeddingHandler(e, "BAAI/bge-m3", Options{})

	rec := serveEmbedding(t, h, EmbeddingPath, `{"model":"whatever","input":"hello"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body)
	}

	var out EmbeddingResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.Object != "list" || out.Model != "BAAI/bge-m3" {
		t.Fatalf("envelope = %+v", out)
	}
	if len(out.Data) != 1 || out.Data[0].Index != 0 || out.Data[0].Object != "embedding" {
		t.Fatalf("data = %+v", out.Data)
	}
	if out.Usage.TotalTokens != 2 {
		t.Fatalf("usage = %+v", out.Usage)
	}
	if len(e.got.Input) != 1 || e.got.Input[0] != "hello" {
		t.Fatalf("forwarded input = %v", e.got.Input)
	}
}

func TestEmbeddingsAcceptsArrayInputAndKeepsOrder(t *testing.T) {
	// Deliberately out of order: the handler must sort by index.
	e := &fakeEmbedder{
		results: []provider.EmbeddingResult{
			{Index: 2, Embedding: []float32{3}},
			{Index: 0, Embedding: []float32{1}},
			{Index: 1, Embedding: []float32{2}},
		},
		usage: provider.EmbeddingUsage{PromptTokens: 6, TotalTokens: 6},
	}
	h := newEmbeddingHandler(e, "BAAI/bge-m3", Options{})

	rec := serveEmbedding(t, h, EmbeddingPath, `{"input":["a","b","c"]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body)
	}

	var out EmbeddingResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	for i, datum := range out.Data {
		if datum.Index != i {
			t.Fatalf("data[%d].index = %d, want %d", i, datum.Index, i)
		}
	}
}

func TestEmbeddingsServesLegacyPath(t *testing.T) {
	e := &fakeEmbedder{
		results: []provider.EmbeddingResult{{Index: 0, Embedding: []float32{1}}},
		usage:   provider.EmbeddingUsage{PromptTokens: 1, TotalTokens: 1},
	}
	h := newEmbeddingHandler(e, "BAAI/bge-m3", Options{})

	rec := serveEmbedding(t, h, EmbeddingLegacyPath, `{"input":"x"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body)
	}
}

func TestEmbeddingsEncodesBase64(t *testing.T) {
	vector := []float32{1.5, -2.25}
	e := &fakeEmbedder{
		results: []provider.EmbeddingResult{{Index: 0, Embedding: vector}},
		usage:   provider.EmbeddingUsage{PromptTokens: 1, TotalTokens: 1},
	}
	h := newEmbeddingHandler(e, "BAAI/bge-m3", Options{})

	rec := serveEmbedding(t, h, EmbeddingPath, `{"input":"x","encoding_format":"base64"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body)
	}

	var out struct {
		Data []struct {
			Embedding string `json:"embedding"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	raw, err := base64.StdEncoding.DecodeString(out.Data[0].Embedding)
	if err != nil {
		t.Fatalf("base64: %v", err)
	}
	if len(raw) != 8 {
		t.Fatalf("decoded %d bytes, want 8", len(raw))
	}
	for i, want := range vector {
		got := math.Float32frombits(binary.LittleEndian.Uint32(raw[i*4:]))
		if got != want {
			t.Fatalf("float %d = %v, want %v", i, got, want)
		}
	}
}

func TestEmbeddingsRejectsTokenArrayInput(t *testing.T) {
	e := &fakeEmbedder{}
	h := newEmbeddingHandler(e, "BAAI/bge-m3", Options{})

	rec := serveEmbedding(t, h, EmbeddingPath, `{"input":[[1,2,3]]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	var out ErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.Error.Type != "invalid_request_error" {
		t.Fatalf("type = %q", out.Error.Type)
	}
}

func TestEmbeddingsRejectsEmptyInput(t *testing.T) {
	h := newEmbeddingHandler(&fakeEmbedder{}, "BAAI/bge-m3", Options{})

	for _, body := range []string{`{}`, `{"input":""}`, `{"input":[]}`, `{"input":[""]}`} {
		rec := serveEmbedding(t, h, EmbeddingPath, body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("body %s: status = %d, want 400", body, rec.Code)
		}
	}
}

func TestEmbeddingsRejectsUnknownEncodingFormat(t *testing.T) {
	h := newEmbeddingHandler(&fakeEmbedder{}, "BAAI/bge-m3", Options{})

	rec := serveEmbedding(t, h, EmbeddingPath, `{"input":"x","encoding_format":"hex"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func TestEmbeddingsEnforcesMaxInputs(t *testing.T) {
	h := newEmbeddingHandler(&fakeEmbedder{}, "BAAI/bge-m3", Options{MaxEmbeddingInputs: 2})

	rec := serveEmbedding(t, h, EmbeddingPath, `{"input":["a","b","c"]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func TestEmbeddingsReturns503WhenNotConfigured(t *testing.T) {
	h := NewHandler(nil, nil, Options{})

	rec := serveEmbedding(t, h, EmbeddingPath, `{"input":"x"}`)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
}

func TestEmbeddingsMapsRateLimitError(t *testing.T) {
	e := &fakeEmbedder{err: &provider.HTTPError{
		Source:     "siliconflow",
		StatusCode: http.StatusTooManyRequests,
		Body:       "TPM limit reached",
	}}
	h := newEmbeddingHandler(e, "BAAI/bge-m3", Options{})

	rec := serveEmbedding(t, h, EmbeddingPath, `{"input":"x"}`)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", rec.Code)
	}
	var out ErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.Error.Type != "rate_limit_error" || out.Error.Message != "TPM limit reached" {
		t.Fatalf("error = %+v", out.Error)
	}
}

func TestEmbeddingsMapsBadRequestError(t *testing.T) {
	e := &fakeEmbedder{err: &provider.HTTPError{
		Source:     "siliconflow",
		StatusCode: http.StatusBadRequest,
		Body:       `{"message":"input too long"}`,
	}}
	h := newEmbeddingHandler(e, "BAAI/bge-m3", Options{})

	rec := serveEmbedding(t, h, EmbeddingPath, `{"input":"x"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	var out ErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.Error.Type != "invalid_request_error" {
		t.Fatalf("type = %q", out.Error.Type)
	}
}

func TestEmbeddingsMapsServerErrorToBadGateway(t *testing.T) {
	e := &fakeEmbedder{err: errors.New("boom")}
	h := newEmbeddingHandler(e, "BAAI/bge-m3", Options{})

	rec := serveEmbedding(t, h, EmbeddingPath, `{"input":"x"}`)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
}

func TestEmbeddingsRequiresAuth(t *testing.T) {
	e := &fakeEmbedder{}
	h := newEmbeddingHandler(e, "BAAI/bge-m3", Options{APIKeys: []string{"secret"}})

	mux := http.NewServeMux()
	h.EmbeddingRoutes(mux)
	req := httptest.NewRequest(http.MethodPost, EmbeddingPath, strings.NewReader(`{"input":"x"}`))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
}

func TestEmbeddingsRejectsGet(t *testing.T) {
	h := newEmbeddingHandler(&fakeEmbedder{}, "BAAI/bge-m3", Options{})

	mux := http.NewServeMux()
	h.EmbeddingRoutes(mux)
	req := httptest.NewRequest(http.MethodGet, EmbeddingPath, nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", rec.Code)
	}
}

func TestEmbeddingsFallsBackToEstimatedUsage(t *testing.T) {
	e := &fakeEmbedder{
		results: []provider.EmbeddingResult{{Index: 0, Embedding: []float32{1}}},
		// Zero usage: the handler must estimate instead of reporting 0.
	}
	h := newEmbeddingHandler(e, "BAAI/bge-m3", Options{})

	rec := serveEmbedding(t, h, EmbeddingPath, `{"input":"hello world"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body)
	}
	var out EmbeddingResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.Usage.TotalTokens == 0 {
		t.Fatal("usage.total_tokens = 0, want an estimate")
	}
}

func TestV1ModelsListsEmbeddingModel(t *testing.T) {
	h := newEmbeddingHandler(&fakeEmbedder{}, "BAAI/bge-m3", Options{})

	mux := http.NewServeMux()
	h.EmbeddingRoutes(mux)
	req := httptest.NewRequest(http.MethodGet, ModelsV1Path, nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var out ImageModelList
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(out.Data) != 1 || out.Data[0].ID != "BAAI/bge-m3" {
		t.Fatalf("data = %+v", out.Data)
	}
}

func TestEstimateTokens(t *testing.T) {
	cases := []struct {
		name string
		in   string
		min  int
	}{
		{"empty", "", 0},
		{"ascii", "hello world", 2},
		{"cjk", "你好世界", 4},
		{"mixed", "hello 世界", 3},
	}
	for _, tc := range cases {
		if got := EstimateTokens(tc.in); got < tc.min {
			t.Errorf("%s: EstimateTokens = %d, want >= %d", tc.name, got, tc.min)
		}
	}
}

func TestEncodeBase64RoundTrip(t *testing.T) {
	vector := []float32{0, 1, -1, 0.25}
	raw, err := base64.StdEncoding.DecodeString(encodeBase64(vector))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(raw) != 4*len(vector) {
		t.Fatalf("len = %d, want %d", len(raw), 4*len(vector))
	}
	for i, want := range vector {
		got := math.Float32frombits(binary.LittleEndian.Uint32(raw[i*4:]))
		if got != want {
			t.Fatalf("float %d = %v, want %v", i, got, want)
		}
	}
}

func TestEmbeddingServiceRejectsBadInputBeforeQueue(t *testing.T) {
	called := false
	svc := NewEmbeddingService("BAAI/bge-m3", func(context.Context, provider.EmbeddingRequest) ([]provider.EmbeddingResult, provider.EmbeddingUsage, error) {
		called = true
		return nil, provider.EmbeddingUsage{}, nil
	})

	req := httptest.NewRequest(http.MethodPost, EmbeddingPath, nil)
	if _, _, err := svc.Embed(req, EmbeddingRequest{Input: json.RawMessage(`[[1,2]]`)}); err == nil {
		t.Fatal("Embed succeeded, want an error")
	}
	if called {
		t.Fatal("queue was called for an invalid input")
	}
}
