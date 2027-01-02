package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dop251/goja"

	"github.com/Genesic/gokit/e2ekit"
)

// runJS runs src with an empty window object and returns window.result as JSON.
func runJS(t *testing.T, name, src string) string {
	t.Helper()
	vm := goja.New()
	if err := vm.Set("window", vm.NewObject()); err != nil {
		t.Fatal(err)
	}
	if _, err := vm.RunScript(name, src); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	v, err := vm.RunString("JSON.stringify(window.result)")
	if err != nil {
		t.Fatal(err)
	}
	return v.String()
}

func readFile(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The site serves its JS minified, and the minified JS does what the source
// does.
func TestAssetsJSMinified(t *testing.T) {
	s := start(t, false)
	src := readFile(t, "site/static/js/app.js")
	resp, min := s.do(t, "/static/js/app.js")
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/javascript") {
		t.Fatalf("status %d, Content-Type %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	if strings.Contains(min, "e2e test runs") || strings.Contains(min, "counter") || len(min) > len(src)/2 {
		t.Errorf("app.js not minified (%d of %d bytes): %s", len(min), len(src), min)
	}
	want := runJS(t, "app.js", src)
	if got := runJS(t, "app.min.js", min); got != want {
		t.Errorf("minified result %s, source result %s", got, want)
	}
	if !strings.Contains(want, `"longString":"spaces    kept"`) {
		t.Errorf("source result = %s", want)
	}
}

// Range requests get part of the minified file.
func TestAssetsRange(t *testing.T) {
	s := start(t, false)
	full := s.get(t, "/static/css/site.css")
	resp, part := s.do(t, "/static/css/site.css", "Range", "bytes=0-9")
	if resp.StatusCode != 206 || part != full[:10] {
		t.Errorf("range: %d %q, want 206 %q", resp.StatusCode, part, full[:10])
	}
}

// Served from a directory on disk, files that are not minified still take
// ranges.
func TestAssetsRangeFromDisk(t *testing.T) {
	s := start(t, false, "STATIC_DIR=site/static")
	resp, part := s.do(t, "/static/img/logo.svg", "Range", "bytes=0-3")
	if resp.StatusCode != 206 || part != "<svg" {
		t.Errorf("range: %d %q, want 206 \"<svg\"", resp.StatusCode, part)
	}
}

// CSS is minified; .min.js and other files are served as they are.
func TestAssetsOtherFiles(t *testing.T) {
	s := start(t, false)
	if got := s.get(t, "/static/css/site.css"); got != "body{margin:0;color:red}.nav a{padding:0 10px}" {
		t.Errorf("site.css = %q", got)
	}
	for _, name := range []string{"js/vendor.min.js", "img/logo.svg"} {
		if got := s.get(t, "/static/"+name); got != readFile(t, "site/static/"+name) {
			t.Errorf("%s changed: %q", name, got)
		}
	}
}

// A JS syntax error stops the site at startup, naming the file.
func TestAssetsSyntaxErrorAtStartup(t *testing.T) {
	s := start(t, true, "ASSETS_BROKEN=1")
	if st := s.exit(t, 5*time.Second); st.ExitCode() != 1 {
		t.Fatalf("exit code = %d, want 1", st.ExitCode())
	}
	if f := s.errOut.wait(t, "assets"); f.Str("level") != "FATAL" || !strings.Contains(f.Str("err"), "bad.js") {
		t.Errorf("fatal record = %v", f)
	}
}

// cmd/minify writes the same files the site serves.
func TestMinifyCommand(t *testing.T) {
	out := filepath.Join(t.TempDir(), "dist", "assets")
	if r := minify(t, "-o", out, "site/static"); r.Code != 0 {
		t.Fatalf("%+v", r)
	}
	s := start(t, false)
	for _, name := range []string{"js/app.js", "js/vendor.min.js", "css/site.css", "img/logo.svg"} {
		if got, want := readFile(t, filepath.Join(out, name)), s.get(t, "/static/"+name); got != want {
			t.Errorf("%s: wrote %q, site serves %q", name, got, want)
		}
	}
	// The output directory must not exist yet.
	if r := minify(t, "-o", out, "site/static"); r.Code == 0 || !strings.Contains(r.Stderr, "already exists") {
		t.Errorf("existing output: %+v", r)
	}
}

// A syntax error stops cmd/minify with exit status 1, naming the file, and
// leaves no output.
func TestMinifyCommandSyntaxError(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "out")
	if r := minify(t, "-o", out, "site/badassets"); r.Code != 1 || !strings.Contains(r.Stderr, "bad.js") {
		t.Fatalf("%+v", r)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Errorf("left behind: %v", entries)
	}
}

