package owui

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

// handleSearch serves POST /search.
func (h *Handler) handleSearch(w http.ResponseWriter, r *http.Request) {
	start := time.Now()

	if !h.allowMethod(w, r) {
		return
	}
	if h.searcher == nil {
		h.log.Warn("search request rejected", "error", "search is not configured")
		writeResults(w, nil)
		return
	}

	var req SearchRequest
	if err := h.decode(w, r, &req); err != nil {
		h.log.Warn("rejected search request", "error", err)
		writeResults(w, nil)
		return
	}

	req.Query = strings.TrimSpace(req.Query)
	if req.Query == "" {
		h.log.Warn("rejected search request", "error", "query is empty")
		writeResults(w, nil)
		return
	}
	if req.Count <= 0 || req.Count > h.opts.MaxSearchCount {
		req.Count = h.opts.MaxSearchCount
	}

	caller := readCaller(r)
	h.log.Info("search request",
		"query", req.Query,
		"count", req.Count,
		"user", caller.Name,
		"chat", caller.ChatID,
	)

	results, err := h.searcher.Search(r, req)
	if err != nil {
		// Open WebUI discards the whole call on a non-2xx status, so answer with
		// an empty array and keep the detail in the logs.
		h.log.Error("search failed", "query", req.Query, "error", err)
		writeResults(w, nil)
		return
	}

	out := make([]SearchResult, 0, len(results))
	seen := make(map[string]struct{}, len(results))
	for _, res := range results {
		link := strings.TrimSpace(res.Link)
		if link == "" {
			continue
		}
		if _, dup := seen[link]; dup {
			continue
		}
		seen[link] = struct{}{}
		out = append(out, h.clampResult(res, link))
	}

	h.log.Info("search response",
		"query", req.Query,
		"results", len(out),
		"duration", time.Since(start).Round(time.Millisecond),
	)
	writeResults(w, out)
}

func (h *Handler) clampResult(res SearchResult, link string) SearchResult {
	res.Link = link
	if res.Title == nil && res.Snippet == nil {
		return res
	}
	if res.Title != nil {
		v := truncate(*res.Title, h.opts.MaxSnippetChars)
		if v == "" {
			res.Title = nil
		} else {
			res.Title = &v
		}
	}
	if res.Snippet != nil {
		v := truncate(*res.Snippet, h.opts.MaxSnippetChars)
		if v == "" {
			res.Snippet = nil
		} else {
			res.Snippet = &v
		}
	}
	return res
}

// handleFetch serves POST /fetch.
func (h *Handler) handleFetch(w http.ResponseWriter, r *http.Request) {
	start := time.Now()

	if !h.allowMethod(w, r) {
		return
	}
	if h.fetcher == nil {
		h.log.Warn("fetch request rejected", "error", "fetch is not configured")
		writeDocuments(w, nil)
		return
	}

	var req FetchRequest
	if err := h.decode(w, r, &req); err != nil {
		h.log.Warn("rejected fetch request", "error", err)
		writeDocuments(w, nil)
		return
	}

	urls := normaliseURLs(req.URLs, h.opts.MaxFetchURLs)
	if len(urls) == 0 {
		h.log.Warn("rejected fetch request", "error", "no usable urls")
		writeDocuments(w, nil)
		return
	}
	req.URLs = urls

	h.log.Info("fetch request", "urls", len(urls))

	results, err := h.fetcher.Fetch(r, req)
	if err != nil {
		h.log.Error("fetch failed", "urls", len(urls), "error", err)
		writeDocuments(w, nil)
		return
	}

	// Echo the requested URL verbatim: Open WebUI matches metadata.source
	// against the link it asked for and silently drops anything else.
	requested := make(map[string]struct{}, len(urls))
	for _, u := range urls {
		requested[u] = struct{}{}
	}

	out := make([]FetchResult, 0, len(results))
	for _, res := range results {
		if _, ok := requested[res.Metadata.Source]; !ok {
			continue
		}
		out = append(out, res)
	}

	h.log.Info("fetch response",
		"requested", len(urls),
		"pages", len(out),
		"duration", time.Since(start).Round(time.Millisecond),
	)
	writeDocuments(w, out)
}

func (h *Handler) allowMethod(w http.ResponseWriter, r *http.Request) bool {
	if r.Method == http.MethodPost {
		return true
	}
	w.Header().Set("Allow", http.MethodPost)
	http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	return false
}

func (h *Handler) decode(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, h.opts.MaxBodyBytes)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		return err
	}
	// Reject trailing data so a malformed caller is noticed instead of half
	// processed.
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("request body must contain exactly one JSON value")
	}
	return nil
}

// normaliseURLs trims, dedupes and caps the URL list.
func normaliseURLs(in []string, limit int) []string {
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, u := range in {
		u = strings.TrimSpace(u)
		if u == "" || (!strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://")) {
			continue
		}
		if _, dup := seen[u]; dup {
			continue
		}
		seen[u] = struct{}{}
		out = append(out, u)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

func truncate(s string, limit int) string {
	s = strings.TrimSpace(s)
	if limit <= 0 || len(s) <= limit {
		return s
	}
	cut := s[:limit]
	// Avoid splitting a UTF-8 rune in half.
	for len(cut) > 0 && !isRuneStart(cut[len(cut)-1]) {
		cut = cut[:len(cut)-1]
	}
	return cut
}

func isRuneStart(b byte) bool { return b&0xC0 != 0x80 }
