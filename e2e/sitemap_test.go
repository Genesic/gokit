package e2e

import (
	"compress/gzip"
	"encoding/xml"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func sitemapSite(t *testing.T) (*site, string) {
	dir := filepath.Join(t.TempDir(), "public", "sitemaps")
	return start(t, false, "SITEMAP_DIR="+dir), dir
}

func runSitemap(t *testing.T, s *site, query string) (int, string) {
	t.Helper()
	resp, body := s.post(t, "/sitemap?"+query, url.Values{})
	return resp.StatusCode, body
}

func readSitemap(t *testing.T, path string) string {
	t.Helper()
	if !strings.HasSuffix(path, ".gz") {
		return readFile(t, path)
	}
	zr, err := gzip.NewReader(strings.NewReader(readFile(t, path)))
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

type urlset struct {
	URLs []struct {
		Loc        string `xml:"loc"`
		LastMod    string `xml:"lastmod"`
		ChangeFreq string `xml:"changefreq"`
		Priority   string `xml:"priority"`
	} `xml:"url"`
}

type index struct {
	Sitemaps []struct {
		Loc     string `xml:"loc"`
		LastMod string `xml:"lastmod"`
	} `xml:"sitemap"`
}

func names(t *testing.T, dir string) []string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var ns []string
	for _, e := range es {
		ns = append(ns, e.Name())
	}
	return ns
}

// 25 URLs at 10 a file: three data files and an index naming them, every URL
// once and escaped, LastMod in UTC, foreign URLs refused but the run going on.
func TestSitemapFiles(t *testing.T) {
	s, dir := sitemapSite(t)
	if code, body := runSitemap(t, s, "n=25&max=10&foreign"); code != 200 || body != "files=3 urls=23 skipped=2" {
		t.Fatalf("%d %s", code, body)
	}
	if got, want := names(t, dir), []string{"sitemap.xml", "sitemap1.xml", "sitemap2.xml", "sitemap3.xml"}; !slices.Equal(got, want) {
		t.Errorf("files %v, want %v", got, want)
	}
	var idx index
	if err := xml.Unmarshal([]byte(readSitemap(t, filepath.Join(dir, "sitemap.xml"))), &idx); err != nil {
		t.Fatal(err)
	}
	var locs []string
	for i, sm := range idx.Sitemaps {
		if want := "https://site.example/sitemaps/sitemap" + string(rune('1'+i)) + ".xml"; sm.Loc != want {
			t.Errorf("index entry %d = %s, want %s", i, sm.Loc, want)
		}
		if _, err := time.Parse(time.RFC3339, sm.LastMod); err != nil {
			t.Errorf("index lastmod %q", sm.LastMod)
		}
		var us urlset
		raw := readSitemap(t, filepath.Join(dir, filepath.Base(sm.Loc)))
		if err := xml.Unmarshal([]byte(raw), &us); err != nil {
			t.Fatalf("%s: %v", sm.Loc, err)
		}
		for _, u := range us.URLs {
			locs = append(locs, u.Loc)
		}
		if i == 0 {
			if !strings.Contains(raw, "?a=1&amp;b=%3C1%3E&amp;c=%E5%9C%96%20x</loc>") {
				t.Errorf("loc not escaped: %.300s", raw)
			}
			if u := us.URLs[0]; u.LastMod != "2026-01-01T19:04:05Z" || u.ChangeFreq != "weekly" || u.Priority != "0.8" {
				t.Errorf("first url %+v", u)
			}
			if strings.Contains(raw, "/item/2?a=1&amp;b=%3C2%3E&amp;c=%E5%9C%96%20x</loc><lastmod>") {
				t.Error("zero LastMod written")
			}
		}
	}
	if len(locs) != 23 || locs[0] != "https://site.example/item/1?a=1&b=%3C1%3E&c=%E5%9C%96%20x" || slices.Contains(locs, "https://other.example/item") {
		t.Errorf("%d locs: %v", len(locs), locs)
	}
}

// Gzip data files; a smaller run removes the files the new index no longer
// lists, and switching off gzip removes the .gz ones; other files stay.
func TestSitemapRerun(t *testing.T) {
	s, dir := sitemapSite(t)
	if code, body := runSitemap(t, s, "n=30&max=10&gzip"); code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	if !strings.Contains(readSitemap(t, filepath.Join(dir, "sitemap3.xml.gz")), "/item/30?") {
		t.Error("gzip file lacks item 30")
	}
	if !strings.Contains(readSitemap(t, filepath.Join(dir, "sitemap.xml")), "/sitemaps/sitemap2.xml.gz</loc>") {
		t.Error("index lacks the .gz name")
	}
	os.WriteFile(filepath.Join(dir, "robots.txt"), []byte("x"), 0o644)
	if code, body := runSitemap(t, s, "n=15&max=10&gzip"); code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	if got, want := names(t, dir), []string{"robots.txt", "sitemap.xml", "sitemap1.xml.gz", "sitemap2.xml.gz"}; !slices.Equal(got, want) {
		t.Errorf("after a smaller run: %v, want %v", got, want)
	}
	if code, body := runSitemap(t, s, "n=5"); code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	if got, want := names(t, dir), []string{"robots.txt", "sitemap.xml", "sitemap1.xml"}; !slices.Equal(got, want) {
		t.Errorf("after gzip off: %v, want %v", got, want)
	}
}

// A run that fails midway leaves the live files as they were and no staging
// directory behind.
func TestSitemapFailureKeepsLive(t *testing.T) {
	s, dir := sitemapSite(t)
	runSitemap(t, s, "n=12&max=10")
	before := readSitemap(t, filepath.Join(dir, "sitemap2.xml"))
	if code, _ := runSitemap(t, s, "n=40&max=10&fail_at=35"); code != 500 {
		t.Fatalf("failing run: %d", code)
	}
	if got := names(t, dir); !slices.Equal(got, []string{"sitemap.xml", "sitemap1.xml", "sitemap2.xml"}) {
		t.Errorf("after failure: %v", got)
	}
	if readSitemap(t, filepath.Join(dir, "sitemap2.xml")) != before {
		t.Error("live file changed")
	}
	if got := names(t, filepath.Dir(dir)); !slices.Equal(got, []string{"sitemaps"}) {
		t.Errorf("left behind next to dir: %v", got)
	}
}

// A Loc with credentials is refused; a fragment is dropped (the same page).
func TestSitemapOddLocs(t *testing.T) {
	s, dir := sitemapSite(t)
	if code, body := runSitemap(t, s, "n=3&odd"); code != 200 || body != "files=1 urls=2 skipped=1" {
		t.Fatalf("%d %s", code, body)
	}
	raw := readSitemap(t, filepath.Join(dir, "sitemap1.xml"))
	if strings.Contains(raw, "pw@") || strings.Contains(raw, "#top") || !strings.Contains(raw, "<loc>https://site.example/page</loc>") {
		t.Errorf("%s", raw)
	}
}

// A sitemap dir that is a symlink stages beside the real directory, on its
// filesystem (beside the link, a rename across filesystems would fail).
func TestSitemapSymlinkedDir(t *testing.T) {
	root := t.TempDir()
	real := filepath.Join(root, "shared", "sitemaps")
	os.MkdirAll(real, 0o755)
	os.MkdirAll(filepath.Join(root, "app", "public"), 0o755)
	link := filepath.Join(root, "app", "public", "sitemaps")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	s := start(t, false, "SITEMAP_DIR="+link)
	done := make(chan string)
	go func() {
		_, body := runSitemap(t, s, "n=10&slow=30ms")
		done <- body
	}()
	stage := filepath.Join(root, "shared", ".sitemaps.sitemap-tmp")
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, err := os.Stat(stage); err == nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("no stage beside the real dir; beside the link: %v", names(t, filepath.Dir(link)))
		}
	}
	if body := <-done; body != "files=1 urls=10 skipped=0" {
		t.Errorf("%s", body)
	}
	if got := names(t, real); !slices.Equal(got, []string{"sitemap.xml", "sitemap1.xml"}) {
		t.Errorf("real dir: %v", got)
	}
}

