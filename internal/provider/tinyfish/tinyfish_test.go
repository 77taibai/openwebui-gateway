package tinyfish

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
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
func (e *testEnv) Key(key string) string { return "TINYFISH_" + key }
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
		n, err := strconv.Atoi(v)
		if err == nil {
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
func (e *testEnv) Bool(key string, def bool) bool { return def }
func (e *testEnv) Duration(key string, def time.Duration) time.Duration {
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
	parts := strings.Split(v, sep)
	for _, p := range parts {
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

// newProvider builds a provider pointed at a local test server. The endpoints
// are fixed constants in production, so the test overrides the unexported
// fields rather than inventing configuration that does not exist.
func newProvider(t *testing.T, searchURL, fetchURL string, extra map[string]string) *Provider {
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
	p.searchURL = searchURL
	p.fetchURL = fetchURL
	return p
}

func TestSearchMapsResultsAndSendsAPIKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("X-API-Key"); got != "test-key" {
			t.Errorf("X-API-Key = %q", got)
		}
		if got := r.URL.Query().Get("query"); got != "web automation" {
			t.Errorf("query = %q", got)
		}
		writeJSON(t, w, map[string]any{
			"query": "web automation",
			"results": []map[string]any{
				{"position": 1, "title": "A", "snippet": "sa", "url": "https://a.example"},
				{"position": 2, "title": "B", "snippet": "sb", "url": "https://b.example"},
				{"position": 3, "title": "no url", "snippet": "sc"},
			},
			"total_results": 3,
			"page":          0,
		})
	}))
	defer srv.Close()

	p := newProvider(t, srv.URL, srv.URL, nil)
	got, err := p.Search(context.Background(), provider.SearchRequest{Query: "web automation", Count: 5})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d results, want 2: %+v", len(got), got)
	}
	if got[0].URL != "https://a.example" || got[0].Title != "A" || got[0].Snippet != "sa" {
		t.Fatalf("unexpected first result: %+v", got[0])
	}
}

// TinySearch has no count parameter, so a larger request walks pages.
func TestSearchWalksPagesUntilCountIsMet(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		page := r.URL.Query().Get("page")
		if page == "" {
			page = "0"
		}
		n, _ := strconv.Atoi(page)
		results := make([]map[string]any, 0, pageSize)
		for i := range pageSize {
			results = append(results, map[string]any{
				"position": i + 1,
				"title":    "t",
				"url":      "https://p" + page + "-" + strconv.Itoa(i) + ".example",
			})
		}
		writeJSON(t, w, map[string]any{"results": results, "page": n})
	}))
	defer srv.Close()

	p := newProvider(t, srv.URL, srv.URL, nil)
	got, err := p.Search(context.Background(), provider.SearchRequest{Query: "q", Count: 15})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(got) != 15 {
		t.Fatalf("got %d results, want 15", len(got))
	}
	if calls.Load() != 2 {
		t.Fatalf("made %d upstream calls, want 2", calls.Load())
	}
}

func TestSearchStopsWhenPageIsShort(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		writeJSON(t, w, map[string]any{
			"results": []map[string]any{{"title": "a", "url": "https://a.example"}},
		})
	}))
	defer srv.Close()

	p := newProvider(t, srv.URL, srv.URL, nil)
	got, err := p.Search(context.Background(), provider.SearchRequest{Query: "q", Count: 10})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(got) != 1 || calls.Load() != 1 {
		t.Fatalf("results=%d calls=%d", len(got), calls.Load())
	}
}

