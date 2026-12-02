// Package envx reads configuration from environment variables and collects
// malformed values so that every problem is reported at once.
package envx

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Reader reads environment variables and records the errors it finds.
type Reader struct {
	errs []error
}

// New returns an empty Reader.
func New() *Reader { return &Reader{} }

// Err returns every collected error joined into one.
func (r *Reader) Err() error {
	if len(r.errs) == 0 {
		return nil
	}
	return errors.Join(r.errs...)
}

// Add records an error found while validating configuration.
func (r *Reader) Add(err error) {
	if err != nil {
		r.errs = append(r.errs, err)
	}
}

// Addf records a formatted error.
func (r *Reader) Addf(format string, args ...any) {
	r.errs = append(r.errs, fmt.Errorf(format, args...))
}

// Optional returns the trimmed value of key and whether it holds a non-empty
// value. Unset and empty variables are treated identically.
func (r *Reader) Optional(key string) (string, bool) {
	v, ok := os.LookupEnv(key)
	if !ok {
		return "", false
	}
	if v = strings.TrimSpace(v); v == "" {
		return "", false
	}
	return v, true
}

// String returns the trimmed value of key, or def.
func (r *Reader) String(key, def string) string {
	if v, ok := r.Optional(key); ok {
		return v
	}
	return def
}

// Required returns the trimmed value of key and records an error when unset.
func (r *Reader) Required(key string) string {
	if v, ok := r.Optional(key); ok {
		return v
	}
	r.Addf("%s is required", key)
	return ""
}

// Int returns key parsed as an integer, or def.
func (r *Reader) Int(key string, def int) int {
	v, ok := r.Optional(key)
	if !ok {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		r.Addf("%s must be an integer, got %q", key, v)
		return def
	}
	return n
}

// IntPtr returns a pointer to key parsed as an integer, or nil when unset.
func (r *Reader) IntPtr(key string) *int {
	v, ok := r.Optional(key)
	if !ok {
		return nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		r.Addf("%s must be an integer, got %q", key, v)
		return nil
	}
	return &n
}

// Bool returns key parsed as a boolean, or def.
func (r *Reader) Bool(key string, def bool) bool {
	v, ok := r.Optional(key)
	if !ok {
		return def
	}
	switch strings.ToLower(v) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		r.Addf("%s must be a boolean (true/false), got %q", key, v)
		return def
	}
}

// Duration returns key parsed as a duration, or def. A bare number is read as
// seconds, so both "30" and "30s" are accepted.
func (r *Reader) Duration(key string, def time.Duration) time.Duration {
	v, ok := r.Optional(key)
	if !ok {
		return def
	}
	if secs, err := strconv.Atoi(v); err == nil {
		return time.Duration(secs) * time.Second
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		r.Addf("%s must be a duration like \"30s\" or a number of seconds, got %q", key, v)
		return def
	}
	return d
}

// List returns key split on sep with empty entries removed, or def.
func (r *Reader) List(key string, def []string, sep string) []string {
	v, ok := r.Optional(key)
	if !ok {
		return def
	}
	return splitList(v, sep)
}

// JSONList returns a JSON array of strings from key. A value that does not
// start with '[' is read as a delimited list instead, which keeps plain
// environment values readable.
func (r *Reader) JSONList(key string, def []string, sep string) []string {
	v, ok := r.Optional(key)
	if !ok {
		return def
	}
	if !strings.HasPrefix(v, "[") {
		return splitList(v, sep)
	}
	var out []string
	if err := json.Unmarshal([]byte(v), &out); err != nil {
		r.Addf("%s must be a JSON array of strings or a %q-delimited list: %v", key, sep, err)
		return def
	}
	return trimAll(out)
}

// OneOf returns the canonical form of key's value when it is one of allowed,
// or def when the variable is unset. An invalid value is recorded as an error.
func (r *Reader) OneOf(key, def string, allowed ...string) string {
	v, ok := r.Optional(key)
	if !ok {
		return def
	}
	for _, a := range allowed {
		if strings.EqualFold(v, a) {
			return a
		}
	}
	r.Addf("%s must be one of %s, got %q", key, strings.Join(allowed, ", "), v)
	return def
}

func splitList(v, sep string) []string {
	parts := strings.Split(v, sep)
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func trimAll(in []string) []string {
	out := make([]string, 0, len(in))
	for _, v := range in {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}
