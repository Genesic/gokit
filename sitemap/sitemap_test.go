package sitemap

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A file is closed before an entry would take it past maxBytes (50 MB, too
// big for a test to write), footer included.
func TestMaxBytes(t *testing.T) {
	entry := int64(len(appendElement(nil, "url", "https://site.example/p/1", time.Time{}, "", "")))
	full := int64(len(urlsetHeader)) + 2*entry + int64(len(urlsetFooter)) // a file of 2
	maxBytes = full + entry - 1                                           // a 3rd entry does not fit
	t.Cleanup(func() { maxBytes = 50 << 20 })
	dir := t.TempDir()
	w, err := Create(dir, Options{Site: "https://site.example"})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 7 {
		if err := w.Add(URL{Loc: "/p/" + string(rune('1'+i))}); err != nil {
			t.Fatal(err)
		}
	}
	files, err := w.Close()
	if err != nil || files != 4 { // 2, 2, 2, 1
		t.Fatalf("files = %d, %v; want 4", files, err)
	}
	for i, want := range []int64{full, full, full, full - entry} {
		fi, err := os.Stat(filepath.Join(dir, "sitemap"+string(rune('1'+i))+".xml"))
		if err != nil || fi.Size() != want {
			t.Errorf("file %d: %v bytes (%v), want %d", i+1, fi.Size(), err, want)
		}
	}
}

// Text is escaped for XML, and controls XML forbids become U+FFFD, so a
// caller's odd ChangeFreq cannot break the file.
func TestEscape(t *testing.T) {
	got := string(appendElement(nil, "url", "https://s.example/?a=1&b=2", time.Time{}, "we<ek\x01ly", "1\t"))
	want := "<url><loc>https://s.example/?a=1&amp;b=2</loc><changefreq>we&lt;ek\uFFFDly</changefreq><priority>1\t</priority></url>\n"
	if got != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

// A Path that is an origin alone means its root.
func TestPathWithoutPath(t *testing.T) {
	for _, p := range []string{"https://cdn.example", "//cdn.example"} {
		w, err := Create(t.TempDir(), Options{Site: "https://example.com", Path: p})
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		if got := w.path.String(); got != "https://cdn.example/" {
			t.Errorf("%s: %s", p, got)
		}
		w.Abort()
	}
}
