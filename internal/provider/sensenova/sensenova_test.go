package sensenova

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/77taibai/openwebui-gateway/internal/provider"
)

// testEnv is a provider.Env backed by a map.
type testEnv struct {
	values map[string]string
	errs   []error
}

func (e *testEnv) Optional(key string) (string, bool) {
	v, ok := e.values[key]
	return v, ok && v != ""
}
func (e *testEnv) Key(key string) string { return "SENSENOVA_" + key }
func (e *testEnv) String(key, def string) string {
	if v, ok := e.Optional(key); ok {
		return v
	}
	return def
}
func (e *testEnv) Required(key string) string {
	if v, ok := e.Optional(key); ok {
		return v
	}
	e.Addf("%s is required", key)
	return ""
}
func (e *testEnv) Int(key string, def int) int {
	if v, ok := e.Optional(key); ok {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}
func (e *testEnv) IntPtr(key string) *int {
	if _, ok := e.Optional(key); !ok {
		return nil
	}
	n := e.Int(key, 0)
	return &n
}
func (e *testEnv) Bool(key string, def bool) bool {
	v, ok := e.Optional(key)
	if !ok {
		return def
	}
	switch strings.ToLower(v) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}
	return def
}
func (e *testEnv) Duration(key string, def time.Duration) time.Duration {
	if v, ok := e.Optional(key); ok {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}
func (e *testEnv) List(key string, def []string, sep string) []string { return def }
func (e *testEnv) JSONList(key string, def []string, sep string) []string {
	v, ok := e.Optional(key)
	if !ok {
		return def
	}
	var out []string
	if err := json.Unmarshal([]byte(v), &out); err == nil {
		return out
	}
	for _, p := range strings.Split(v, sep) {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
func (e *testEnv) OneOf(key, def string, allowed ...string) string {
	if v, ok := e.Optional(key); ok {
		for _, a := range allowed {
			if v == a {
				return v
			}
		}
	}
	return def
}
func (e *testEnv) Addf(format string, args ...any) {
	e.errs = append(e.errs, fmt.Errorf(format, args...))
}
func (e *testEnv) Err() error { return errors.Join(e.errs...) }

func newProvider(t *testing.T, baseURL string, extra map[string]string) *Provider {
	t.Helper()
	values := map[string]string{"API_KEY": "test-key"}
	for k, v := range extra {
		values[k] = v
	}
	built, err := New(&testEnv{values: values})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	p := built.(*Provider)
	p.baseURL = baseURL
	return p
}

func writeJSON(t *testing.T, w http.ResponseWriter, v any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		t.Fatalf("encode: %v", err)
	}
}

func TestGenerateSendsDocumentedRequest(t *testing.T) {
	var got apiImageRequest
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
			t.Errorf("Authorization = %q", got)
		}
		if ct := r.Header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("Content-Type = %q", ct)
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("decode: %v", err)
		}
		writeJSON(t, w, map[string]any{
			"created":       1,
			"output_format": "png",
			"size":          "2048x2048",
			"data":          []map[string]any{{"url": "https://cdn.example/1.png"}},
		})
	}))
	defer srv.Close()

	p := newProvider(t, srv.URL, nil)
	results, err := p.Generate(context.Background(), provider.ImageRequest{
		Prompt: "a seal",
		Size:   "2048x2048",
		N:      1,
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	if path != "/v1/images/generations" {
		t.Fatalf("path = %q", path)
	}
	if got.Model != "sensenova-u1.6-lite" {
		t.Fatalf("model = %q", got.Model)
	}
	if got.Prompt != "a seal" || got.Size != "2048x2048" || got.N != 1 {
		t.Fatalf("unexpected request: %+v", got)
	}
	if got.ResponseFormat != "b64_json" {
		t.Fatalf("response_format = %q, want b64_json", got.ResponseFormat)
	}
	if got.OutputFormat != "png" {
		t.Fatalf("output_format = %q", got.OutputFormat)
	}
	// Generation must not send an images array; the edits endpoint requires one.
	if got.Images != nil {
		t.Fatalf("generation sent images: %+v", got.Images)
	}
	if got.SelfCorrection == nil || !*got.SelfCorrection {
		t.Fatal("generation should enable self_correction by default")
	}
	if len(results) != 1 || results[0].URL != "https://cdn.example/1.png" {
		t.Fatalf("unexpected results: %+v", results)
	}
}

// The edits endpoint takes JSON with an images array, not the multipart body
// the OpenAI API uses.
func TestEditSendsImagesAsJSONArray(t *testing.T) {
	var got apiImageRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/images/edits" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("decode: %v", err)
		}
		writeJSON(t, w, map[string]any{
			"created": 1,
			"data":    []map[string]any{{"b64_json": "aGk="}},
		})
	}))
	defer srv.Close()

	p := newProvider(t, srv.URL, nil)
	results, err := p.Edit(context.Background(), provider.ImageRequest{
		Prompt: "make it snowy",
		Images: []string{"data:image/png;base64,AAAA"},
	})
	if err != nil {
		t.Fatalf("Edit: %v", err)
	}

	if len(got.Images) != 1 || got.Images[0].ImageURL != "data:image/png;base64,AAAA" {
		t.Fatalf("images = %+v", got.Images)
	}
	if got.Prompt != "make it snowy" {
		t.Fatalf("prompt = %q", got.Prompt)
	}
	// self_correction is documented for generation only.
	if got.SelfCorrection != nil {
		t.Fatalf("edit sent self_correction: %v", *got.SelfCorrection)
	}
	if len(results) != 1 || results[0].B64JSON != "aGk=" {
		t.Fatalf("unexpected results: %+v", results)
	}
}

