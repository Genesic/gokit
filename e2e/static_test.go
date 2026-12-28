package e2e

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Files carry a fixed Content-Type, an ETag and Cache-Control; a matching
// If-None-Match gets a 304.
func TestStaticHeaders(t *testing.T) {
	s := start(t, false)
	for path, ctype := range map[string]string{
		"/static/css/site.css":   "text/css; charset=utf-8",
		"/static/js/app.js":      "text/javascript; charset=utf-8",
		"/static/img/logo.svg":   "image/svg+xml",
		"/static/txt/big.txt":    "text/plain; charset=utf-8",
		"/static/img/pixel.avif": "image/avif",
	} {
		resp, _ := s.do(t, path)
		if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != ctype {
			t.Errorf("%s: %d %q", path, resp.StatusCode, resp.Header.Get("Content-Type"))
		}
		etag := resp.Header.Get("ETag")
		if !strings.HasPrefix(etag, `"`) || resp.Header.Get("Cache-Control") != "public, max-age=0" {
			t.Errorf("%s: ETag %q, Cache-Control %q", path, etag, resp.Header.Get("Cache-Control"))
		}
		if resp, body := s.do(t, path, "If-None-Match", etag); resp.StatusCode != 304 || body != "" {
			t.Errorf("%s: If-None-Match: %d %q", path, resp.StatusCode, body)
		}
	}
}

// The URL view's asset func writes (?v= this release) is cached for a year;
// another v, or none, gets CacheControl, which replaces the default.
func TestStaticCacheControl(t *testing.T) {
	s := start(t, false)
	m := regexp.MustCompile(`href="/css/site\.css(\?v=[^"]+)"`).FindStringSubmatch(s.get(t, "/view/home"))
	if m == nil {
		t.Fatal("no asset link on /view/home")
	}
	for url, want := range map[string]string{
		"/static/css/site.css" + m[1]:    "public, max-age=31536000, immutable",
		"/static/css/site.css?v=oldrel1": "public, max-age=0",
	} {
		if resp, _ := s.do(t, url); resp.Header.Get("Cache-Control") != want {
			t.Errorf("%s: Cache-Control = %q, want %q", url, resp.Header.Get("Cache-Control"), want)
		}
	}
	s = start(t, false, "STATIC_CACHE=no-cache")
	if resp, _ := s.do(t, "/static/css/site.css"); resp.Header.Get("Cache-Control") != "no-cache" {
		t.Errorf("STATIC_CACHE: Cache-Control = %q", resp.Header.Get("Cache-Control"))
	}
}

