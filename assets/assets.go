// Package assets minifies a site's own JavaScript and CSS files
// (github.com/tdewolff/minify) and serves static files. Minified JS is about
// half the size, and a fifth smaller even after gzip, as local names are
// shortened.
//
// Sites that serve their assets from Go call Minify once at startup:
//
//	min, err := assets.Minify(embedded)
//	static, err := assets.Handler(min, assets.Options{})
//	mux.Handle("GET /static/", http.StripPrefix("/static", static))
//
// Sites whose assets nginx serves run cmd/minify before deploying, which
// writes a copy of a directory through Minify.
//
// Files named *.min.js or *.min.css are taken as already minified. There are
// no source maps: browser errors name the minified code. Symlinked directories
// are not followed.
package assets

import (
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"path"
	"strings"

	"github.com/tdewolff/minify/v2"
	"github.com/tdewolff/minify/v2/css"
	"github.com/tdewolff/minify/v2/js"
)

// minifier may write ES2015 syntax (such as const and arrow functions) but
// nothing newer; the sites' own JS already uses ES2015.
var minifier = func() *minify.M {
	m := minify.New()
	m.Add("js", &js.Minifier{Version: 2015})
	m.AddFunc("css", css.Minify)
	return m
}()

// kind returns "js" or "css" for a file Minify minifies, or "".
func kind(name string) string {
	base := strings.ToLower(path.Base(name))
	for _, kind := range []string{"js", "css"} {
		if strings.HasSuffix(base, "."+kind) && !strings.HasSuffix(base, ".min."+kind) {
			return kind
		}
	}
	return ""
}

// Minify returns fsys with every .js and .css file minified; other files are
// served from fsys as they are. All files are minified now, so a syntax error
// stops the program at startup, naming the file (CSS is checked first: see
// checkCSS).
func Minify(fsys fs.FS) (fs.FS, error) {
	min := map[string]*file{}
	err := fs.WalkDir(fsys, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		k := kind(name)
		if k == "" {
			return nil
		}
		src, err := fs.ReadFile(fsys, name)
		if err != nil {
			return err
		}
		if k == "css" {
			if err := checkCSS(src); err != nil {
				return fmt.Errorf("assets: minify %s: %w", name, err)
			}
		}
		out, err := minifier.Bytes(k, src)
		if err != nil {
			return fmt.Errorf("assets: minify %s: %w", name, err)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		min[name] = &file{FileInfo: info, data: bytes.Clone(out)} // out's capacity is the source size
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &minFS{fsys: fsys, min: min}, nil
}

// minFS serves the minified files from memory and everything else from fsys.
type minFS struct {
	fsys fs.FS
	min  map[string]*file
}

func (m *minFS) Open(name string) (fs.File, error) {
	if f, ok := m.min[name]; ok {
		return &openFile{file: f, Reader: bytes.NewReader(f.data)}, nil
	}
	f, err := m.fsys.Open(name)
	if err != nil {
		return nil, err
	}
	// Only directories are wrapped: os.DirFS files implement ReadDir too, and
	// the wrapper would hide their Seek.
	if d, ok := f.(fs.ReadDirFile); ok {
		if info, err := f.Stat(); err == nil && info.IsDir() {
			return &dir{ReadDirFile: d, fs: m, name: name}, nil
		}
	}
	return f, nil
}

// dir lists a directory of fsys, with the minified files' sizes.
type dir struct {
	fs.ReadDirFile
	fs   *minFS
	name string
}

func (d *dir) ReadDir(n int) ([]fs.DirEntry, error) {
	entries, err := d.ReadDirFile.ReadDir(n)
	for i, e := range entries {
		if f, ok := d.fs.min[path.Join(d.name, e.Name())]; ok {
			entries[i] = fs.FileInfoToDirEntry(f)
		}
	}
	return entries, err
}

// file is a minified file: the source's FileInfo with the minified size.
type file struct {
	fs.FileInfo
	data []byte
}

func (f *file) Size() int64 { return int64(len(f.data)) }

// openFile reads a file; Seek and ReadAt let http.FileServer serve ranges.
type openFile struct {
	*file
	*bytes.Reader
}

func (f *openFile) Stat() (fs.FileInfo, error) { return f.file, nil }
func (f *openFile) Size() int64                { return f.file.Size() }
func (f *openFile) Close() error               { return nil }

var (
	_ fs.ReadDirFile = (*dir)(nil)
	_ io.Seeker      = (*openFile)(nil)
	_ io.ReaderAt    = (*openFile)(nil)
)
