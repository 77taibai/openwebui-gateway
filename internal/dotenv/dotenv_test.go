package dotenv

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseBasics(t *testing.T) {
	in := strings.NewReader(strings.Join([]string{
		"# a comment",
		"",
		"SIMPLE=value",
		"export WITH_EXPORT=exported",
		"SPACES =  padded value  ",
		"EMPTY=",
		"QUOTED=\"hello world\"",
		"SINGLE='single quoted'",
		"COMMENTED=value # trailing comment",
		"HASH=abc#def",
		"ESCAPED=\"line1\\nline2\"",
		"URL=https://example.com/path?a=1&b=2",
	}, "\n"))

	pairs, err := Parse(in)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	got := make(map[string]string, len(pairs))
	for _, p := range pairs {
		got[p.Key] = p.Value
	}

	want := map[string]string{
		"SIMPLE":      "value",
		"WITH_EXPORT": "exported",
		"SPACES":      "padded value",
		"EMPTY":       "",
		"QUOTED":      "hello world",
		"SINGLE":      "single quoted",
		"COMMENTED":   "value",
		"HASH":        "abc#def",
		"ESCAPED":     "line1\nline2",
		"URL":         "https://example.com/path?a=1&b=2",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	if len(got) != len(want) {
		t.Errorf("parsed %d keys, want %d: %v", len(got), len(want), got)
	}
}

// A malformed line must be reported: silently skipping it would leave a
// required setting unset and produce a confusing startup error later.
func TestParseRejectsMalformedLines(t *testing.T) {
	cases := map[string]string{
		"missing equals":     "JUSTAWORD",
		"empty name":         "=value",
		"bad name":           "BAD NAME=value",
		"unterminated quote": `QUOTED="unclosed`,
		"trailing junk":      `QUOTED="value" extra`,
	}
	for name, line := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse(strings.NewReader(line)); err == nil {
				t.Fatalf("expected an error for %q", line)
			}
		})
	}
}

func TestParseAllowsBlankLinesAndComments(t *testing.T) {
	pairs, err := Parse(strings.NewReader("\n\n# only comments\n   \n"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(pairs) != 0 {
		t.Fatalf("got %d pairs, want 0", len(pairs))
	}
}

func TestLoadMissingFileIsNotAnError(t *testing.T) {
	res, err := Load(Options{Path: filepath.Join(t.TempDir(), "absent.env")})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if res.Loaded != 0 {
		t.Fatalf("loaded = %d, want 0", res.Loaded)
	}
}

// The real environment is authoritative: a container or CI value must not be
// silently overridden by a stray .env file.
func TestLoadDoesNotOverrideExistingEnvironment(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.env")
	if err := os.WriteFile(path, []byte("FROM_FILE=file\nONLY_FILE=file\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	env := map[string]string{"FROM_FILE": "environment"}
	res, err := Load(Options{
		Path:   path,
		Lookup: func(k string) (string, bool) { v, ok := env[k]; return v, ok },
		Set:    func(k, v string) error { env[k] = v; return nil },
	})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if env["FROM_FILE"] != "environment" {
		t.Errorf("FROM_FILE = %q, want the environment value", env["FROM_FILE"])
	}
	if env["ONLY_FILE"] != "file" {
		t.Errorf("ONLY_FILE = %q, want file", env["ONLY_FILE"])
	}
	if res.Loaded != 1 || res.Skipped != 1 {
		t.Errorf("loaded=%d skipped=%d, want 1/1", res.Loaded, res.Skipped)
	}
}

func TestLoadOverrideWhenRequested(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.env")
	if err := os.WriteFile(path, []byte("KEY=file\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	env := map[string]string{"KEY": "environment"}
	if _, err := Load(Options{
		Path:     path,
		Lookup:   func(k string) (string, bool) { v, ok := env[k]; return v, ok },
		Set:      func(k, v string) error { env[k] = v; return nil },
		Override: true,
	}); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if env["KEY"] != "file" {
		t.Fatalf("KEY = %q, want file", env["KEY"])
	}
}

// An empty process value still counts as set, so a deliberately cleared
// variable is not re-filled from the file.
func TestLoadTreatsEmptyEnvironmentValueAsSet(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.env")
	if err := os.WriteFile(path, []byte("KEY=from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	env := map[string]string{"KEY": ""}
	if _, err := Load(Options{
		Path:   path,
		Lookup: func(k string) (string, bool) { v, ok := env[k]; return v, ok },
		Set:    func(k, v string) error { env[k] = v; return nil },
	}); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if env["KEY"] != "" {
		t.Fatalf("KEY = %q, want it left empty", env["KEY"])
	}
}

func TestLoadReportsParseErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.env")
	if err := os.WriteFile(path, []byte("GOOD=1\nBROKEN\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := Load(Options{Path: path, Lookup: func(string) (string, bool) { return "", false },
		Set: func(string, string) error { return nil }}); err == nil {
		t.Fatal("expected a parse error")
	}
}
