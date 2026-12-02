// Package dotenv loads KEY=VALUE pairs from a file into the process
// environment.
//
// It exists so a local run can use the .env file that .env.example documents.
// Real environment variables always win: a value already present in the
// environment is never overwritten, which keeps container and CI configuration
// authoritative.
package dotenv

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
)

// Lookup reports the value of a process environment variable.
type Lookup func(key string) (string, bool)

// Setter stores a value in the process environment.
type Setter func(key, value string) error

// Options controls where Load reads from and how results are reported.
type Options struct {
	// Path is the file to read.
	Path string
	// Lookup reports existing environment values. Defaults to os.LookupEnv.
	Lookup Lookup
	// Set stores a value. Defaults to os.Setenv.
	Set Setter
	// Override replaces a value that already exists in the environment.
	Override bool
}

// Result reports what Load did, for logging.
type Result struct {
	// Path is the file that was read.
	Path string
	// Loaded is the number of variables applied.
	Loaded int
	// Skipped is the number of variables left alone because they were already
	// set in the environment.
	Skipped int
}

// Load reads the file and applies its values.
//
// A missing file is not an error: the caller decides whether the file is
// required. Anything else, including a malformed line, is reported so a typo
// cannot silently leave a required setting unset.
func Load(opts Options) (Result, error) {
	if opts.Lookup == nil {
		opts.Lookup = os.LookupEnv
	}
	if opts.Set == nil {
		opts.Set = os.Setenv
	}

	f, err := os.Open(opts.Path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return Result{Path: opts.Path}, nil
		}
		return Result{Path: opts.Path}, err
	}
	defer f.Close()

	pairs, err := Parse(f)
	if err != nil {
		return Result{Path: opts.Path}, fmt.Errorf("%s: %w", opts.Path, err)
	}

	res := Result{Path: opts.Path}
	for _, kv := range pairs {
		if _, exists := opts.Lookup(kv.Key); exists && !opts.Override {
			res.Skipped++
			continue
		}
		if err := opts.Set(kv.Key, kv.Value); err != nil {
			return res, fmt.Errorf("%s: cannot set %s: %w", opts.Path, kv.Key, err)
		}
		res.Loaded++
	}
	return res, nil
}

// Pair is one parsed entry.
type Pair struct {
	Key   string
	Value string
}

// Parse reads KEY=VALUE lines.
//
// Supported syntax, which is the subset of dotenv files that does not need a
// second parser to explain:
//
//   - blank lines and lines starting with # are ignored;
//   - an optional "export " prefix is stripped;
//   - values may be wrapped in single or double quotes;
//   - \n and \" inside a double-quoted value are unescaped;
//   - # starts a comment only when it is outside quotes and preceded by space.
func Parse(r io.Reader) ([]Pair, error) {
	var out []Pair
	scanner := bufio.NewScanner(r)
	// Configuration values such as DOMAIN lists can be long.
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")

		key, raw, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("line %d: expected KEY=VALUE, got %q", lineNo, line)
		}
		key = strings.TrimSpace(key)
		if key == "" {
			return nil, fmt.Errorf("line %d: empty variable name", lineNo)
		}
		if err := validateKey(key); err != nil {
			return nil, fmt.Errorf("line %d: %w", lineNo, err)
		}

		value, err := parseValue(strings.TrimSpace(raw))
		if err != nil {
			return nil, fmt.Errorf("line %d (%s): %w", lineNo, key, err)
		}
		out = append(out, Pair{Key: key, Value: value})
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// validateKey rejects names that cannot be set with os.Setenv.
func validateKey(key string) error {
	for i, r := range key {
		switch {
		case r == '_' || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z'):
		case i > 0 && r >= '0' && r <= '9':
		default:
			return fmt.Errorf("invalid variable name %q", key)
		}
	}
	return nil
}

func parseValue(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}

	switch raw[0] {
	case '\'', '"':
		quote := raw[0]
		end := -1
		for i := 1; i < len(raw); i++ {
			if quote == '"' && raw[i] == '\\' {
				i++
				continue
			}
			if raw[i] == quote {
				end = i
				break
			}
		}
		if end < 0 {
			return "", errors.New("unterminated quoted value")
		}
		inner := raw[1:end]
		rest := strings.TrimSpace(raw[end+1:])
		if rest != "" && !strings.HasPrefix(rest, "#") {
			return "", fmt.Errorf("unexpected text after closing quote: %q", rest)
		}
		if quote == '"' {
			inner = unescapeDouble(inner)
		}
		return inner, nil
	}

	// Unquoted: a # begins a comment only after whitespace, so a value such as
	// "abc#def" survives intact.
	for i := 1; i < len(raw); i++ {
		if raw[i] == '#' && (raw[i-1] == ' ' || raw[i-1] == '\t') {
			return strings.TrimSpace(raw[:i]), nil
		}
	}
	return strings.TrimSpace(raw), nil
}

func unescapeDouble(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			switch s[i+1] {
			case 'n':
				b.WriteByte('\n')
				i++
				continue
			case '"':
				b.WriteByte('"')
				i++
				continue
			case '\\':
				b.WriteByte('\\')
				i++
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