// Once the new index is live, a leftover that cannot be removed does not make
// the run fail: the sitemap is published.
func TestSitemapLeftoverKept(t *testing.T) {
	s, dir := sitemapSite(t)
	os.MkdirAll(filepath.Join(dir, "sitemap9.xml", "x"), 0o755) // a non-empty directory: Remove fails
	if code, body := runSitemap(t, s, "n=3"); code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	if got := names(t, dir); !slices.Equal(got, []string{"sitemap.xml", "sitemap1.xml", "sitemap9.xml"}) {
		t.Errorf("%v", got)
	}
}

// A second run while one writes is refused, and runs again once it ends.
func TestSitemapLocked(t *testing.T) {
	s, dir := sitemapSite(t)
	done := make(chan string)
	go func() {
		_, body := runSitemap(t, s, "n=10&slow=50ms")
		done <- body
	}()
	stage := filepath.Join(filepath.Dir(dir), ".sitemaps.sitemap-tmp") // there while a run writes
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, err := os.Stat(stage); err == nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatal("the first run never started")
		}
	}
	if code, body := runSitemap(t, s, "n=1"); code != 409 {
		t.Errorf("concurrent run: %d %s, want 409", code, body)
	}
	if body := <-done; body != "files=1 urls=10 skipped=0" {
		t.Errorf("first run: %s", body)
	}
	if code, body := runSitemap(t, s, "n=1"); code != 200 {
		t.Errorf("after: %d %s", code, body)
	}
}
