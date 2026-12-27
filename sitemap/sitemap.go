// Package sitemap writes a site's sitemap: data files of at most 50,000 URLs
// and 50 MB each (sitemaps.org's limits), sitemap1.xml, sitemap2.xml... (or
// .xml.gz), and the index sitemap.xml listing them, for robots.txt.
//
// The files are written to a staging directory next to dir, .<base of
// dir>.sitemap-tmp in dir's parent, and moved in only
// when everything is written: data files first, then the index, then data
// files the new index no longer lists are removed (as far as possible). Each
// move is atomic, so a crawler never sees a partial file or an index naming a
// missing one, and a run that fails or is aborted before the moves leaves dir
// as it was. Two runs on one dir at once are refused (ErrLocked). Keep dir's
// parent out of the web root, or the web server serves the staging directory
// too: write to sitemaps/ and serve it at /sitemaps/, not public/sitemaps.
//
//	w, err := sitemap.Create("sitemaps", sitemap.Options{Site: "https://example.com", Path: "/sitemaps/", Gzip: true})
//	defer w.Abort() // after Close, does nothing
//	err = w.Add(sitemap.URL{Loc: "/search/0912345678", ChangeFreq: "weekly", Priority: "0.8"})
//	files, err := w.Close()
package sitemap

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	// ErrInvalidURL is returned by Add for a Loc that is not a URL on the
	// site. Nothing is written; the Writer can go on.
	ErrInvalidURL = errors.New("sitemap: invalid URL")
	// ErrLocked is returned by Create while another run writes to dir.
	ErrLocked = errors.New("sitemap: another run is writing")
)

// maxBytes is the most a data file holds uncompressed; a test lowers it.
var maxBytes int64 = 50 << 20

const (
	maxURLs = 50000

	urlsetHeader = `<?xml version="1.0" encoding="UTF-8"?>` + "\n" + `<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">` + "\n"
	urlsetFooter = "</urlset>\n"
	indexHeader  = `<?xml version="1.0" encoding="UTF-8"?>` + "\n" + `<sitemapindex xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">` + "\n"
	indexFooter  = "</sitemapindex>\n"
	indexName    = "sitemap.xml"
)

var dataName = regexp.MustCompile(`^sitemap([0-9]+)\.xml(\.gz)?$`)

// Options says where the files are served.
type Options struct {
	Site string // the site's origin, as "https://example.com"; Locs are on it
	Path string // the URL path dir is served at, as "/sitemaps/"; default "/"
	Gzip bool   // gzip the data files (the index stays plain)
	// MaxURLs per data file, at most (and by default) 50,000; for tests.
	MaxURLs int
}

// URL is one page. Empty fields are left out.
type URL struct {
	Loc        string // a path on the site, as "/a/b", or an absolute URL on it
	LastMod    time.Time
	ChangeFreq string // always, hourly, daily, weekly, monthly, yearly, never
	Priority   string // "0.0" to "1.0"
}

// Writer writes one sitemap. It is not safe for concurrent use.
type Writer struct {
	dir, stage string
	site, path *url.URL
	gzip       bool
	maxURLs    int
	unlock     func()

	f     *os.File
	gz    *gzip.Writer
	bw    *bufio.Writer
	buf   []byte // one entry, reused
	urls  int    // in the current file
	bytes int64  // in the current file, uncompressed
	total int
	index []byte // the <sitemap> entries
	err   error
	done  bool
}

// Create starts a sitemap for dir, made if missing.
func Create(dir string, o Options) (*Writer, error) {
	site, err := url.Parse(o.Site)
	if err != nil || site.Scheme == "" || site.Host == "" {
		return nil, fmt.Errorf("sitemap: Site %q is not an absolute URL", o.Site)
	}
	site.Path, site.RawQuery, site.Fragment = "/", "", ""
	path, err := site.Parse(cmp.Or(o.Path, "/"))
	if err != nil {
		return nil, fmt.Errorf("sitemap: Path: %w", err)
	}
	if !strings.HasSuffix(path.Path, "/") {
		path.Path += "/"
	}
	dir, err = filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	// the real directory, so the stage beside it is on its filesystem
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		return nil, err
	}
	unlock, err := lock(dir)
	if err != nil {
		return nil, err
	}
	// next to dir, so the moves stay on one filesystem; never served
	stage := filepath.Join(filepath.Dir(dir), "."+filepath.Base(dir)+".sitemap-tmp")
	if err := os.RemoveAll(stage); err == nil {
		err = os.Mkdir(stage, 0o755)
	}
	if err != nil {
		unlock()
		return nil, err
	}
	n := o.MaxURLs
	if n <= 0 || n > maxURLs {
		n = maxURLs
	}
	return &Writer{dir: dir, stage: stage, site: site, path: path, gzip: o.Gzip, maxURLs: n, unlock: unlock}, nil
}

