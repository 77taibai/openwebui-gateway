package owui

import (
	"encoding/json"
	"net/http"
)

// writeResults writes a search response.
//
// An empty slice is written as [] because Open WebUI requires a JSON array:
// a null body would fail its parser and turn the whole search into an error.
func writeResults(w http.ResponseWriter, results []SearchResult) {
	if results == nil {
		results = []SearchResult{}
	}
	writeJSON(w, http.StatusOK, results)
}

// writeDocuments writes a loader response.
func writeDocuments(w http.ResponseWriter, docs []FetchResult) {
	if docs == nil {
		docs = []FetchResult{}
	}
	writeJSON(w, http.StatusOK, docs)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