func TestEditCapsReferenceImages(t *testing.T) {
	var got apiImageRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		writeJSON(t, w, map[string]any{"data": []map[string]any{{"url": "u"}}})
	}))
	defer srv.Close()

	p := newProvider(t, srv.URL, nil)
	images := make([]string, 0, 8)
	for i := range 8 {
		images = append(images, fmt.Sprintf("https://example.com/%d.png", i))
	}
	if _, err := p.Edit(context.Background(), provider.ImageRequest{Prompt: "x", Images: images}); err != nil {
		t.Fatalf("Edit: %v", err)
	}
	if len(got.Images) != MaxEditImages {
		t.Fatalf("sent %d images, want %d", len(got.Images), MaxEditImages)
	}
}

// Configuration fills the fields Open WebUI has no UI for.
func TestOptionsAreForwarded(t *testing.T) {
	var got apiImageRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		writeJSON(t, w, map[string]any{"data": []map[string]any{{"url": "u"}}})
	}))
	defer srv.Close()

	p := newProvider(t, srv.URL, map[string]string{
		"IMAGE_MODEL":           "sensenova-u1.6-lite",
		"IMAGE_SIZE":            "2720x1536",
		"IMAGE_OUTPUT_FORMAT":   "webp",
		"IMAGE_RESPONSE_FORMAT": "url",
		"IMAGE_WATERMARK":       "false",
		"IMAGE_PROMPT_EXTEND":   "false",
		"IMAGE_SELF_CORRECTION": "false",
	})
	if _, err := p.Generate(context.Background(), provider.ImageRequest{Prompt: "x"}); err != nil {
		t.Fatalf("Generate: %v", err)
	}

	if got.Size != "2720x1536" || got.OutputFormat != "webp" || got.ResponseFormat != "url" {
		t.Fatalf("unexpected request: %+v", got)
	}
	if got.Watermark == nil || *got.Watermark {
		t.Fatal("watermark should be disabled")
	}
	if got.PromptExtend == nil || *got.PromptExtend {
		t.Fatal("prompt_extend should be disabled")
	}
	if got.SelfCorrection == nil || *got.SelfCorrection {
		t.Fatal("self_correction should be disabled")
	}
}

// A caller-supplied model wins over the configured default.
func TestRequestModelOverridesDefault(t *testing.T) {
	var got apiImageRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		writeJSON(t, w, map[string]any{"data": []map[string]any{{"url": "u"}}})
	}))
	defer srv.Close()

	p := newProvider(t, srv.URL, nil)
	if _, err := p.Generate(context.Background(), provider.ImageRequest{Prompt: "x", Model: "custom-model"}); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if got.Model != "custom-model" {
		t.Fatalf("model = %q", got.Model)
	}
}

func TestUpstreamErrorIsReported(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":{"message":"Invalid size"}}`, http.StatusBadRequest)
	}))
	defer srv.Close()

	p := newProvider(t, srv.URL, nil)
	_, err := p.Generate(context.Background(), provider.ImageRequest{Prompt: "x"})
	if err == nil {
		t.Fatal("expected an error")
	}
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusBadRequest {
		t.Fatalf("error = %v, want a 400 HTTPError", err)
	}
	if !strings.Contains(err.Error(), "Invalid size") {
		t.Fatalf("error = %v, want the upstream message", err)
	}
}

func TestRotatesToNextKeyOnUnauthorized(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer good" {
			http.Error(w, "nope", http.StatusUnauthorized)
			return
		}
		writeJSON(t, w, map[string]any{"data": []map[string]any{{"url": "u"}}})
	}))
	defer srv.Close()

	p := newProvider(t, srv.URL, map[string]string{"API_KEY": "bad,good"})
	results, err := p.Generate(context.Background(), provider.ImageRequest{Prompt: "x"})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("unexpected results: %+v", results)
	}
}

func TestNewRequiresAPIKey(t *testing.T) {
	_, err := New(&testEnv{values: map[string]string{}})
	if err == nil {
		t.Fatal("expected an error when API_KEY is missing")
	}
}

func TestEndpointsAreNotConfigurable(t *testing.T) {
	if BaseURL != "https://token.sensenova.cn" {
		t.Fatalf("BaseURL = %q", BaseURL)
	}
}

func TestValidateSize(t *testing.T) {
	cases := map[string]bool{
		"2048x2048": true,
		"2720x1536": true,
		"4096x4096": true,
		"512x512":   true,
		"512x1536":  true, // exactly 3:1
		"1536x512":  true,
		"100x100":   false, // below minimum
		"5000x5000": false, // above maximum
		"2049x2048": false, // not a multiple of 32
		"4096x512":  false, // wider than 3:1
		"2048":      false, // not WIDTHxHEIGHT
	}
	for size, ok := range cases {
		err := ValidateSize(size)
		if ok && err != nil {
			t.Errorf("ValidateSize(%q) = %v, want nil", size, err)
		}
		if !ok && err == nil {
			t.Errorf("ValidateSize(%q) = nil, want an error", size)
		}
	}
}

func TestNewRejectsInvalidConfiguredSize(t *testing.T) {
	_, err := New(&testEnv{values: map[string]string{
		"API_KEY":    "k",
		"IMAGE_SIZE": "100x100",
	}})
	if err == nil {
		t.Fatal("expected an error for an out-of-range size")
	}
}
