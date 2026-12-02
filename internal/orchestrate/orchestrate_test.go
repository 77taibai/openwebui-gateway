package orchestrate

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/77taibai/openwebui-gateway/internal/provider"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

type stubSearcher struct {
	name    string
	results []provider.Result
	err     error
	calls   int
}

func (s *stubSearcher) Name() string { return s.name }

func (s *stubSearcher) Search(context.Context, provider.SearchRequest) ([]provider.Result, error) {
	s.calls++
	return s.results, s.err
}

type stubFetcher struct {
	name string
	docs map[string]string
	err  error
	got  []string
}

func (s *stubFetcher) Name() string { return s.name }

func (s *stubFetcher) Fetch(_ context.Context, req provider.FetchRequest) ([]provider.Document, error) {
	s.got = append(s.got, req.URLs...)
	if s.err != nil {
		return nil, s.err
	}
	out := make([]provider.Document, 0, len(req.URLs))
	for _, u := range req.URLs {
		if body, ok := s.docs[u]; ok {
			out = append(out, provider.Document{URL: u, Content: body})
		}
	}
	return out, nil
}

func TestSearchUsesFirstSourceWithResults(t *testing.T) {
	first := &stubSearcher{name: "a"}
	second := &stubSearcher{name: "b", results: []provider.Result{{URL: "https://b.example"}}}
	third := &stubSearcher{name: "c", results: []provider.Result{{URL: "https://c.example"}}}

	o := New([]Source{
		{Name: "a", Searcher: first},
		{Name: "b", Searcher: second},
		{Name: "c", Searcher: third},
	}, Options{}, discardLogger())

	got, err := o.Search(context.Background(), provider.SearchRequest{Query: "q", Count: 5})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(got) != 1 || got[0].URL != "https://b.example" {
		t.Fatalf("unexpected results: %+v", got)
	}
	if third.calls != 0 {
		t.Fatalf("third source should not be queried, calls=%d", third.calls)
	}
}

func TestSearchFallsThroughOnError(t *testing.T) {
	failing := &stubSearcher{name: "a", err: errors.New("boom")}
	working := &stubSearcher{name: "b", results: []provider.Result{{URL: "https://b.example"}}}

	o := New([]Source{
		{Name: "a", Searcher: failing},
		{Name: "b", Searcher: working},
	}, Options{}, discardLogger())

	got, err := o.Search(context.Background(), provider.SearchRequest{Query: "q", Count: 5})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("unexpected results: %+v", got)
	}
}

func TestSearchReportsErrorWhenAllSourcesFail(t *testing.T) {
	o := New([]Source{
		{Name: "a", Searcher: &stubSearcher{name: "a", err: errors.New("boom")}},
	}, Options{}, discardLogger())

	if _, err := o.Search(context.Background(), provider.SearchRequest{Query: "q", Count: 5}); err == nil {
		t.Fatal("expected an error")
	}
}

func TestSearchTruncatesToCountAndDedupes(t *testing.T) {
	src := &stubSearcher{name: "a", results: []provider.Result{
		{URL: "https://a.example"},
		{URL: "https://a.example"},
		{URL: "https://b.example"},
		{URL: "https://c.example"},
	}}
	o := New([]Source{{Name: "a", Searcher: src}}, Options{}, discardLogger())

	got, err := o.Search(context.Background(), provider.SearchRequest{Query: "q", Count: 2})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d results, want 2", len(got))
	}
}

func TestSearchRejectsBlankQuery(t *testing.T) {
	o := New([]Source{{Name: "a", Searcher: &stubSearcher{name: "a"}}}, Options{}, discardLogger())
	if _, err := o.Search(context.Background(), provider.SearchRequest{Query: "  "}); err == nil {
		t.Fatal("expected an error")
	}
}

// Later sources are only asked for the URLs earlier ones could not deliver.
func TestFetchAsksLaterSourcesForMissingURLs(t *testing.T) {
	first := &stubFetcher{name: "a", docs: map[string]string{"https://1.example": "one"}}
	second := &stubFetcher{name: "b", docs: map[string]string{"https://2.example": "two"}}

	o := New([]Source{
		{Name: "a", Fetcher: first},
		{Name: "b", Fetcher: second},
	}, Options{}, discardLogger())

	docs, err := o.Fetch(context.Background(), provider.FetchRequest{URLs: []string{
		"https://1.example",
		"https://2.example",
	}})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(docs) != 2 {
		t.Fatalf("got %d documents, want 2: %+v", len(docs), docs)
	}
	if len(second.got) != 1 || second.got[0] != "https://2.example" {
		t.Fatalf("second source asked for %v", second.got)
	}
}

func TestFetchFallsThroughWhenSourceFails(t *testing.T) {
	failing := &stubFetcher{name: "a", err: errors.New("boom")}
	working := &stubFetcher{name: "b", docs: map[string]string{"https://1.example": "one"}}

	o := New([]Source{
		{Name: "a", Fetcher: failing},
		{Name: "b", Fetcher: working},
	}, Options{}, discardLogger())

	docs, err := o.Fetch(context.Background(), provider.FetchRequest{URLs: []string{"https://1.example"}})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(docs) != 1 || docs[0].Content != "one" {
		t.Fatalf("unexpected documents: %+v", docs)
	}
}