func TestSearchForwardsOptionalTinyFishParameters(t *testing.T) {
	var query url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.Query()
		writeJSON(t, w, map[string]any{"results": []map[string]any{}})
	}))
	defer srv.Close()

	p := newProvider(t, srv.URL, srv.URL, map[string]string{
		"LOCATION":        "JP",
		"LANGUAGE":        "ja",
		"PURPOSE":         "find docs",
		"INCLUDE_DOMAINS": `["docs.example","go.dev"]`,
		"EXCLUDE_DOMAINS": "pinterest.com,quora.com",
		"AFTER_DATE":      "2026-01-01",
		"BEFORE_DATE":     "2026-02-01",
		"DOMAIN_TYPE":     "news",
	})
	if _, err := p.Search(context.Background(), provider.SearchRequest{Query: "q", Count: 1}); err != nil {
		t.Fatalf("Search: %v", err)
	}

	want := map[string]string{
		"location":        "JP",
		"language":        "ja",
		"purpose":         "find docs",
		"include_domains": "docs.example,go.dev",
		"exclude_domains": "pinterest.com,quora.com",
		"after_date":      "2026-01-01",
		"before_date":     "2026-02-01",
		"domain_type":     "news",
	}
	for k, v := range want {
		if got := query.Get(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
}

func TestSearchErrorIsReported(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"nope"}`, http.StatusUnauthorized)
	}))
	defer srv.Close()

	p := newProvider(t, srv.URL, srv.URL, nil)
	if _, err := p.Search(context.Background(), provider.SearchRequest{Query: "q", Count: 1}); err == nil {
		t.Fatal("expected an error")
	}
}

func TestFetchSplitsBatchesOfTen(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var body struct {
			URLs   []string `json:"urls"`
			Format string   `json:"format"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		if len(body.URLs) > maxFetchURLsPerCall {
			t.Errorf("batch of %d urls exceeds upstream limit", len(body.URLs))
		}
		results := make([]map[string]any, 0, len(body.URLs))
		for _, u := range body.URLs {
			results = append(results, map[string]any{"url": u, "title": "t", "text": "body of " + u})
		}
		writeJSON(t, w, map[string]any{"results": results, "errors": []any{}})
	}))
	defer srv.Close()

	urls := make([]string, 0, 23)
	for i := range 23 {
		urls = append(urls, "https://e"+strconv.Itoa(i)+".example")
	}

	p := newProvider(t, srv.URL, srv.URL, nil)
	docs, err := p.Fetch(context.Background(), provider.FetchRequest{URLs: urls})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(docs) != 23 {
		t.Fatalf("got %d documents, want 23", len(docs))
	}
	if calls.Load() != 3 {
		t.Fatalf("made %d upstream calls, want 3", calls.Load())
	}
}

func TestFetchKeepsPartialResultsAndSkipsFailures(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, map[string]any{
			"results": []map[string]any{
				{"url": "https://ok.example", "text": "# hi"},
				{"url": "https://empty.example", "text": "   "},
			},
			"errors": []map[string]any{
				{"url": "https://blocked.example", "error": "bot_blocked"},
			},
		})
	}))
	defer srv.Close()

	p := newProvider(t, srv.URL, srv.URL, nil)
	docs, err := p.Fetch(context.Background(), provider.FetchRequest{URLs: []string{
		"https://ok.example",
		"https://empty.example",
		"https://blocked.example",
	}})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(docs) != 1 || docs[0].URL != "https://ok.example" || docs[0].Content != "# hi" {
		t.Fatalf("unexpected documents: %+v", docs)
	}
}

// The json output format returns a document tree instead of a string.
func TestFetchAcceptsObjectText(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, map[string]any{
			"results": []map[string]any{{
				"url":  "https://a.example",
				"text": map[string]any{"type": "document"},
			}},
		})
	}))
	defer srv.Close()

	p := newProvider(t, srv.URL, srv.URL, map[string]string{"FETCH_FORMAT": "json"})
	docs, err := p.Fetch(context.Background(), provider.FetchRequest{URLs: []string{"https://a.example"}})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(docs) != 1 || docs[0].Content != `{"type":"document"}` {
		t.Fatalf("unexpected documents: %+v", docs)
	}
}

func TestNewRejectsConflictingDateFilters(t *testing.T) {
	_, err := New(&testEnv{values: map[string]string{
		"API_KEY":         "k",
		"RECENCY_MINUTES": "60",
		"AFTER_DATE":      "2026-01-01",
	}})
	if err == nil {
		t.Fatal("expected a configuration error")
	}
}

func TestNewRequiresAPIKey(t *testing.T) {
	_, err := New(&testEnv{values: map[string]string{}})
	if err == nil {
		t.Fatal("expected a configuration error")
	}
}

