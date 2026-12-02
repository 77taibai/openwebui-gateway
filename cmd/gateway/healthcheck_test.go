package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestHealthcheckURL(t *testing.T) {
	cases := map[string]string{
		"":              "http://127.0.0.1:8000/healthz",
		":8000":         "http://127.0.0.1:8000/healthz",
		"0.0.0.0:9000":  "http://127.0.0.1:9000/healthz",
		"[::]:8000":     "http://127.0.0.1:8000/healthz",
		"127.0.0.1:80":  "http://127.0.0.1:80/healthz",
		"192.168.1.5:8": "http://192.168.1.5:8/healthz",
	}
	for listen, want := range cases {
		got, err := healthcheckURL(listen)
		if err != nil {
			t.Errorf("healthcheckURL(%q): %v", listen, err)
			continue
		}
		if got != want {
			t.Errorf("healthcheckURL(%q) = %q, want %q", listen, got, want)
		}
	}
}

func TestHealthcheckURLRejectsAddressWithoutPort(t *testing.T) {
	if _, err := healthcheckURL("localhost"); err == nil {
		t.Fatal("want error for address without port")
	}
}

// A wildcard listen address must still be reachable through loopback, which is
// what the container probe relies on.
func TestSelfHealthcheckReachesWildcardListener(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse test server url: %v", err)
	}
	t.Setenv("GATEWAY_LISTEN_ADDR", "0.0.0.0:"+u.Port())

	if err := selfHealthcheck(); err != nil {
		t.Fatalf("selfHealthcheck: %v", err)
	}
}

func TestSelfHealthcheckFailsOnNon200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse test server url: %v", err)
	}
	t.Setenv("GATEWAY_LISTEN_ADDR", u.Host)

	err = selfHealthcheck()
	if err == nil {
		t.Fatal("want error for 503 response")
	}
	if !strings.Contains(err.Error(), "503") {
		t.Fatalf("error = %v, want it to mention the status", err)
	}
}

func TestIsHealthcheckArgs(t *testing.T) {
	cases := map[string]struct {
		args []string
		want bool
	}{
		"flag":         {[]string{"-healthcheck"}, true},
		"long flag":    {[]string{"--healthcheck"}, true},
		"no args":      {nil, false},
		"other flag":   {[]string{"-version"}, false},
		"extra args":   {[]string{"-healthcheck", "x"}, false},
		"config value": {[]string{"healthcheck"}, false},
	}
	for name, tc := range cases {
		if got := isHealthcheckArgs(tc.args); got != tc.want {
			t.Errorf("%s: isHealthcheckArgs(%v) = %v, want %v", name, tc.args, got, tc.want)
		}
	}
}
