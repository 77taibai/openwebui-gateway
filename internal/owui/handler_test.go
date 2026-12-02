package owui

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/77taibai/openwebui-gateway/internal/provider"
)

type fakeSearcher struct {
	results []SearchResult
	err     error
	got     SearchRequest
}

func (f *fakeSearcher) Search(_ *http.Request, req SearchRequest) ([]SearchResult, error) {
	f.got = req
	return f.results, f.err
}

type fakeFetcher struct {
	results []FetchResult
	err     error
	got     FetchRequest
}

func (f *fakeFetcher) Fetch(_ *http.Request, req FetchRequest) ([]FetchResult, error) {
	f.got = req
	return f.results, f.err
}

func newTestHandler(s Searcher, f Fetcher, opts Options) *Handler {
	return NewHandler(s, f, opts)
}

func post(t *testing.T, h http.Handler, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestSearchReturnsTopLevelArray(t *testing.T) {
	title := "Example"
	snippet := "snippet"
	s := &fakeSearcher{results: []SearchResult{{Link: "https://example.com", Title: &title, Snippet: &snippet}}}
	h := newTestHandler(s, nil, Options{MaxSearchCount: 10})

	rec := post(t, h.Routes("/search", "/fetch", "/healthz"), "/search", `{"query":"go","count":5}`)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var got []SearchResult
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("response is not a JSON array: %v (body %q)", err, rec.Body.String())
	}
	if len(got) != 1 || got[0].Link != "https://example.com" {
		t.Fatalf("unexpected results: %+v", got)
	}
	if s.got.Count != 5 {
		t.Fatalf("count forwarded = %d, want 5", s.got.Count)
	}
}

// A failing source must not produce an error status: Open WebUI drops the whole
// search on a non-2xx response.
func TestSearchFailureIsEmptyArray(t *testing.T) {
	s := &fakeSearcher{err: errors.New("upstream exploded")}
	h := newTestHandler(s, nil, Options{MaxSearchCount: 10})

	rec := post(t, h.Routes("/search", "/fetch", "/healthz"), "/search", `{"query":"go","count":5}`)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if body := strings.TrimSpace(rec.Body.String()); body != "[]" {
		t.Fatalf("body = %q, want []", body)
	}
}

// Missing links make Open WebUI fail the entire response, so they are dropped.
func TestSearchDropsEmptyLinksAndDuplicates(t *testing.T) {
	s := &fakeSearcher{results: []SearchResult{
		{Link: "https://a.example"},
		{Link: "  "},
		{Link: "https://a.example"},
		{Link: "https://b.example"},
	}}
	h := newTestHandler(s, nil, Options{MaxSearchCount: 10})

	rec := post(t, h.Routes("/search", "/fetch", "/healthz"), "/search", `{"query":"go","count":5}`)

	var got []SearchResult
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got) != 2 || got[0].Link != "https://a.example" || got[1].Link != "https://b.example" {
		t.Fatalf("unexpected results: %+v", got)
	}
}

func TestSearchClampsCount(t *testing.T) {
	s := &fakeSearcher{}
	h := newTestHandler(s, nil, Options{MaxSearchCount: 7})

	post(t, h.Routes("/search", "/fetch", "/healthz"), "/search", `{"query":"go","count":500}`)

	if s.got.Count != 7 {
		t.Fatalf("count = %d, want 7", s.got.Count)
	}
}

func TestSearchRejectsEmptyQuery(t *testing.T) {
	s := &fakeSearcher{}
	h := newTestHandler(s, nil, Options{MaxSearchCount: 10})

	rec := post(t, h.Routes("/search", "/fetch", "/healthz"), "/search", `{"query":"   ","count":5}`)

	if body := strings.TrimSpace(rec.Body.String()); body != "[]" {
		t.Fatalf("body = %q, want []", body)
	}
	if s.got.Query != "" && s.got.Query == "   " {
		t.Fatal("searcher should not be called for a blank query")
	}
}

// metadata.source has to be byte-identical to the requested URL or Open WebUI
// silently discards the page.
func TestFetchEchoesRequestedURLVerbatim(t *testing.T) {
	requested := "https://example.com/Path/?b=2&a=1"
	f := &fakeFetcher{results: []FetchResult{{
		PageContent: "text",
		Metadata:    FetchMetadata{Source: requested},
	}}}
	h := newTestHandler(nil, f, Options{})

	body, _ := json.Marshal(FetchRequest{URLs: []string{requested}})
	rec := post(t, h.Routes("/search", "/fetch", "/healthz"), "/fetch", string(body))

	var got []FetchResult
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d documents, want 1", len(got))
	}
	if got[0].Metadata.Source != requested {
		t.Fatalf("source = %q, want %q", got[0].Metadata.Source, requested)
	}
	if f.got.URLs[0] != requested {
		t.Fatalf("forwarded url = %q, want %q", f.got.URLs[0], requested)
	}
}

func TestFetchDropsSourcesThatWereNotRequested(t *testing.T) {
	f := &fakeFetcher{results: []FetchResult{
		{PageContent: "ok", Metadata: FetchMetadata{Source: "https://a.example"}},
		{PageContent: "stray", Metadata: FetchMetadata{Source: "https://other.example"}},
	}}
	h := newTestHandler(nil, f, Options{})

	rec := post(t, h.Routes("/search", "/fetch", "/healthz"), "/fetch", `{"urls":["https://a.example"]}`)

	var got []FetchResult
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got) != 1 || got[0].Metadata.Source != "https://a.example" {
		t.Fatalf("unexpected documents: %+v", got)
	}
}

