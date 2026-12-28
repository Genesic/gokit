package assets

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"iter"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/Genesic/gokit/buildinfo"
)

// Options configure Handler.
type Options struct {
	// CacheControl is sent with every file; default "public, max-age=0", so
	// browsers revalidate and get a 304 while the ETag holds.
	CacheControl string
}

// versioned is sent instead when the URL's v is this release's
// buildinfo.Version(), as the view package's asset func writes: the bytes
// at that URL never change.
const versioned = "public, max-age=31536000, immutable"

// fileType is a Content-Type and whether gzip is worth trying on it.
type fileType struct {
	ctype string
	gzip  bool
}

// types are fixed rather than taken from mime.TypeByExtension, whose answer
// depends on the host's mime.types. Other files are sniffed, and gzipped if
// they sniff as text.
var types = map[string]fileType{
	".avif":        {"image/avif", false},
	".css":         {"text/css; charset=utf-8", true},
	".csv":         {"text/csv; charset=utf-8", true},
	".gif":         {"image/gif", false},
	".htm":         {"text/html; charset=utf-8", true},
	".html":        {"text/html; charset=utf-8", true},
	".ico":         {"image/x-icon", true},
	".jpeg":        {"image/jpeg", false},
	".jpg":         {"image/jpeg", false},
	".js":          {"text/javascript; charset=utf-8", true},
	".json":        {"application/json", true},
	".map":         {"application/json", true},
	".mjs":         {"text/javascript; charset=utf-8", true},
	".mp3":         {"audio/mpeg", false},
	".mp4":         {"video/mp4", false},
	".otf":         {"font/otf", true},
	".pdf":         {"application/pdf", false},
	".png":         {"image/png", false},
	".svg":         {"image/svg+xml", true},
	".ttf":         {"font/ttf", true},
	".txt":         {"text/plain; charset=utf-8", true},
	".wasm":        {"application/wasm", true},
	".webm":        {"video/webm", false},
	".webmanifest": {"application/manifest+json", true},
	".webp":        {"image/webp", false},
	".woff":        {"font/woff", false},
	".woff2":       {"font/woff2", false},
	".xml":         {"application/xml", true},
}

type served struct {
	ctype, etag string // etag is of body; the gzipped bytes add -gz
	body, gz    []byte // gz is nil when not worth sending
}

// Files is the handler Handler returns.
type Files struct {
	files map[string]served
	cache string
}

// Names yields the files served, in no order, as paths within fsys such as
// "css/site.css", each segment escaped as url.PathEscape does: a ServeMux
// pattern made from one matches that file alone, even one named "{id}" or
// "a%20b.txt". A site that answers other URLs with its own 404 page
// registers one route for each, for example
//
//	for name := range static.Names() {
//		mux.Handle("GET /"+name, static)
//	}
func (h *Files) Names() iter.Seq[string] {
	return func(yield func(string) bool) {
		for name := range h.files {
			segs := strings.Split(name, "/")
			for i, s := range segs {
				segs[i] = url.PathEscape(s)
			}
			if !yield(strings.Join(segs, "/")) {
				return
			}
		}
	}
}

