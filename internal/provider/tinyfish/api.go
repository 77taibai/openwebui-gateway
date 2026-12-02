package tinyfish

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// apiSearchResponse is the TinySearch response envelope.
type apiSearchResponse struct {
	Query        string         `json:"query"`
	Results      []apiSearchHit `json:"results"`
	TotalResults int            `json:"total_results"`
	Page         int            `json:"page"`
}

// apiSearchHit is one TinySearch result. News and academic fields exist on the
// upstream response but are not used, because Open WebUI only keeps link,
// title and snippet.
type apiSearchHit struct {
	Position int    `json:"position"`
	Title    string `json:"title"`
	Snippet  string `json:"snippet"`
	URL      string `json:"url"`
}

// apiFetchRequest is the TinyFetch request body.
type apiFetchRequest struct {
	URLs            []string `json:"urls"`
	Format          string   `json:"format,omitempty"`
	Purpose         string   `json:"purpose,omitempty"`
	TTL             *int     `json:"ttl,omitempty"`
	PerURLTimeoutMS *int     `json:"per_url_timeout_ms,omitempty"`
}

// apiFetchResponse is the TinyFetch response envelope. Per-URL failures arrive
// in Errors alongside a 200 status.
type apiFetchResponse struct {
	Results []apiFetchResult `json:"results"`
	Errors  []apiFetchError  `json:"errors"`
}

// apiFetchResult is the extracted content of one page.
type apiFetchResult struct {
	URL         string     `json:"url"`
	FinalURL    string     `json:"final_url"`
	Title       string     `json:"title"`
	Description string     `json:"description"`
	Text        flexString `json:"text"`
}

// apiFetchError is a per-URL failure.
type apiFetchError struct {
	URL    string `json:"url"`
	Error  string `json:"error"`
	Status int    `json:"status"`
}

// flexString unmarshals a JSON string, or re-encodes any other JSON value as
// text. TinyFetch returns page content as a string for markdown/html formats
// and as a document tree object for the json format.
type flexString string

// UnmarshalJSON implements json.Unmarshaler.
func (f *flexString) UnmarshalJSON(b []byte) error {
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		*f = ""
		return nil
	}
	if b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*f = flexString(s)
		return nil
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, b); err != nil {
		return fmt.Errorf("tinyfish: cannot read page text: %w", err)
	}
	*f = flexString(compact.String())
	return nil
}

// String returns the text form of the field.
func (f flexString) String() string { return string(f) }
