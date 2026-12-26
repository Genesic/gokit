package middleware

import (
	"net/http"
	"net/textproto"
	"slices"
)

// Headers sets h on every response before the handler runs, so a handler
// can still change or delete any of them.
func Headers(h http.Header) func(http.Handler) http.Handler {
	canon := make(http.Header, len(h))
	for k, v := range h {
		// as Set, Get and Del spell it, so the handler finds it
		canon[textproto.CanonicalMIMEHeaderKey(k)] = slices.Clone(v)
	}
	h = canon
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hd := w.Header()
			for k, v := range h {
				hd[k] = slices.Clone(v) // the handler may change it in place
			}
			next.ServeHTTP(w, r)
		})
	}
}

// SecurityHeaders sets headers every page should carry: no MIME sniffing, no
// framing by other sites' pages, and only the origin sent as the referrer
// to other sites. A page that must be framed deletes X-Frame-Options. HSTS
// belongs in nginx, which holds the TLS.
var SecurityHeaders = Headers(http.Header{
	"X-Content-Type-Options": {"nosniff"},
	"X-Frame-Options":        {"DENY"},
	"Referrer-Policy":        {"strict-origin-when-cross-origin"},
})

// NoStore sets Cache-Control: no-store, for responses no browser or proxy
// should keep (an API, an admin page).
var NoStore = Headers(http.Header{"Cache-Control": {"no-store"}})