func TestFetchCapsURLBatch(t *testing.T) {
	f := &fakeFetcher{}
	h := newTestHandler(nil, f, Options{MaxFetchURLs: 2})

	post(t, h.Routes("/search", "/fetch", "/healthz"), "/fetch",
		`{"urls":["https://a.example","https://b.example","https://c.example"]}`)

	if len(f.got.URLs) != 2 {
		t.Fatalf("forwarded %d urls, want 2", len(f.got.URLs))
	}
}

func TestFetchSkipsNonHTTPURLs(t *testing.T) {
	f := &fakeFetcher{}
	h := newTestHandler(nil, f, Options{MaxFetchURLs: 10})

	post(t, h.Routes("/search", "/fetch", "/healthz"), "/fetch",
		`{"urls":["file:///etc/passwd","ftp://x/y","https://ok.example"]}`)

	if len(f.got.URLs) != 1 || f.got.URLs[0] != "https://ok.example" {
		t.Fatalf("forwarded urls = %v", f.got.URLs)
	}
}

func TestAuthDisabledWhenNoKeyConfigured(t *testing.T) {
	// Open WebUI always sends the header, using "Bearer " when no key is set.
	s := &fakeSearcher{}
	h := newTestHandler(s, nil, Options{MaxSearchCount: 10})
	mux := h.Routes("/search", "/fetch", "/healthz")

	req := httptest.NewRequest(http.MethodPost, "/search", strings.NewReader(`{"query":"go","count":1}`))
	req.Header.Set("Authorization", "Bearer ")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
}

func TestAuthRequiresConfiguredKey(t *testing.T) {
	s := &fakeSearcher{}
	h := newTestHandler(s, nil, Options{APIKeys: []string{"secret"}, MaxSearchCount: 10})
	mux := h.Routes("/search", "/fetch", "/healthz")

	cases := map[string]int{
		"Bearer secret": http.StatusOK,
		"Bearer ":       http.StatusUnauthorized,
		"":              http.StatusUnauthorized,
		"Bearer wrong":  http.StatusUnauthorized,
		"Basic  secret": http.StatusUnauthorized,
	}
	for header, want := range cases {
		req := httptest.NewRequest(http.MethodPost, "/search", strings.NewReader(`{"query":"go","count":1}`))
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("Authorization %q: status = %d, want %d", header, rec.Code, want)
		}
	}
}

// Any configured key is accepted, so a key can be rolled over without
// reconfiguring Open WebUI first.
func TestAuthAcceptsAnyConfiguredKey(t *testing.T) {
	s := &fakeSearcher{}
	h := newTestHandler(s, nil, Options{APIKeys: []string{"old", "new"}, MaxSearchCount: 10})
	mux := h.Routes("/search", "/fetch", "/healthz")

	for _, key := range []string{"old", "new"} {
		req := httptest.NewRequest(http.MethodPost, "/search", strings.NewReader(`{"query":"go","count":1}`))
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("key %q: status = %d, want 200", key, rec.Code)
		}
	}

	req := httptest.NewRequest(http.MethodPost, "/search", strings.NewReader(`{"query":"go","count":1}`))
	req.Header.Set("Authorization", "Bearer removed")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("revoked key: status = %d, want 401", rec.Code)
	}
}

// Stray commas must not create an accepted empty key.
func TestAuthIgnoresEmptyKeyEntries(t *testing.T) {
	s := &fakeSearcher{}
	h := newTestHandler(s, nil, Options{APIKeys: []string{"", " ", "real"}, MaxSearchCount: 10})
	mux := h.Routes("/search", "/fetch", "/healthz")

	req := httptest.NewRequest(http.MethodPost, "/search", strings.NewReader(`{"query":"go","count":1}`))
	req.Header.Set("Authorization", "Bearer ")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("empty token: status = %d, want 401", rec.Code)
	}
}

func TestHealth(t *testing.T) {
	h := newTestHandler(nil, nil, Options{})
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	h.Routes("/search", "/fetch", "/healthz").ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
}

func TestMethodNotAllowed(t *testing.T) {
	h := newTestHandler(nil, nil, Options{})
	req := httptest.NewRequest(http.MethodGet, "/search", nil)
	rec := httptest.NewRecorder()
	h.Routes("/search", "/fetch", "/healthz").ServeHTTP(rec, req)

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", rec.Code)
	}
}

func TestCallerHeadersAreForwarded(t *testing.T) {
	var got provider.Caller
	svc := NewService(
		func(_ context.Context, req provider.SearchRequest) ([]provider.Result, error) {
			got = req.Caller
			return nil, nil
		},
		nil,
	)
	h := newTestHandler(svc, nil, Options{MaxSearchCount: 10})

	req := httptest.NewRequest(http.MethodPost, "/search", strings.NewReader(`{"query":"go","count":1}`))
	req.Header.Set(HeaderUserName, "alice")
	req.Header.Set(HeaderUserEmail, "alice@example.com")
	req.Header.Set(HeaderChatID, "chat-1")
	rec := httptest.NewRecorder()
	h.Routes("/search", "/fetch", "/healthz").ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got.Name != "alice" || got.Email != "alice@example.com" || got.ChatID != "chat-1" {
		t.Fatalf("caller = %+v", got)
	}
}
