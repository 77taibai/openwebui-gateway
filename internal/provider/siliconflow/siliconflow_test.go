package siliconflow

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/77taibai/openwebui-gateway/internal/httpx"
	"github.com/77taibai/openwebui-gateway/internal/provider"
)

// newTestProvider points a provider at a local server.
func newTestProvider(t *testing.T, url string, keys ...string) *Provider {
	t.Helper()
	if len(keys) == 0 {
		keys = []string{"k1"}
	}
	return &Provider{
		opts: Options{
			APIKeys: keys,
			Model:   DefaultModel,
			Timeout: 5 * time.Second,
		},
		client:  httpx.NewClient(5 * time.Second),
		log:     slog.Default(),
		baseURL: url,
	}
}

func TestEmbedSendsConfiguredModelAndFloatFormat(t *testing.T) {
	var got apiEmbeddingRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" {
			t.Errorf("path = %q, want /v1/embeddings", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer k1" {
			t.Errorf("Authorization = %q", got)
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		writeJSON(w, apiEmbeddingResponse{
			Object: "list",
			Model:  DefaultModel,
			Data:   []apiEmbedding{{Object: "embedding", Index: 0, Embedding: []float32{0.1, 0.2}}},
			Usage:  apiUsage{PromptTokens: 3, TotalTokens: 3},
		})
	}))
	defer srv.Close()

	p := newTestProvider(t, srv.URL)
	res, usage, err := p.Embed(context.Background(), provider.EmbeddingRequest{
		Input: []string{"hello"},
		User:  "u-1",
	})
	if err != nil {
		t.Fatalf("Embed: %v", err)
	}

	if got.Model != DefaultModel {
		t.Errorf("model = %q, want %q", got.Model, DefaultModel)
	}
	if got.EncodingFormat != "float" {
		t.Errorf("encoding_format = %q, want float", got.EncodingFormat)
	}
	if len(got.Input) != 1 || got.Input[0] != "hello" {
		t.Errorf("input = %v", got.Input)
	}
	if got.User != "u-1" {
		t.Errorf("user = %q", got.User)
	}

	if len(res) != 1 || res[0].Index != 0 || len(res[0].Embedding) != 2 {
		t.Fatalf("results = %+v", res)
	}
	if usage.PromptTokens != 3 || usage.TotalTokens != 3 {
		t.Fatalf("usage = %+v", usage)
	}
}

func TestEmbedForwardsTruncate(t *testing.T) {
	var got apiEmbeddingRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		writeJSON(w, apiEmbeddingResponse{Data: []apiEmbedding{{Index: 0, Embedding: []float32{1}}}})
	}))
	defer srv.Close()

	p := newTestProvider(t, srv.URL)
	if _, _, err := p.Embed(context.Background(), provider.EmbeddingRequest{
		Input:    []string{"x"},
		Truncate: "right",
	}); err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if got.Truncate != "right" {
		t.Fatalf("truncate = %q, want right", got.Truncate)
	}
}

func TestEmbedRetriesNextKeyOnUnauthorized(t *testing.T) {
	var keys []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		keys = append(keys, key)
		if key == "bad" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`"Invalid token"`))
			return
		}
		writeJSON(w, apiEmbeddingResponse{Data: []apiEmbedding{{Index: 0, Embedding: []float32{1}}}})
	}))
	defer srv.Close()

	p := newTestProvider(t, srv.URL, "bad", "good")
	if _, _, err := p.Embed(context.Background(), provider.EmbeddingRequest{Input: []string{"x"}}); err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if len(keys) != 2 || keys[0] != "bad" || keys[1] != "good" {
		t.Fatalf("keys tried = %v, want [bad good]", keys)
	}
}

func TestEmbedReturnsRateLimitToCaller(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"message":"TPM limit reached"}`))
	}))
	defer srv.Close()

	p := newTestProvider(t, srv.URL, "k1", "k2")
	_, _, err := p.Embed(context.Background(), provider.EmbeddingRequest{Input: []string{"x"}})
	if err == nil {
		t.Fatal("Embed succeeded, want a rate limit error")
	}

	// A 429 is account-wide, so the key pool must not be walked.
	if calls != 1 {
		t.Fatalf("calls = %d, want 1", calls)
	}

	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("err = %v, want HTTPError", err)
	}
	if httpErr.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", httpErr.StatusCode)
	}
	if !strings.Contains(httpErr.Body, "TPM limit reached") {
		t.Fatalf("body = %q", httpErr.Body)
	}
}

func TestEmbedParsesRetryAfter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"message":"RPM limit reached"}`))
	}))
	defer srv.Close()

	p := newTestProvider(t, srv.URL)
	_, _, err := p.Embed(context.Background(), provider.EmbeddingRequest{Input: []string{"x"}})

	var hinted interface{ RetryAfter() (time.Duration, bool) }
	if !errors.As(err, &hinted) {
		t.Fatalf("err = %v, want a retry-after carrier", err)
	}
	got, ok := hinted.RetryAfter()
	if !ok || got != 7*time.Second {
		t.Fatalf("RetryAfter = %v, %v, want 7s, true", got, ok)
	}
}