// Text is gzipped for clients that accept it; files gzip does not shrink,
// other clients and ranges get the plain bytes.
func TestStaticGzip(t *testing.T) {
	s := start(t, false)
	plain := s.get(t, "/static/txt/big.txt")
	if len(plain) < 1024 {
		t.Fatalf("big.txt is %d bytes", len(plain))
	}

	resp, body := s.do(t, "/static/txt/big.txt", "Accept-Encoding", "br, gzip;q=0.8")
	if resp.Header.Get("Content-Encoding") != "gzip" || resp.Header.Get("Vary") != "Accept-Encoding" {
		t.Fatalf("headers = %v", resp.Header)
	}
	zr, err := gzip.NewReader(strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := io.ReadAll(zr); !bytes.Equal(got, []byte(plain)) {
		t.Error("gunzipped body differs from the file")
	}
	if len(body) >= len(plain) {
		t.Errorf("gzipped %d bytes, plain %d", len(body), len(plain))
	}
	if resp.ContentLength != int64(len(body)) {
		t.Errorf("gzipped Content-Length = %d, body %d bytes", resp.ContentLength, len(body))
	}
	plainResp, _ := s.do(t, "/static/txt/big.txt", "Accept-Encoding", "identity") // not Go's own gzip
	if gzTag, tag := resp.Header.Get("ETag"), plainResp.Header.Get("ETag"); gzTag == tag || strings.HasPrefix(tag, "W/") {
		t.Errorf("ETags: gzip %q, plain %q", gzTag, tag)
	}
	if resp, _ := s.do(t, "/static/txt/big.txt", "Accept-Encoding", "gzip", "If-None-Match", resp.Header.Get("ETag")); resp.StatusCode != 304 {
		t.Errorf("If-None-Match with the gzip ETag: %d", resp.StatusCode)
	}

	for _, h := range [][]string{
		{"Accept-Encoding", "gzip;q=0"},
		{"Accept-Encoding", "identity"},
		{"Accept-Encoding", "gzip", "Range", "bytes=0-9"},
	} {
		resp, body := s.do(t, "/static/txt/big.txt", h...)
		if resp.Header.Get("Content-Encoding") != "" || !strings.HasPrefix(plain, body) {
			t.Errorf("%v: Content-Encoding %q, body %q", h, resp.Header.Get("Content-Encoding"), body[:min(len(body), 20)])
		}
	}
	if resp, _ := s.do(t, "/static/css/site.css", "Accept-Encoding", "gzip"); resp.Header.Get("Content-Encoding") != "" {
		t.Error("site.css gzipped though gzip makes it larger")
	}
}

func TestStaticHead(t *testing.T) {
	s := start(t, false)
	req, _ := http.NewRequest("HEAD", "http://"+s.addr+"/static/txt/big.txt", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if want := int64(len(s.get(t, "/static/txt/big.txt"))); resp.StatusCode != 200 || resp.ContentLength != want {
		t.Errorf("HEAD: %d, length %d", resp.StatusCode, resp.ContentLength)
	}
}

func TestStaticNotFound(t *testing.T) {
	s := start(t, false)
	for _, p := range []string{"/static/nope.js", "/static/js", "/static/js/", "/static/"} {
		if resp, _ := s.do(t, p); resp.StatusCode != 404 {
			t.Errorf("%s: %d, want 404", p, resp.StatusCode)
		}
	}
}

// A resumed download sends If-Range with the ETag it has: a strong one lets
// it get a 206.
func TestStaticIfRange(t *testing.T) {
	s := start(t, false)
	for _, p := range []string{"/static/txt/big.txt", "/static/img/logo.svg"} {
		first, plain := s.do(t, p, "Accept-Encoding", "identity")
		resp, body := s.do(t, p, "Accept-Encoding", "gzip", "Range", "bytes=0-3", "If-Range", first.Header.Get("ETag"))
		if resp.StatusCode != 206 || body != plain[:4] {
			t.Errorf("%s: %d %q", p, resp.StatusCode, body)
		}
	}
}

// HEAD gives the length of what GET would send, gzipped or not.
func TestStaticHeadGzip(t *testing.T) {
	s := start(t, false)
	_, gz := s.do(t, "/static/txt/big.txt", "Accept-Encoding", "gzip")
	req, _ := http.NewRequest("HEAD", "http://"+s.addr+"/static/txt/big.txt", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.ContentLength != int64(len(gz)) || resp.Header.Get("Content-Encoding") != "gzip" {
		t.Errorf("HEAD: length %d (want %d), %v", resp.ContentLength, len(gz), resp.Header)
	}
}

// A header sent as several lines, or spelled another way RFC 9110 allows,
// means the same as its usual form.
func TestStaticHeaderSpellings(t *testing.T) {
	s := start(t, false)
	const p = "/static/txt/big.txt"
	gzResp, _ := s.do(t, p, "Accept-Encoding", "gzip")
	plainResp, _ := s.do(t, p, "Accept-Encoding", "identity")
	gzTag, tag := gzResp.Header.Get("ETag"), plainResp.Header.Get("ETag")
	for _, c := range []struct {
		name   string
		header []string
		status int
		gzip   bool
	}{
		{"If-None-Match on two lines", []string{"Accept-Encoding", "identity", "If-None-Match", gzTag, "If-None-Match", tag}, 304, false},
		{"If-Match on two lines", []string{"Accept-Encoding", "identity", "If-Match", gzTag, "If-Match", tag}, 200, false},
		{"gzip;Q=0", []string{"Accept-Encoding", "gzip;Q=0"}, 200, false},
		{"*;Q=0", []string{"Accept-Encoding", "*;Q=0"}, 200, false},
		{"* then gzip;q=0", []string{"Accept-Encoding", "*", "Accept-Encoding", "gzip;q=0"}, 200, false},
		{"br then gzip", []string{"Accept-Encoding", "br", "Accept-Encoding", "gzip"}, 200, true},
		{"x-gzip", []string{"Accept-Encoding", "x-gzip"}, 200, true},
		{"x-gzip;q=0, *", []string{"Accept-Encoding", "x-gzip;q=0, *"}, 200, false},
	} {
		resp, _ := s.do(t, p, c.header...)
		if gz := resp.Header.Get("Content-Encoding") == "gzip"; resp.StatusCode != c.status || gz != c.gzip {
			t.Errorf("%s: %d, gzip %v; want %d, gzip %v", c.name, resp.StatusCode, gz, c.status, c.gzip)
		}
	}
}

// A symlinked directory in STATIC_DIR is skipped rather than stopping the
// site. Routes registered from Names serve each file; every other path under
// them reaches the site's own 404 page, the symlinked directory's files
// included.
func TestStaticNames(t *testing.T) {
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS("site/static")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "img"), filepath.Join(dir, "linked")); err != nil {
		t.Fatal(err)
	}
	// names a ServeMux pattern would read as a wildcard or unescape
	odd := map[string]string{"txt/{page}": "%7Bpage%7D", "txt/a%20b.txt": "a%2520b.txt", "txt/a b.txt": "a%20b.txt"}
	for name := range odd {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("file "+name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s := start(t, false, "STATIC_DIR="+dir)
	for name, escaped := range odd {
		if resp, body := s.do(t, "/files/txt/"+escaped); resp.StatusCode != 200 || body != "file "+name {
			t.Errorf("/files/txt/%s: %d %q", escaped, resp.StatusCode, body)
		}
	}
	if resp, _ := s.do(t, "/static/linked/logo.svg"); resp.StatusCode != 404 {
		t.Errorf("through the symlink: %d, want 404", resp.StatusCode)
	}
	for _, p := range []string{"css/site.css", "js/app.js", "js/vendor.min.js", "img/logo.svg", "img/pixel.avif", "txt/big.txt"} {
		resp, body := s.do(t, "/files/"+p)
		if _, want := s.do(t, "/static/"+p); resp.StatusCode != 200 || body != want {
			t.Errorf("/files/%s: %d, same as /static/: %v", p, resp.StatusCode, body == want)
		}
	}
	for _, p := range []string{"/files/nope.js", "/files/js", "/files/js/", "/files/", "/files/linked/logo.svg", "/files/txt/other"} {
		if resp, body := s.do(t, p); resp.StatusCode != 404 || !strings.Contains(body, "our own 404") {
			t.Errorf("%s: %d %q, want our own 404", p, resp.StatusCode, body)
		}
	}
}