func TestFetchDedupesRequestedURLs(t *testing.T) {
	src := &stubFetcher{name: "a", docs: map[string]string{"https://1.example": "one"}}
	o := New([]Source{{Name: "a", Fetcher: src}}, Options{}, discardLogger())

	if _, err := o.Fetch(context.Background(), provider.FetchRequest{URLs: []string{
		"https://1.example",
		"https://1.example",
	}}); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(src.got) != 1 {
		t.Fatalf("source asked for %v", src.got)
	}
}

func TestFetchReturnsErrorWhenNothingCouldBeLoaded(t *testing.T) {
	o := New([]Source{
		{Name: "a", Fetcher: &stubFetcher{name: "a", err: errors.New("boom")}},
	}, Options{}, discardLogger())

	if _, err := o.Fetch(context.Background(), provider.FetchRequest{URLs: []string{"https://1.example"}}); err == nil {
		t.Fatal("expected an error")
	}
}

func TestErrorIsNotDoublePrefixed(t *testing.T) {
	// The source already names itself in its HTTPError, so the orchestrator must
	// not produce "tinyfish: tinyfish:".
	src := &stubSearcher{name: "tinyfish", err: &provider.HTTPError{Source: "tinyfish", StatusCode: 401}}

	o := New([]Source{{Name: "tinyfish", Searcher: src}}, Options{}, discardLogger())
	_, err := o.Search(context.Background(), provider.SearchRequest{Query: "q"})
	if err == nil {
		t.Fatal("expected an error")
	}
	if strings.Contains(err.Error(), "tinyfish: tinyfish:") {
		t.Fatalf("error = %q, want no doubled source prefix", err.Error())
	}
}

// The random strategy must still find a working source, and must not fail just
// because an earlier source errors.
func TestRandomStrategyFallsBackAndSpreads(t *testing.T) {
	failing := &stubSearcher{name: "a", err: errors.New("boom")}
	working := &stubSearcher{name: "b", results: []provider.Result{{URL: "https://b.example"}}}

	o := New([]Source{
		{Name: "a", Searcher: failing},
		{Name: "b", Searcher: working},
	}, Options{Strategy: StrategyRandom}, discardLogger())

	for range 20 {
		got, err := o.Search(context.Background(), provider.SearchRequest{Query: "q", Count: 5})
		if err != nil {
			t.Fatalf("Search: %v", err)
		}
		if len(got) != 1 || got[0].URL != "https://b.example" {
			t.Fatalf("unexpected results: %+v", got)
		}
	}
}

// The random strategy should not always start from the same source.
func TestRandomStrategyShufflesOrder(t *testing.T) {
	first := &countingSearcher{name: "a"}
	second := &countingSearcher{name: "b"}

	o := New([]Source{
		{Name: "a", Searcher: first},
		{Name: "b", Searcher: second},
	}, Options{Strategy: StrategyRandom}, discardLogger())

	for range 40 {
		if _, err := o.Search(context.Background(), provider.SearchRequest{Query: "q", Count: 1}); err != nil {
			t.Fatalf("Search: %v", err)
		}
	}

	if first.calls == 0 || second.calls == 0 {
		t.Fatalf("expected both sources to be used, got a=%d b=%d", first.calls, second.calls)
	}
}

// primary_fallback must remain strictly ordered, which is what makes it
// predictable for a priority list.
func TestPrimaryFallbackKeepsConfiguredOrder(t *testing.T) {
	first := &countingSearcher{name: "a", results: []provider.Result{{URL: "https://a.example"}}}
	second := &countingSearcher{name: "b", results: []provider.Result{{URL: "https://b.example"}}}

	o := New([]Source{
		{Name: "a", Searcher: first},
		{Name: "b", Searcher: second},
	}, Options{Strategy: StrategyPrimaryFallback}, discardLogger())

	for range 10 {
		got, err := o.Search(context.Background(), provider.SearchRequest{Query: "q", Count: 1})
		if err != nil {
			t.Fatalf("Search: %v", err)
		}
		if len(got) != 1 || got[0].URL != "https://a.example" {
			t.Fatalf("unexpected results: %+v", got)
		}
	}
	if second.calls != 0 {
		t.Fatalf("second source called %d times, want 0", second.calls)
	}
}

func TestZeroStrategyDefaultsToPrimaryFallback(t *testing.T) {
	o := New(nil, Options{}, discardLogger())
	if o.Strategy() != StrategyPrimaryFallback {
		t.Fatalf("Strategy = %q", o.Strategy())
	}
}

type countingSearcher struct {
	name    string
	results []provider.Result
	calls   int
}

func (c *countingSearcher) Name() string { return c.name }