// The upstream endpoints are part of the source implementation, not
// configuration: pointing them elsewhere must not be possible through the
// environment.
func TestEndpointsAreNotConfigurable(t *testing.T) {
	built, err := New(&testEnv{values: map[string]string{
		"API_KEY":    "k",
		"SEARCH_URL": "http://evil.example/search",
		"FETCH_URL":  "http://evil.example/fetch",
	}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	p := built.(*Provider)

	if p.searchURL != SearchURL {
		t.Fatalf("searchURL = %q, want %q", p.searchURL, SearchURL)
	}
	if p.fetchURL != FetchURL {
		t.Fatalf("fetchURL = %q, want %q", p.fetchURL, FetchURL)
	}
	if SearchURL != "https://api.search.tinyfish.ai" {
		t.Fatalf("SearchURL = %q, want the documented endpoint", SearchURL)
	}
	if FetchURL != "https://api.fetch.tinyfish.ai" {
		t.Fatalf("FetchURL = %q, want the documented endpoint", FetchURL)
	}
}

// A key pool may be supplied as a comma-separated list.
func TestAPIKeysAcceptCommaSeparatedList(t *testing.T) {
	env := &testEnv{values: map[string]string{"API_KEY": "k1, k2 ,k1,,"}}
	keys := apiKeys(env)
	if err := env.Err(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []string{"k1", "k2"}
	if len(keys) != len(want) {
		t.Fatalf("keys = %v, want %v", keys, want)
	}
	for i := range want {
		if keys[i] != want[i] {
			t.Fatalf("keys = %v, want %v", keys, want)
		}
	}
}

// A rejected key must hand over to the next one in the pool.
func TestSearchRotatesToNextKeyOnUnauthorized(t *testing.T) {
	good := "sk-good"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != good {
			http.Error(w, `{"error":"invalid api key"}`, http.StatusUnauthorized)
			return
		}
		writeJSON(t, w, map[string]any{
			"results": []map[string]any{{"title": "a", "url": "https://a.example"}},
		})
	}))
	defer srv.Close()

	p := newProvider(t, srv.URL, srv.URL, map[string]string{"API_KEY": "sk-expired,sk-good"})
	got, err := p.Search(context.Background(), provider.SearchRequest{Query: "q", Count: 1})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d results, want 1", len(got))
	}
}

// A malformed request is not retried against every key.
func TestSearchDoesNotRotateOnBadRequest(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, `{"error":"bad query"}`, http.StatusBadRequest)
	}))
	defer srv.Close()

	p := newProvider(t, srv.URL, srv.URL, map[string]string{"API_KEY": "k1,k2,k3"})
	if _, err := p.Search(context.Background(), provider.SearchRequest{Query: "q", Count: 1}); err == nil {
		t.Fatal("expected an error")
	}
	if calls.Load() != 1 {
		t.Fatalf("made %d calls, want 1", calls.Load())
	}
}

// Exhausting the pool surfaces the last upstream error.
func TestSearchFailsWhenAllKeysAreRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"invalid api key"}`, http.StatusUnauthorized)
	}))
	defer srv.Close()

	p := newProvider(t, srv.URL, srv.URL, map[string]string{"API_KEY": "k1,k2"})
	_, err := p.Search(context.Background(), provider.SearchRequest{Query: "q", Count: 1})
	if err == nil {
		t.Fatal("expected an error")
	}
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusUnauthorized {
		t.Fatalf("error = %v, want a 401 HTTPError", err)
	}
}

// A dropped connection is retried with the same key instead of failing the
// whole batch, which is what happens when a single reset hits a fetch.
func TestFetchRetriesTransientConnectionFailure(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			// Kill the connection without a response.
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Skip("hijacking is not supported")
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				t.Fatalf("hijack: %v", err)
			}
			conn.Close()
			return
		}
		writeJSON(t, w, map[string]any{
			"results": []map[string]any{{"url": "https://a.example", "text": "recovered"}},
		})
	}))
	defer srv.Close()

	p := newProvider(t, srv.URL, srv.URL, nil)
	docs, err := p.Fetch(context.Background(), provider.FetchRequest{URLs: []string{"https://a.example"}})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(docs) != 1 || docs[0].Content != "recovered" {
		t.Fatalf("unexpected documents: %+v", docs)
	}
	if calls.Load() != 2 {
		t.Fatalf("made %d calls, want 2", calls.Load())
	}
}

// A caller's own deadline must not be retried, or the request would outlive
// its budget.
func TestFetchRotatesToNextKeyOnRateLimit(t *testing.T) {
	good := "sk-good"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != good {
			http.Error(w, `{"error":"rate limited"}`, http.StatusTooManyRequests)
			return
		}
		writeJSON(t, w, map[string]any{
			"results": []map[string]any{{"url": "https://a.example", "text": "hi"}},
		})
	}))
	defer srv.Close()

	p := newProvider(t, srv.URL, srv.URL, map[string]string{"API_KEY": "sk-limited,sk-good"})
	docs, err := p.Fetch(context.Background(), provider.FetchRequest{URLs: []string{"https://a.example"}})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(docs) != 1 || docs[0].Content != "hi" {
		t.Fatalf("unexpected documents: %+v", docs)
	}
}

func writeJSON(t *testing.T, w http.ResponseWriter, v any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		t.Fatalf("encode: %v", err)
	}
}
