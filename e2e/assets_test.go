package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dop251/goja"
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
	if f := s.errOut.wait(t, "assets"); f.str("level") != "FATAL" || !strings.Contains(f.str("err"), "bad.js") {
		t.Errorf("fatal record = %v", f)
	}
}

// cmd/minify writes the same files the site serves.
func TestMinifyCommand(t *testing.T) {
	out := filepath.Join(t.TempDir(), "dist", "assets")
	cmd := exec.Command(minifyBin, "-o", out, "site/static")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	s := start(t, false)
	for _, name := range []string{"js/app.js", "js/vendor.min.js", "css/site.css", "img/logo.svg"} {
		if got, want := readFile(t, filepath.Join(out, name)), s.get(t, "/static/"+name); got != want {
			t.Errorf("%s: wrote %q, site serves %q", name, got, want)
		}
	}
	// The output directory must not exist yet.
	if b, err := exec.Command(minifyBin, "-o", out, "site/static").CombinedOutput(); err == nil || !strings.Contains(string(b), "already exists") {
		t.Errorf("existing output: %v %s", err, b)
	}
}

// A syntax error stops cmd/minify with exit status 1, naming the file, and
// leaves no output.
func TestMinifyCommandSyntaxError(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "out")
	b, err := exec.Command(minifyBin, "-o", out, "site/badassets").CombinedOutput()
	if e, ok := err.(*exec.ExitError); !ok || e.ExitCode() != 1 || !strings.Contains(string(b), "bad.js") {
		t.Fatalf("err %v, output %s", err, b)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Errorf("left behind: %v", entries)
	}
}

// A trailing slash on -o works; an output inside the source is refused. Neither
// leaves anything behind on failure.
func TestMinifyCommandPaths(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "out") + "/"
	if b, err := exec.Command(minifyBin, "-o", out, "site/static").CombinedOutput(); err != nil {
		t.Fatalf("trailing slash: %v %s", err, b)
	}
	if got := readFile(t, filepath.Join(dir, "out", "css", "site.css")); got != "body{margin:0;color:red}.nav a{padding:0 10px}" {
		t.Errorf("site.css = %q", got)
	}

	src := filepath.Join(t.TempDir(), "src")
	if err := os.CopyFS(src, os.DirFS("site/static")); err != nil {
		t.Fatal(err)
	}
	for _, o := range []string{filepath.Join(src, "dist"), src} {
		b, err := exec.Command(minifyBin, "-o", o, src).CombinedOutput()
		if err == nil || !strings.Contains(string(b), "is inside") {
			t.Errorf("-o %s: %v %s", o, err, b)
		}
	}
	entries, _ := os.ReadDir(src)
	for _, e := range entries {
		if e.Name() == "dist" || strings.HasPrefix(e.Name(), ".minify-") {
			t.Errorf("left behind: %s", e.Name())
		}
	}
}
