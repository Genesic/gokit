// Package view renders HTML pages from templates in an fs.FS (usually an
// embed.FS): shared files (a layout, partials) plus one file per page.
//
// Each page is its own template set: the shared files are parsed once, and
// every page gets a clone of them plus its own file, so pages can define the
// same blocks ("content", "scripts") without clashing. Two ways of using a
// layout both work:
//
//   - the layout is executed and pages fill its blocks: set Options.Layout to
//     the layout's template name;
//   - the page file is executed and calls the layout itself, e.g. with
//     {{template "base.html" .}} at its end: leave Options.Layout empty. Pages
//     that call no layout are rendered on their own.
package view

import (
	"bytes"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"net/http"
	"path"
	"strings"

	"github.com/Genesic/gokit/buildinfo"
	"github.com/Genesic/gokit/logging"
)

// Options says which files make up the pages and how to parse them.
type Options struct {
	// Shared are glob patterns (fs.Glob) of the files every page gets: the
	// layout and partials. Each pattern must match a file.
	Shared []string
	// Pages are glob patterns of the page files, which must be .html or .htm
	// (html/template is for HTML only). Each pattern must match a
	// file; files also matched by Shared are not pages. A page is named by
	// its file name without the extension ("pages/user/signin.html" is
	// "signin"), so two pages cannot share a file name.
	Pages []string
	// Layout is the template executed for every page. Empty means the page
	// file itself (its file name, as html/template names it).
	Layout string
	// Delims are the action delimiters, e.g. {"[[", "]]"} to leave {{ }} to
	// Vue. Zero means Go's {{ }}.
	Delims [2]string
	// Funcs are added to the templates and may replace the built-in asset.
	Funcs template.FuncMap
}

// View holds the parsed pages. It is safe for concurrent use.
type View struct {
	pages  map[string]*template.Template // each named after its page file
	layout string                        // executed instead of the page file, if set
}

// builtins are the functions every template has.
//
// asset returns path with ?v=buildinfo.Version() added, so a release gets new
// URLs for its JS and CSS and browsers may cache them for long.
var builtins = template.FuncMap{
	"asset": func(p string) string {
		sep := "?"
		if strings.Contains(p, "?") {
			sep = "&"
		}
		return p + sep + "v=" + buildinfo.Version()
	},
}

// New parses the templates. Any error names the file, so a broken template
// stops the program at startup instead of failing a page later.
func New(fsys fs.FS, o Options) (*View, error) {
	left, right := o.Delims[0], o.Delims[1]
	if left == "" || right == "" {
		left, right = "{{", "}}"
	}
	read := func(name string) (string, error) {
		if !isHTML(name) {
			return "", fmt.Errorf("view: %s: not an .html or .htm file; html/template escapes other formats (use text/template for XML)", name)
		}
		b, err := fs.ReadFile(fsys, name)
		return string(b), err
	}

	shared, err := glob(fsys, o.Shared)
	if err != nil {
		return nil, err
	}
	base := template.New("").Delims(left, right).Funcs(builtins).Funcs(o.Funcs)
	isShared := map[string]bool{}
	for _, name := range shared {
		isShared[name] = true
		if base.Lookup(path.Base(name)) != nil {
			return nil, fmt.Errorf("view: two shared files are named %s", path.Base(name))
		}
		src, err := read(name)
		if err != nil {
			return nil, err
		}
		if _, err := base.New(path.Base(name)).Parse(src); err != nil {
			return nil, fmt.Errorf("view: %s: %w", name, err)
		}
	}

	files, err := glob(fsys, o.Pages)
	if err != nil {
		return nil, err
	}
	v := &View{pages: map[string]*template.Template{}, layout: o.Layout}
	for _, name := range files {
		if isShared[name] {
			continue
		}
		file := path.Base(name)
		pageName := strings.TrimSuffix(file, path.Ext(file))
		if _, dup := v.pages[pageName]; dup {
			return nil, fmt.Errorf("view: two pages are named %q (%s)", pageName, name)
		}
		src, err := read(name)
		if err != nil {
			return nil, err
		}
		clone, err := base.Clone()
		if err != nil {
			return nil, err
		}
		t, err := clone.New(file).Parse(src)
		if err != nil {
			return nil, fmt.Errorf("view: %s: %w", name, err)
		}
		if o.Layout != "" && t.Lookup(o.Layout) == nil {
			return nil, fmt.Errorf("view: %s: no template %q (Layout)", name, o.Layout)
		}
		v.pages[pageName] = t
	}
	if len(v.pages) == 0 {
		return nil, errors.New("view: no pages")
	}
	return v, nil
}

// glob expands the patterns; each must match at least one file.
func glob(fsys fs.FS, patterns []string) ([]string, error) {
	var out []string
	for _, p := range patterns {
		m, err := fs.Glob(fsys, p)
		if err != nil {
			return nil, fmt.Errorf("view: pattern %q: %w", p, err)
		}
		if len(m) == 0 {
			return nil, fmt.Errorf("view: pattern %q matches no file", p)
		}
		out = append(out, m...)
	}
	return out, nil
}

// Has reports whether there is a page called name. Check it first when the
// name comes from the URL, so unknown names get a 404, not a logged 500.
func (v *View) Has(name string) bool {
	_, ok := v.pages[name]
	return ok
}

// Execute executes the page with data into w and returns the error, if any,
// without logging it or touching a response. A template that fails halfway
// has already written part of the page to w, so a site that wants its own
// error page executes into a buffer and sends the buffer only on success.
// Render does this for sites that are fine with a plain 500.
func (v *View) Execute(w io.Writer, name string, data any) error {
	t, ok := v.pages[name]
	switch {
	case !ok:
		return fmt.Errorf("view: unknown page %q", name)
	case v.layout != "":
		return t.ExecuteTemplate(w, v.layout, data)
	default:
		return t.Execute(w, data)
	}
}

// Render executes the page with data into a buffer, then writes it with
// status, so a template error never sends half a page: it logs the error
// (with the request's logger) and answers a plain 500 that is not cached and
// sets no cookie. Otherwise headers set before Render are kept, and
// Content-Type defaults to text/html. The error is returned for callers that
// want it; the response is already handled. For a site's own error page, use
// Execute.
func (v *View) Render(w http.ResponseWriter, r *http.Request, status int, name string, data any) error {
	var buf bytes.Buffer
	if err := v.Execute(&buf, name, data); err != nil {
		logging.FromContext(r.Context()).Error("render failed", "page", name, "err", err)
		h := w.Header()
		for _, k := range []string{"Set-Cookie", "ETag", "Last-Modified", "Expires"} {
			h.Del(k)
		}
		h.Set("Cache-Control", "no-store")
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return err
	}
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
	}
	w.WriteHeader(status)
	_, err := w.Write(buf.Bytes())
	return err
}

// isHTML reports whether the file is HTML, the only kind a View takes.
func isHTML(name string) bool {
	ext := strings.ToLower(path.Ext(name))
	return ext == ".html" || ext == ".htm"
}