func TestEmbedRejectsEmptyInput(t *testing.T) {
	p := newTestProvider(t, "http://127.0.0.1:1")
	if _, _, err := p.Embed(context.Background(), provider.EmbeddingRequest{}); err == nil {
		t.Fatal("Embed succeeded, want an error")
	}
}

func TestParseRetryAfterForms(t *testing.T) {
	if d, ok := parseRetryAfter("12"); !ok || d != 12*time.Second {
		t.Fatalf("seconds form = %v, %v", d, ok)
	}
	if _, ok := parseRetryAfter(""); ok {
		t.Fatal("empty header parsed as a hint")
	}
	if _, ok := parseRetryAfter("not-a-number"); ok {
		t.Fatal("garbage header parsed as a hint")
	}
	when := time.Now().Add(30 * time.Second).UTC().Format(http.TimeFormat)
	d, ok := parseRetryAfter(when)
	if !ok || d <= 0 || d > 31*time.Second {
		t.Fatalf("date form = %v, %v", d, ok)
	}
}

func TestErrorMessages(t *testing.T) {
	cases := map[string]string{
		`{"code":20015,"message":"The parameter is invalid. Please check again.","data":null}`: "The parameter is invalid. Please check again.",
		`{"message":"TPM limit reached","data":"extra"}`:                                       "TPM limit reached: extra",
		`"Invalid token"`:  "Invalid token",
		`plain text error`: "plain text error",
		``:                 "",
	}
	for raw, want := range cases {
		if got := errorMessage(raw); got != want {
			t.Errorf("errorMessage(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestKeyRejectedClassification(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusForbidden} {
		if !keyRejected(&provider.HTTPError{StatusCode: status}) {
			t.Errorf("status %d should reject the key", status)
		}
	}
	for _, status := range []int{http.StatusBadRequest, http.StatusTooManyRequests, http.StatusInternalServerError} {
		if keyRejected(&provider.HTTPError{StatusCode: status}) {
			t.Errorf("status %d should not reject the key", status)
		}
	}
}

func TestNewReadsConfiguration(t *testing.T) {
	env := &fakeEnv{values: map[string]string{
		"API_KEY":            "a,b",
		"EMBEDDING_MODEL":    "BAAI/bge-m3",
		"EMBEDDING_TRUNCATE": "left",
	}}
	built, err := New(env)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	p := built.(*Provider)
	if p.opts.Model != "BAAI/bge-m3" || p.opts.Truncate != "left" {
		t.Fatalf("opts = %+v", p.opts)
	}
	if len(p.opts.APIKeys) != 2 {
		t.Fatalf("keys = %v", p.opts.APIKeys)
	}
}

func TestNewRequiresAPIKey(t *testing.T) {
	env := &fakeEnv{values: map[string]string{}}
	if _, err := New(env); err == nil {
		t.Fatal("New succeeded, want an error")
	}
}

func TestNewRejectsBadTruncate(t *testing.T) {
	env := &fakeEnv{values: map[string]string{
		"API_KEY":            "a",
		"EMBEDDING_TRUNCATE": "middle",
	}}
	if _, err := New(env); err == nil {
		t.Fatal("New succeeded, want an error")
	}
}

// fakeEnv is a minimal provider.Env for constructor tests.
type fakeEnv struct {
	values map[string]string
	errs   []error
}

func (f *fakeEnv) Key(key string) string { return "SILICONFLOW_" + key }

func (f *fakeEnv) Optional(key string) (string, bool) {
	v, ok := f.values[key]
	return v, ok && v != ""
}

func (f *fakeEnv) String(key, def string) string {
	if v, ok := f.Optional(key); ok {
		return v
	}
	return def
}

func (f *fakeEnv) Required(key string) string { return f.String(key, "") }

func (f *fakeEnv) Int(key string, def int) int { return def }

func (f *fakeEnv) IntPtr(key string) *int { return nil }

func (f *fakeEnv) Bool(key string, def bool) bool { return def }

func (f *fakeEnv) Duration(key string, def time.Duration) time.Duration { return def }

func (f *fakeEnv) List(key string, def []string, sep string) []string {
	if v, ok := f.Optional(key); ok {
		return strings.Split(v, sep)
	}
	return def
}

func (f *fakeEnv) JSONList(key string, def []string, sep string) []string {
	return f.List(key, def, sep)
}

func (f *fakeEnv) OneOf(key, def string, allowed ...string) string {
	v, ok := f.Optional(key)
	if !ok {
		return def
	}
	for _, a := range allowed {
		if strings.EqualFold(v, a) {
			return a
		}
	}
	f.errs = append(f.errs, errors.New("bad value for "+key))
	return def
}

func (f *fakeEnv) Addf(format string, args ...any) {
	f.errs = append(f.errs, errors.New(format))
}

func (f *fakeEnv) Err() error {
	if len(f.errs) == 0 {
		return nil
	}
	return errors.Join(f.errs...)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