// Handler serves every file of fsys (such as Minify's result) from memory,
// reading them all once. Mount it with http.StripPrefix, or at "GET /" for
// files at the root such as /favicon.ico.
//
// Each file gets a Content-Type, a strong ETag and Cache-Control. Text files
// are gzipped once, and sent so to clients that accept gzip when that is
// smaller. If-None-Match (304), Range, If-Range and HEAD are handled.
// Directories, symlinked ones included, and missing files are 404s.
func Handler(fsys fs.FS, opts Options) (*Files, error) {
	h := &Files{files: map[string]served{}, cache: opts.CacheControl}
	if h.cache == "" {
		h.cache = "public, max-age=0"
	}
	err := fs.WalkDir(fsys, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if d.Type()&fs.ModeSymlink != 0 {
			// WalkDir does not follow a symlinked directory: skip it, as Minify does
			if info, err := fs.Stat(fsys, name); err == nil && info.IsDir() {
				return nil
			}
		}
		body, err := fs.ReadFile(fsys, name)
		if err != nil {
			return err
		}
		t, ok := types[strings.ToLower(path.Ext(name))]
		if !ok {
			t.ctype = http.DetectContentType(body)
			t.gzip = strings.HasPrefix(t.ctype, "text/")
		}
		sum := sha256.Sum256(body)
		// strong, so that If-Range works; each encoding has its own
		f := served{ctype: t.ctype, etag: hex.EncodeToString(sum[:16]), body: body}
		if t.gzip {
			gz, err := gzipBytes(body)
			if err != nil {
				return err
			}
			if len(gz) < len(body) {
				f.gz = gz
			}
		}
		h.files[name] = f
		return nil
	})
	if err != nil {
		return nil, err
	}
	return h, nil
}

func gzipBytes(b []byte) ([]byte, error) {
	var buf bytes.Buffer
	w, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(b); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (h *Files) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f, ok := h.files[strings.TrimPrefix(r.URL.Path, "/")]
	if !ok {
		http.NotFound(w, r)
		return
	}
	r = joinLines(r)
	hd := w.Header()
	hd.Set("Content-Type", f.ctype)
	if r.URL.RawQuery != "" && r.URL.Query().Get("v") == buildinfo.Version() {
		hd.Set("Cache-Control", versioned)
	} else {
		hd.Set("Cache-Control", h.cache)
	}
	body, etag := f.body, `"`+f.etag+`"`
	if f.gz != nil {
		hd.Add("Vary", "Accept-Encoding")
		// a range counts bytes of the plain file
		if r.Header.Get("Range") == "" && acceptsGzip(strings.Join(r.Header.Values("Accept-Encoding"), ",")) {
			hd.Set("Content-Encoding", "gzip")
			body, etag = f.gz, `"`+f.etag+`-gz"`
			// ServeContent sends no Content-Length with a Content-Encoding
			w = lengthWriter{w, len(body)}
		}
	}
	hd.Set("ETag", etag)
	// a zero time sends no Last-Modified; ServeContent does 304, Range and HEAD
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
}

// conditionals may come as several lines, which mean the same as one line
// joined with ", " (RFC 9110); ServeContent reads only the first.
var conditionals = []string{"If-None-Match", "If-Match"}

// joinLines returns r, or a copy of it with each of conditionals on one line.
func joinLines(r *http.Request) *http.Request {
	copied := false
	for _, k := range conditionals {
		if v := r.Header.Values(k); len(v) > 1 {
			if !copied {
				r, copied = r.Clone(r.Context()), true
			}
			r.Header.Set(k, strings.Join(v, ", "))
		}
	}
	return r
}

// lengthWriter sets Content-Length on a 200, the one status that carries the
// whole body.
type lengthWriter struct {
	http.ResponseWriter
	n int
}

func (w lengthWriter) WriteHeader(code int) {
	if code == http.StatusOK {
		w.Header().Set("Content-Length", strconv.Itoa(w.n))
	}
	w.ResponseWriter.WriteHeader(code)
}

// acceptsGzip reports whether an Accept-Encoding header allows gzip. Names
// and q are case-insensitive, and x-gzip is gzip (RFC 9110).
func acceptsGzip(header string) bool {
	star := false
	for item := range strings.SplitSeq(strings.ToLower(header), ",") {
		name, params, _ := strings.Cut(item, ";")
		name = strings.TrimSpace(name)
		if name == "x-gzip" {
			name = "gzip"
		}
		if name != "gzip" && name != "*" {
			continue
		}
		ok := true
		if q, found := strings.CutPrefix(strings.TrimSpace(params), "q="); found {
			w, err := strconv.ParseFloat(q, 64)
			ok = err == nil && w > 0
		}
		if name == "gzip" {
			return ok
		}
		star = ok
	}
	return star
}
