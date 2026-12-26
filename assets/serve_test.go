package assets

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/Genesic/gokit/buildinfo"
)

func TestAcceptsGzip(t *testing.T) {
	for h, want := range map[string]bool{
		"":               false,
		"gzip":           true,
		"GZIP":           true,
		"br, gzip;q=0.5": true,
		"gzip;q=0":       false,
		"gzip;q=0.0, *":  false,
		"*":              true,
		"*;q=0":          false,
		"*, gzip;q=0":    false,
		"identity":       false,
		"deflate, br":    false,
		"gzip;q=bad":     false,
		" gzip ; q=1 ":   true,
	} {
		if got := acceptsGzip(h); got != want {
			t.Errorf("acceptsGzip(%q) = %v", h, got)
		}
	}
}

func TestHandler(t *testing.T) {
	big := strings.Repeat("hello gokit ", 200)
	h, err := Handler(fstest.MapFS{
		"a/big.json": {Data: []byte(big)},
		"b.woff2":    {Data: []byte(big)},
		"c.bin":      {Data: []byte("\x00\x01")},
	}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	get := func(path string, header ...string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", path, nil)
		for i := 0; i+1 < len(header); i += 2 {
			r.Header.Set(header[i], header[i+1])
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if w := get("/a/big.json", "Accept-Encoding", "gzip"); w.Header().Get("Content-Encoding") != "gzip" || w.Header().Get("Content-Type") != "application/json" {
		t.Errorf("json: %v", w.Header())
	}
	if w := get("/b.woff2", "Accept-Encoding", "gzip"); w.Header().Get("Content-Encoding") != "" || w.Header().Get("Content-Type") != "font/woff2" {
		t.Errorf("woff2: %v", w.Header())
	}
	if w := get("/c.bin"); w.Header().Get("Content-Type") != "application/octet-stream" {
		t.Errorf("sniffed: %v", w.Header())
	}
	if w := get("/c.bin?v=" + buildinfo.Version()); w.Header().Get("Cache-Control") != versioned {
		t.Errorf("this release: %v", w.Header())
	}
	if w := get("/c.bin?v=old"); w.Header().Get("Cache-Control") != "public, max-age=0" {
		t.Errorf("other release: %v", w.Header())
	}
	if w := get("/a"); w.Code != http.StatusNotFound {
		t.Errorf("dir: %d", w.Code)
	}
}