func (c *countingSearcher) Search(context.Context, provider.SearchRequest) ([]provider.Result, error) {
	c.calls++
	return c.results, nil
}

func TestTimeoutIsApplied(t *testing.T) {
	slow := &blockingSearcher{name: "a"}
	o := New([]Source{{Name: "a", Searcher: slow}}, Options{SearchTimeout: 1}, discardLogger())

	o.opts.SearchTimeout = 1 // 1ns, so the attempt context is already expired
	if _, err := o.Search(context.Background(), provider.SearchRequest{Query: "q"}); err == nil {
		t.Fatal("expected a timeout error")
	}
}

type blockingSearcher struct{ name string }

func (b *blockingSearcher) Name() string { return b.name }

func (b *blockingSearcher) Search(ctx context.Context, _ provider.SearchRequest) ([]provider.Result, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

type stubImage struct {
	name     string
	results  []provider.ImageResult
	err      error
	genCalls int
	editCall int
	got      provider.ImageRequest
}

func (s *stubImage) Name() string { return s.name }

func (s *stubImage) Generate(_ context.Context, req provider.ImageRequest) ([]provider.ImageResult, error) {
	s.genCalls++
	s.got = req
	return s.results, s.err
}

func (s *stubImage) Edit(_ context.Context, req provider.ImageRequest) ([]provider.ImageResult, error) {
	s.editCall++
	s.got = req
	return s.results, s.err
}

func TestGenerateUsesFirstSourceWithImages(t *testing.T) {
	first := &stubImage{name: "a"}
	second := &stubImage{name: "b", results: []provider.ImageResult{{B64JSON: "x"}}}

	o := New([]Source{
		{Name: "a", ImageGenerator: first},
		{Name: "b", ImageGenerator: second},
	}, Options{}, discardLogger())

	got, err := o.Generate(context.Background(), provider.ImageRequest{Prompt: "p"})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if len(got) != 1 || got[0].B64JSON != "x" {
		t.Fatalf("unexpected results: %+v", got)
	}
	if second.genCalls != 1 {
		t.Fatalf("second source calls = %d, want 1", second.genCalls)
	}
}

func TestGenerateFallsThroughOnError(t *testing.T) {
	failing := &stubImage{name: "a", err: errors.New("boom")}
	working := &stubImage{name: "b", results: []provider.ImageResult{{URL: "u"}}}

	o := New([]Source{
		{Name: "a", ImageGenerator: failing},
		{Name: "b", ImageGenerator: working},
	}, Options{}, discardLogger())

	got, err := o.Generate(context.Background(), provider.ImageRequest{Prompt: "p"})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("unexpected results: %+v", got)
	}
}

func TestGenerateRejectsBlankPrompt(t *testing.T) {
	o := New([]Source{{Name: "a", ImageGenerator: &stubImage{name: "a"}}}, Options{}, discardLogger())
	if _, err := o.Generate(context.Background(), provider.ImageRequest{Prompt: "  "}); err == nil {
		t.Fatal("expected an error")
	}
}

// A source that only edits must be skipped by Generate rather than treated as
// a failure, and the error must say nothing could serve the operation.
func TestGenerateReportsWhenNoSourceSupportsIt(t *testing.T) {
	o := New([]Source{{Name: "a", ImageEditor: &stubImage{name: "a"}}}, Options{}, discardLogger())
	_, err := o.Generate(context.Background(), provider.ImageRequest{Prompt: "p"})
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "image generate") {
		t.Fatalf("error = %q", err)
	}
}

func TestEditUsesFirstSourceWithImages(t *testing.T) {
	src := &stubImage{name: "a", results: []provider.ImageResult{{URL: "u"}}}
	o := New([]Source{{Name: "a", ImageEditor: src}}, Options{}, discardLogger())

	got, err := o.Edit(context.Background(), provider.ImageRequest{Prompt: "p", Images: []string{"data:x"}})
	if err != nil {
		t.Fatalf("Edit: %v", err)
	}
	if len(got) != 1 || src.editCall != 1 {
		t.Fatalf("unexpected results: %+v calls=%d", got, src.editCall)
	}
	if len(src.got.Images) != 1 || src.got.Images[0] != "data:x" {
		t.Fatalf("forwarded images = %v", src.got.Images)
	}
}

func TestImageTimeoutIsApplied(t *testing.T) {
	slow := &blockingImage{name: "a"}
	o := New([]Source{{Name: "a", ImageGenerator: slow}}, Options{ImageTimeout: 1}, discardLogger())
	o.opts.ImageTimeout = 1 // 1ns, so the attempt context is already expired

	if _, err := o.Generate(context.Background(), provider.ImageRequest{Prompt: "p"}); err == nil {
		t.Fatal("expected a timeout error")
	}
}

type blockingImage struct{ name string }

func (b *blockingImage) Name() string { return b.name }

func (b *blockingImage) Generate(ctx context.Context, _ provider.ImageRequest) ([]provider.ImageResult, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}
