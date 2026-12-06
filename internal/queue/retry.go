package queue

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/77taibai/openwebui-gateway/internal/httpx"
	"github.com/77taibai/openwebui-gateway/internal/provider"
)

// Retryable reports whether err is worth another attempt.
//
// The rule is "the upstream, not the request, is the problem":
//
//   - 429 is the whole reason this package exists: the budget refills, so the
//     same request will succeed later;
//   - 5xx is a transient upstream failure;
//   - a transport failure may be a dropped connection.
//
// A 4xx other than 429 is a rejection of the request itself, so repeating it
// only wastes budget. A caller-side cancellation is never retried.
func Retryable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}

	var httpErr *provider.HTTPError
	if errors.As(err, &httpErr) {
		switch {
		case httpErr.StatusCode == http.StatusTooManyRequests:
			return true
		case httpErr.StatusCode >= 500:
			return true
		default:
			return false
		}
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	return httpx.NetworkError(err) || errors.Is(err, io.ErrUnexpectedEOF)
}

// RetryAfterFromError extracts the delay an upstream asked for. SiliconFlow
// does not document a Retry-After header on 429, so this reports false unless a
// provider wraps one; it exists so a future upstream hint is honoured.
func RetryAfterFromError(err error) (time.Duration, bool) {
	var hint interface{ RetryAfter() (time.Duration, bool) }
	if errors.As(err, &hint) {
		return hint.RetryAfter()
	}
	return 0, false
}
