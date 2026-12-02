package httpx

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/77taibai/openwebui-gateway/internal/provider"
)

// maxResponseBytes caps how much of an upstream response is read, so a
// misbehaving endpoint cannot exhaust memory.
const maxResponseBytes = 32 << 20

// NewRequest builds a request with no body.
func NewRequest(ctx context.Context, method, endpoint string) (*http.Request, error) {
	return http.NewRequestWithContext(ctx, method, endpoint, nil)
}

// NewJSONRequest builds a request whose body is v encoded as JSON.
func NewJSONRequest(ctx context.Context, method, endpoint string, v any) (*http.Request, error) {
	body, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("cannot encode request body: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	return req, nil
}

// DoJSON performs req and decodes a successful JSON response into out.
func DoJSON(c *Client, req *http.Request, source string, out any) error {
	resp, err := c.Do(req)
	if err != nil {
		return fmt.Errorf("%s: request failed: %w", source, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return &provider.HTTPError{
			Source:     source,
			StatusCode: resp.StatusCode,
			Body:       Squash(readLimited(resp.Body)),
		}
	}

	dec := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes))
	if err := dec.Decode(out); err != nil {
		return fmt.Errorf("%s: cannot decode response: %w", source, err)
	}
	return nil
}

func readLimited(r io.Reader) string {
	b, err := io.ReadAll(io.LimitReader(r, maxErrorBody))
	if err != nil {
		return ""
	}
	return string(b)
}