// A CSS syntax error stops cmd/minify too, naming the file and line. CSS the
// sites use, and valid nesting, still pass.
func TestMinifyCommandCSSSyntax(t *testing.T) {
	run := func(css string) (e2ekit.Result, string) {
		dir := t.TempDir()
		src, out := filepath.Join(dir, "src"), filepath.Join(dir, "out")
		if err := os.Mkdir(src, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(src, "site.css"), []byte(css), 0o644); err != nil {
			t.Fatal(err)
		}
		return minify(t, "-o", out, src), out
	}
	for css, want := range map[string]string{ // the line is where the mistake starts
		"a { color: ":                             `"{" not closed on line 1`,
		"a{color:red}\nb{\n\n\n":                  `"{" not closed on line 2`,
		"a{{{{ color:red":                         `"{" not closed`,
		"a{color:red}} b{color:blue}":             `unexpected "}" on line 1`,
		"a{b:c}\n/* unterminated\n\n\n":           "comment not closed on line 2",
		"a{content:\"x\n} b{color:blue}":          "string not closed on its line on line 1",
		"a{}\nb{content:\"open}":                  "string not closed on line 2",
		"a{b:rgb(1,2,3}":                          `unexpected "}" on line 1`,
		"a{}\nb{background:url(x y)}\nc{}\nd{}\n": "bad url() on line 2",
		"a{}\n.q{content:\"it\\\"":                "string not closed on line 2",
		"a{}\n@import url(theme.css":              "url( not closed on line 2",
		"a{}\n@import url(\"theme.css":            "url( not closed on line 2",
		"a{}\n@import url(\"theme.css)":           "url( not closed on line 2",
		"a{}\nb{background:url(x\\)":              "url( not closed on line 2",
	} {
		if r, _ := run(css); r.Code != 1 || !strings.Contains(r.Stderr, "site.css") || !strings.Contains(r.Stderr, want) {
			t.Errorf("%q: %+v, want exit 1 naming site.css and %q", css, r, want)
		}
	}

	good := `/*! license kept */
@import url(base.css);
@import url("print.css") print;
:root { --gap: 8px; --shadow: 0 1px 2px rgba(0,0,0,.2); }
@media (max-width: 600px) {
  @keyframes spin { from { transform: rotate(0) } to { transform: rotate(360deg) } }
  .a { padding: env(safe-area-inset-top) max(1px, var(--gap)); }
}
.b { -webkit-appearance: none; inset: 0; padding-block: calc(100% - (2 * 3px)); }
.c:not(.d) > e[f="g"]::before { content: '\201C'; color: red !important; }
.k::after { content: "a\\"; }
.l { background: url( "a b.png" ) url(x\)y) url(); }
@font-face { font-family: x; src: url(data:font/woff2;base64,AAAA) format("woff2"); }
@supports (display: grid) and (not (display: inline-grid)) { .h { grid-template-areas: "a b" "c d"; } }
.i { color: blue; &:hover { color: red } @media (min-width: 1px) { color: green } .j { margin: 0 } }
`
	r, out := run(good)
	if r.Code != 0 {
		t.Fatalf("good CSS: %+v", r)
	}
	if got := readFile(t, filepath.Join(out, "site.css")); !strings.Contains(got, "--gap:8px") || !strings.Contains(got, "@keyframes spin") {
		t.Errorf("good CSS minified to %q", got)
	}
}

// A trailing slash on -o works; an output inside the source is refused. Neither
// leaves anything behind on failure.
func TestMinifyCommandPaths(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "out") + "/"
	if r := minify(t, "-o", out, "site/static"); r.Code != 0 {
		t.Fatalf("trailing slash: %+v", r)
	}
	if got := readFile(t, filepath.Join(dir, "out", "css", "site.css")); got != "body{margin:0;color:red}.nav a{padding:0 10px}" {
		t.Errorf("site.css = %q", got)
	}

	src := filepath.Join(t.TempDir(), "src")
	if err := os.CopyFS(src, os.DirFS("site/static")); err != nil {
		t.Fatal(err)
	}
	for _, o := range []string{filepath.Join(src, "dist"), src} {
		if r := minify(t, "-o", o, src); r.Code == 0 || !strings.Contains(r.Stderr, "is inside") {
			t.Errorf("-o %s: %+v", o, r)
		}
	}
	entries, _ := os.ReadDir(src)
	for _, e := range entries {
		if e.Name() == "dist" || strings.HasPrefix(e.Name(), ".minify-") {
			t.Errorf("left behind: %s", e.Name())
		}
	}
}

// minify runs cmd/minify with args.
func minify(t *testing.T, args ...string) e2ekit.Result {
	t.Helper()
	return e2ekit.Run(t, e2ekit.Cmd{Path: minifyBin, Args: args})
}
