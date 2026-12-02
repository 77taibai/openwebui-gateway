package owui

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/77taibai/openwebui-gateway/internal/provider"
)

// Service adapts an orchestrator to the HTTP-facing interfaces.
type Service struct {
	search func(ctx context.Context, req provider.SearchRequest) ([]provider.Result, error)
	fetch  func(ctx context.Context, req provider.FetchRequest) ([]provider.Document, error)
}

// NewService wires the handler to the given routing functions.
func NewService(
	search func(ctx context.Context, req provider.SearchRequest) ([]provider.Result, error),
	fetch func(ctx context.Context, req provider.FetchRequest) ([]provider.Document, error),
) *Service {
	return &Service{search: search, fetch: fetch}
}

// Search implements Searcher.
func (s *Service) Search(r *http.Request, req SearchRequest) ([]SearchResult, error) {
	if s.search == nil {
		return nil, errors.New("search is not configured")
	}
	hits, err := s.search(RequestContext(r), provider.SearchRequest{
		Query:  req.Query,
		Count:  req.Count,
		Caller: CallerFrom(r),
	})
	if err != nil {
		return nil, err
	}
	out := make([]SearchResult, 0, len(hits))
	for _, hit := range hits {
		out = append(out, SearchResult{
			Link:    hit.URL,
			Title:   optional(hit.Title),
			Snippet: optional(hit.Snippet),
		})
	}
	return out, nil
}

// Fetch implements Fetcher.
func (s *Service) Fetch(r *http.Request, req FetchRequest) ([]FetchResult, error) {
	if s.fetch == nil {
		return nil, errors.New("fetch is not configured")
	}
	docs, err := s.fetch(RequestContext(r), provider.FetchRequest{
		URLs:   req.URLs,
		Caller: CallerFrom(r),
	})
	if err != nil {
		return nil, err
	}
	out := make([]FetchResult, 0, len(docs))
	for _, doc := range docs {
		out = append(out, FetchResult{
			PageContent: doc.Content,
			Metadata: FetchMetadata{
				Source: doc.URL,
				Title:  doc.Title,
			},
		})
	}
	return out, nil
}

// CallerFrom maps the forwarded identity headers to a provider.Caller.
func CallerFrom(r *http.Request) provider.Caller {
	h := readCaller(r)
	return provider.Caller{
		Name:   h.Name,
		ID:     h.ID,
		Email:  h.Email,
		Role:   h.Role,
		ChatID: h.ChatID,
	}
}

// RequestContext returns the request context, which is cancelled when Open
// WebUI drops the connection.
func RequestContext(r *http.Request) context.Context { return r.Context() }

func optional(s string) *string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return &s
}
