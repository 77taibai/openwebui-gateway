// Package keypool runs an upstream call against a pool of API keys.
//
// Search, fetch and image calls all share the same rules, so they live here
// instead of being copied into every provider.
package keypool

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"

	"github.com/77taibai/openwebui-gateway/internal/httpx"
	"github.com/77taibai/openwebui-gateway/internal/provider"
)

// retryableStatuses are the statuses that mean "this key is the problem", not
// "this request is the problem", so the next key in the pool is worth trying.
//
//	401 - missing or invalid API key
//	402 - daily free allowance used and the wallet is empty
//	403 - call forbidden by the upstream service
//	429 - per-minute limit or exhausted free allowance
var retryableStatuses = map[int]bool{
	http.StatusUnauthorized:        true,
	http.StatusPaymentRequired:     true,
	http.StatusForbidden:           true,
	http.StatusTooManyRequests:     true,
	http.StatusServiceUnavailable:  true,
	http.StatusInternalServerError: true,
}

// maxTransientRetries is how often a dropped connection is retried with the
// same key. Fetches render pages server-side, so a single reset can otherwise
// turn into a whole batch of missing content.
const maxTransientRetries = 2

// Do runs call with each key until one succeeds.
//
// Two kinds of failure are retried:
//
//   - a key-scoped rejection (see retryableStatuses), which moves on to the next
//     key in the pool;
//   - a transient transport failure, which is retried with the same key up to
//     maxTransientRetries times.
//
// Everything else fails immediately, so a malformed request is not multiplied
// by the pool size. The final error is returned unchanged.
func Do[T any](
	ctx context.Context,
	log *slog.Logger,
	source, op string,
	keys []string,
	call func(key string) (T, error),
) (T, error) {
	var zero T

	if log == nil {
		log = slog.Default()
	}

	for i, key := range keys {
		for attempt := 0; ; attempt++ {
			if err := ctx.Err(); err != nil {
				return zero, err
			}

			out, err := call(key)
			if err == nil {
				return out, nil
			}

			if Transient(err) && attempt < maxTransientRetries {
				log.Warn("retrying after a transient upstream failure",
					"source", source,
					"op", op,
					"key_index", i,
					"attempt", attempt+1,
					"error", err,
				)
				continue
			}

			if i == len(keys)-1 || !Retryable(err) {
				return zero, err
			}

			log.Warn("retrying with next api key",
				"source", source,
				"op", op,
				"key_index", i,
				"remaining", len(keys)-i-1,
				"error", err,
			)
			log.Debug("api key prefix", "source", source, "prefix", Prefix(key))
			break
		}
	}

	return zero, errors.New(source + ": no api key configured")
}

// Transient reports whether err is a transport failure worth retrying, as
// opposed to an upstream rejection of the request itself.
func Transient(err error) bool {
	var httpErr *provider.HTTPError
	if errors.As(err, &httpErr) {
		return httpErr.StatusCode >= 500
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		// The caller's budget is spent; retrying cannot help.
		return false
	}
	return httpx.NetworkError(err) || errors.Is(err, io.ErrUnexpectedEOF)
}

// Retryable reports whether another key may succeed where this one failed.
func Retryable(err error) bool {
	var httpErr *provider.HTTPError
	if errors.As(err, &httpErr) {
		return retryableStatuses[httpErr.StatusCode]
	}
	return false
}

// Prefix returns a log-safe fragment of a key.
func Prefix(key string) string {
	const keep = 12
	if len(key) <= keep {
		return "***"
	}
	return key[:keep] + "..."
}