// Count returns how many URLs were added.
func (w *Writer) Count() int { return w.total }

// Add writes u. It returns ErrInvalidURL for a Loc not on the site, and
// otherwise any error for good: the run is over, and Close returns it too.
func (w *Writer) Add(u URL) error {
	if w.err != nil {
		return w.err
	}
	if w.done {
		return errors.New("sitemap: Add after Close")
	}
	ref, err := url.Parse(u.Loc)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidURL, err)
	}
	loc := w.site.ResolveReference(ref)
	if loc.Scheme != w.site.Scheme || loc.Host != w.site.Host || loc.User != nil {
		return fmt.Errorf("%w: %s is not on %s", ErrInvalidURL, loc.Redacted(), w.site.Host)
	}
	loc.Fragment, loc.RawFragment = "", ""   // the same page
	loc.RawQuery = escapeQuery(loc.RawQuery) // url keeps the query as given
	w.buf = appendElement(w.buf[:0], "url", loc.String(), u.LastMod, u.ChangeFreq, u.Priority)
	entry := w.buf
	if w.f != nil && w.bytes+int64(len(entry)+len(urlsetFooter)) > maxBytes {
		if err := w.closeFile(); err != nil {
			return w.fail(err)
		}
	}
	if w.f == nil {
		if err := w.openFile(); err != nil {
			return w.fail(err)
		}
	}
	if _, err := w.bw.Write(entry); err != nil {
		return w.fail(err)
	}
	w.urls++
	w.total++
	w.bytes += int64(len(entry))
	if w.urls >= w.maxURLs {
		if err := w.closeFile(); err != nil {
			return w.fail(err)
		}
	}
	return nil
}

// Close finishes the files and moves them into dir. It returns how many data
// files the index lists. An error while writing leaves dir as it was; one
// while moving (rare: same filesystem) can leave some data files new under
// the old index, every file still whole.
func (w *Writer) Close() (int, error) {
	if w.err != nil || w.done {
		w.Abort()
		return 0, cmp.Or(w.err, errors.New("sitemap: Close twice"))
	}
	err := func() error {
		if w.f != nil {
			if err := w.closeFile(); err != nil {
				return err
			}
		}
		if err := w.writeIndex(); err != nil {
			return err
		}
		return w.publish()
	}()
	w.Abort()
	if err != nil {
		return 0, err
	}
	return w.files(), nil
}

// files returns how many data files are finished.
func (w *Writer) files() int { return bytes.Count(w.index, []byte("<sitemap>")) }

// Abort drops what was written, leaving dir as it was (or as Close left it),
// and ends the run.
func (w *Writer) Abort() {
	if w.done {
		return
	}
	w.done = true
	if w.f != nil {
		w.f.Close()
		w.f = nil
	}
	os.RemoveAll(w.stage)
	w.unlock()
}

func (w *Writer) fail(err error) error {
	if w.err == nil {
		w.err = err
	}
	return w.err
}

func (w *Writer) fileName(i int) string {
	name := "sitemap" + strconv.Itoa(i) + ".xml"
	if w.gzip {
		name += ".gz"
	}
	return name
}

func (w *Writer) openFile() error {
	f, err := os.Create(filepath.Join(w.stage, w.fileName(w.files()+1)))
	if err != nil {
		return err
	}
	w.f, w.urls, w.bytes = f, 0, int64(len(urlsetHeader))
	var out io.Writer = f
	if w.gzip {
		if w.gz == nil {
			w.gz = gzip.NewWriter(f)
		} else {
			w.gz.Reset(f)
		}
		out = w.gz
	}
	w.bw = bufio.NewWriterSize(out, 64<<10)
	_, err = w.bw.WriteString(urlsetHeader)
	return err
}

