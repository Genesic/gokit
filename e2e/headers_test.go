package e2e

import (
	"testing"
)

// Every response carries the security headers, errors included; a handler
// can still change one, even in place, without changing later responses.
func TestSecurityHeaders(t *testing.T) {
	s := start(t, false)
	want := map[string]string{
		"X-Content-Type-Options": "nosniff",
		"X-Frame-Options":        "DENY",
		"Referrer-Policy":        "strict-origin-when-cross-origin",
	}
	for _, p := range []string{"/version", "/static/css/site.css", "/nosuchpage"} {
		resp, _ := s.do(t, p)
		for k, v := range want {
			if got := resp.Header.Get(k); got != v {
				t.Errorf("%s: %s = %q, want %q", p, k, got, v)
			}
		}
	}
	resp, body := s.do(t, "/framed")
	if resp.Header.Get("X-Frame-Options") != "SAMEORIGIN" || body != "may be framed" || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("/framed: %v %q", resp.Header, body)
	}
	// the next response still has it: the handler changed only its own copy
	if resp, _ := s.do(t, "/version"); resp.Header.Get("X-Frame-Options") != "DENY" {
		t.Errorf("after /framed: X-Frame-Options = %q", resp.Header.Get("X-Frame-Options"))
	}
}

// NoStore marks the response no-store.
func TestNoStore(t *testing.T) {
	s := start(t, false)
	if resp, body := s.do(t, "/api/ping"); body != "pong" || resp.Header.Get("Cache-Control") != "no-store" {
		t.Errorf("/api/ping: %q %v", body, resp.Header)
	}
}

// A header given in any case is the one the handler's Set replaces.
func TestHeadersCanonicalKey(t *testing.T) {
	s := start(t, false)
	resp, _ := s.do(t, "/cached")
	if got := resp.Header.Values("Cache-Control"); len(got) != 1 || got[0] != "max-age=60" {
		t.Errorf("Cache-Control = %q", got)
	}
}
