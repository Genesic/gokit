package assets

import (
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/fstest"
)

const appJS = `// comment
function add(first, second) {
  var total = first + second;
  return total;
}
window.result = add(1, 2);
`

func testFS() fstest.MapFS {
	return fstest.MapFS{
		"js/app.js":        {Data: []byte(appJS)},
		"js/vendor.min.js": {Data: []byte("var  a = 1 ;\n")},
		"css/old.min.css":  {Data: []byte("a { color: ")}, // broken, but not checked: not minified
		"css/site.css":     {Data: []byte("body {\n  color : #ff0000 ;\n}\n")},
		"img/logo.svg":     {Data: []byte("<svg>\n</svg>\n")},
		"APP.JS":           {Data: []byte("var  b = 2 ;\n")},
	}
}

func TestKind(t *testing.T) {
	for name, want := range map[string]string{
		"a.js": "js", "x/A.JS": "js", "a.css": "css", "a.min.js": "", "a.min.css": "",
		"a.json": "", "a.jsx": "", "a.svg": "", "js": "",
	} {
		if got := kind(name); got != want {
			t.Errorf("kind(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestMinify(t *testing.T) {
	src := testFS()
	m, err := Minify(src)
	if err != nil {
		t.Fatal(err)
	}
	read := func(name string) string {
		t.Helper()
		b, err := fs.ReadFile(m, name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if got := read("js/app.js"); strings.Contains(got, "comment") || strings.Contains(got, "total") || len(got) > len(appJS)*2/3 {
		t.Errorf("app.js not minified: %q", got)
	}
	if got := read("css/site.css"); got != "body{color:red}" {
		t.Errorf("site.css = %q", got)
	}
	if got := read("APP.JS"); got != "var b=2" {
		t.Errorf("APP.JS = %q", got)
	}
	for _, name := range []string{"js/vendor.min.js", "css/old.min.css", "img/logo.svg"} {
		if got := read(name); got != string(src[name].Data) {
			t.Errorf("%s changed: %q", name, got)
		}
	}
	// Stat has the minified size (TestFS checks ReadDir agrees).
	info, err := fs.Stat(m, "css/site.css")
	if err != nil || info.Size() != int64(len("body{color:red}")) || info.Name() != "site.css" {
		t.Errorf("Stat = %v %v", info, err)
	}
	if err := fstest.TestFS(m, "js/app.js", "js/vendor.min.js", "css/site.css", "img/logo.svg", "APP.JS"); err != nil {
		t.Error(err)
	}
}

func TestMinifySyntaxError(t *testing.T) {
	_, err := Minify(fstest.MapFS{"ok.js": {Data: []byte("var a = 1")}, "js/bad.js": {Data: []byte("function (")}})
	if err == nil || !strings.Contains(err.Error(), "js/bad.js") {
		t.Errorf("err = %v", err)
	}
}

// An FS may hand out files that share one buffer: checking a file leaves the
// bytes after it as they were.
func TestMinifyCSSKeepsSharedBuffer(t *testing.T) {
	buf := []byte("a{b:c}X")
	if err := checkCSS(buf[:6]); err != nil {
		t.Fatal(err)
	}
	if buf[6] != 'X' {
		t.Errorf("byte after the file = %q, want 'X'", buf[6])
	}
}

func TestMinifyCSSSyntaxError(t *testing.T) {
	_, err := Minify(fstest.MapFS{"ok.css": {Data: []byte("a{b:c}")}, "css/bad.css": {Data: []byte("a { color: ")}})
	if err == nil || !strings.Contains(err.Error(), "css/bad.css") {
		t.Errorf("err = %v", err)
	}
}

// http.FileServerFS serves the minified bytes, with the right length and ranges.
func TestServe(t *testing.T) {
	m, err := Minify(testFS())
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.FileServerFS(m))
	defer srv.Close()
	get := func(path, rng string) (*http.Response, string) {
		req, _ := http.NewRequest("GET", srv.URL+path, nil)
		if rng != "" {
			req.Header.Set("Range", rng)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, string(b)
	}
	resp, body := get("/css/site.css", "")
	if body != "body{color:red}" || resp.Header.Get("Content-Length") != "15" || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/css") {
		t.Errorf("site.css: %q %v", body, resp.Header)
	}
	if resp, body := get("/css/site.css", "bytes=0-3"); resp.StatusCode != http.StatusPartialContent || body != "body" {
		t.Errorf("range: %d %q", resp.StatusCode, body)
	}
}

// With os.DirFS, files that are not minified keep Seek, so ranges work.
func TestServeDirFS(t *testing.T) {
	dir := t.TempDir()
	if err := os.CopyFS(dir, testFS()); err != nil {
		t.Fatal(err)
	}
	m, err := Minify(os.DirFS(dir))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.FileServerFS(m))
	defer srv.Close()
	req, _ := http.NewRequest("GET", srv.URL+"/img/logo.svg", nil)
	req.Header.Set("Range", "bytes=0-3")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusPartialContent || string(b) != "<svg" {
		t.Errorf("range: %d %q", resp.StatusCode, b)
	}
}
