package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBrowserICEConfiguration(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "private-test-key")
	t.Setenv("PION_NAT1TO1_IP", "203.0.113.11")
	for _, tc := range []struct {
		raw, want string
	}{
		{"", "[]"},
		{"   ", "[]"},
		{"stun:stun.example.org", `[{"urls":["stun:stun.example.org"]}]`},
		{" stun:127.0.0.1:3478, stun:[2001:db8::1]:5349 ", `[{"urls":["stun:127.0.0.1:3478","stun:[2001:db8::1]:5349"]}]`},
	} {
		urls, err := browserSTUNURLs(tc.raw)
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		roomHandler(nil, urls).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ice-servers", nil))
		if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != tc.want {
			t.Errorf("for %q got HTTP %d and %q, want %s", tc.raw, rec.Code, rec.Body.String(), tc.want)
		}
		if rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Content-Type") != "application/json" {
			t.Errorf("unexpected headers: %v", rec.Header())
		}
	}
}

func TestRejectInvalidBrowserSTUNURLs(t *testing.T) {
	for _, entry := range []string{
		"", "https://example.org", "turn:relay.example.org", "turns:user:password@relay.example.org",
		"stun:", "stun://example.org", "stun:example.org:", "stun:host:0", "stun:host:65536", "stun:host:abc",
		"stun:user@host", "stun:user:password@host", "stun:host/path", "stun:host?transport=tcp",
		"stun:host#fragment", "stun:bad host", "stun:[broken]", "stun:bad..name", "stun:127.0.0.999", "stun:host\ncredential",
	} {
		urls, err := browserSTUNURLs("stun:valid.example.org," + entry)
		if err == nil || urls != nil || !strings.Contains(err.Error(), "BROWSER_STUN_URLS entry 2") || strings.Contains(err.Error(), "password") {
			t.Errorf("expected a redacted configuration error for %q, got %v, %v", entry, urls, err)
		}
	}
}