func (w *Writer) closeFile() error {
	f := w.f
	w.f = nil
	var gz *gzip.Writer
	if w.gzip {
		gz = w.gz
	}
	if err := finish(f, w.bw, gz, urlsetFooter); err != nil {
		return err
	}
	loc, _ := w.path.Parse(filepath.Base(f.Name()))
	w.index = appendElement(w.index, "sitemap", loc.String(), time.Now(), "", "")
	return nil
}

func (w *Writer) writeIndex() error {
	f, err := os.Create(filepath.Join(w.stage, indexName))
	if err != nil {
		return err
	}
	bw := bufio.NewWriter(f)
	bw.WriteString(indexHeader)
	bw.Write(w.index)
	return finish(f, bw, nil, indexFooter)
}

// finish writes footer, flushes bw and gz (if any) and syncs and closes f,
// returning the first error. Write errors stick in bw, so Flush reports them.
func finish(f *os.File, bw *bufio.Writer, gz *gzip.Writer, footer string) error {
	bw.WriteString(footer)
	err := bw.Flush()
	if err == nil && gz != nil {
		err = gz.Close()
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

func (w *Writer) publish() error {
	for i := range w.files() {
		name := w.fileName(i + 1)
		if err := os.Rename(filepath.Join(w.stage, name), filepath.Join(w.dir, name)); err != nil {
			return err
		}
	}
	if err := os.Rename(filepath.Join(w.stage, indexName), filepath.Join(w.dir, indexName)); err != nil {
		return err
	}
	// the new sitemap is live: leftovers it does not list are only clutter
	entries, _ := os.ReadDir(w.dir)
	for _, e := range entries {
		m := dataName.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		n, _ := strconv.Atoi(m[1])
		if n <= w.files() && (m[2] != "") == w.gzip {
			continue // listed
		}
		os.Remove(filepath.Join(w.dir, e.Name()))
	}
	return nil
}

// escapeQuery percent-encodes what a browser would in a query: controls,
// space, " # < > ' and all past ASCII.
func escapeQuery(q string) string {
	var b []byte
	for i := range len(q) {
		c := q[i]
		if c > ' ' && c < 0x7f && !strings.ContainsRune(`"#<>'`, rune(c)) {
			if b != nil {
				b = append(b, c)
			}
			continue
		}
		if b == nil {
			b = append(b, q[:i]...)
		}
		b = fmt.Appendf(b, "%%%02X", c)
	}
	if b == nil {
		return q
	}
	return string(b)
}

// appendElement appends <tag><loc>loc</loc>...</tag> to b, leaving out empty
// fields.
func appendElement(b []byte, tag, loc string, lastmod time.Time, changefreq, priority string) []byte {
	b = append(append(append(b, '<'), tag...), "><loc>"...)
	b = appendEscaped(b, loc)
	b = append(b, "</loc>"...)
	if !lastmod.IsZero() {
		b = lastmod.UTC().AppendFormat(append(b, "<lastmod>"...), time.RFC3339)
		b = append(b, "</lastmod>"...)
	}
	if changefreq != "" {
		b = append(appendEscaped(append(b, "<changefreq>"...), changefreq), "</changefreq>"...)
	}
	if priority != "" {
		b = append(appendEscaped(append(b, "<priority>"...), priority), "</priority>"...)
	}
	return append(append(append(b, "</"...), tag...), ">\n"...)
}

// appendEscaped appends s to b escaped for XML text; controls XML forbids
// become U+FFFD.
func appendEscaped(b []byte, s string) []byte {
	for i := range len(s) {
		switch c := s[i]; c {
		case '&':
			b = append(b, "&amp;"...)
		case '<':
			b = append(b, "&lt;"...)
		case '>':
			b = append(b, "&gt;"...)
		case '\t', '\n', '\r':
			b = append(b, c)
		default:
			if c < ' ' {
				b = append(b, "\uFFFD"...)
			} else {
				b = append(b, c)
			}
		}
	}
	return b
}
