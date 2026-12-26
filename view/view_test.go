package view

import (
	"bytes"
	"context"
	"errors"
	"html/template"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/Genesic/gokit/logging"
)

func render(t *testing.T, v *View, name string, data any) (*httptest.ResponseRecorder, string, error) {
	t.Helper()
	rec := httptest.NewRecorder()
	logs, err := renderTo(rec, v, http.StatusOK, name, data)
	return rec, logs, err
}

// renderTo renders into rec with a logger in the request; it returns the logs.
func renderTo(rec *httptest.ResponseRecorder, v *View, status int, name string, data any) (string, error) {
	var logs bytes.Buffer
	log := logging.NewWithWriters(slog.LevelInfo, &logs, &logs)
	r := httptest.NewRequest("GET", "/", nil).WithContext(logging.WithContext(context.Background(), log))
	err := v.Render(rec, r, status, name, data)
	return logs.String(), err
}

func TestLayoutExecuted(t *testing.T) {
	fsys := fstest.MapFS{
		"layout.html":       {Data: []byte(`[[define "layout"]]<title>[[block "title" .]]def[[end]]</title>[[template "nav" .]][[template "content" .]][[end]]`)},
		"partials/nav.html": {Data: []byte(`[[define "nav"]]<nav></nav>[[end]]`)},
		"pages/home.html":   {Data: []byte(`[[define "title"]]Home[[end]][[define "content"]]<p>[[.]] {{ vue }}</p>[[end]]`)},
		"pages/about.html":  {Data: []byte(`[[define "content"]]<p>about</p>[[end]]`)},
	}
	v, err := New(fsys, Options{Shared: []string{"layout.html", "partials/*.html"}, Pages: []string{"pages/*.html"}, Layout: "layout", Delims: [2]string{"[[", "]]"}})
	if err != nil {
		t.Fatal(err)
	}
	rec, _, err := render(t, v, "home", "<b>")
	if err != nil {
		t.Fatal(err)
	}
	if got := rec.Body.String(); got != `<title>Home</title><nav></nav><p>&lt;b&gt; {{ vue }}</p>` {
		t.Errorf("home = %q", got)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Errorf("Content-Type = %q", ct)
	}
	// Pages do not see each other's blocks.
	rec, _, _ = render(t, v, "about", nil)
	if got := rec.Body.String(); got != `<title>def</title><nav></nav><p>about</p>` {
		t.Errorf("about = %q", got)
	}
}

func TestPageCallsLayout(t *testing.T) {
	fsys := fstest.MapFS{
		"main/base.html":         {Data: []byte(`<main>{{block "content" .}}{{end}}</main>`)},
		"main/user/profile.html": {Data: []byte(`{{define "content"}}<p>{{.}}</p>{{end}}{{template "base.html" .}}`)},
		"main/user/signin.html":  {Data: []byte(`<form></form>`)},
	}
	v, err := New(fsys, Options{Shared: []string{"main/base.html"}, Pages: []string{"main/*.html", "main/*/*.html"}})
	if err != nil {
		t.Fatal(err)
	}
	if rec, _, _ := render(t, v, "profile", "x"); rec.Body.String() != "<main><p>x</p></main>" {
		t.Errorf("profile = %q", rec.Body.String())
	}
	if rec, _, _ := render(t, v, "signin", nil); rec.Body.String() != "<form></form>" {
		t.Errorf("signin = %q", rec.Body.String())
	}
	// main/base.html matches Pages too, but a shared file is not a page.
	if _, ok := v.pages["base"]; ok {
		t.Error("shared base.html became a page")
	}
}

func TestRenderErrors(t *testing.T) {
	fsys := fstest.MapFS{"p/ok.html": {Data: []byte(`<p>before</p>{{fail}}`)}}
	v, err := New(fsys, Options{Pages: []string{"p/*.html"}, Funcs: template.FuncMap{
		"fail": func() (string, error) { return "", errors.New("boom") },
	}})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ok", "missing"} {
		rec, logs, err := render(t, v, name, nil)
		if err == nil || rec.Code != http.StatusInternalServerError {
			t.Errorf("%s: code %d err %v", name, rec.Code, err)
		}
		if strings.Contains(rec.Body.String(), "before") {
			t.Errorf("%s: half a page was sent: %q", name, rec.Body.String())
		}
		if !strings.Contains(logs, `"msg":"render failed"`) || !strings.Contains(logs, `"page":"`+name+`"`) {
			t.Errorf("%s: logs = %s", name, logs)
		}
	}
}

func TestRenderKeepsHeaders(t *testing.T) {
	v, err := New(fstest.MapFS{"a.html": {Data: []byte(`<x/>`)}}, Options{Pages: []string{"*.html"}})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	rec.Header().Set("Content-Type", "application/xml")
	rec.Header().Set("Cache-Control", "no-store")
	if _, err := renderTo(rec, v, http.StatusTeapot, "a", nil); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusTeapot || rec.Header().Get("Content-Type") != "application/xml" || rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("code %d headers %v", rec.Code, rec.Header())
	}
}

func TestAsset(t *testing.T) {
	v, err := New(fstest.MapFS{"a.html": {Data: []byte(`{{asset "/a.js"}} {{asset "/b.css?x=1"}}`)}}, Options{Pages: []string{"*.html"}})
	if err != nil {
		t.Fatal(err)
	}
	rec, _, _ := render(t, v, "a", nil)
	got := rec.Body.String()
	if !strings.HasPrefix(got, "/a.js?v=dev-") || !strings.Contains(got, " /b.css?x=1&amp;v=dev-") {
		t.Errorf("asset = %q", got)
	}

	// A site's Funcs replace the built-in.
	v, err = New(fstest.MapFS{"a.html": {Data: []byte(`{{asset "a.js"}}`)}}, Options{Pages: []string{"*.html"},
		Funcs: template.FuncMap{"asset": func(p string) string { return "/asset/sha/" + p }}})
	if err != nil {
		t.Fatal(err)
	}
	if rec, _, _ := render(t, v, "a", nil); rec.Body.String() != "/asset/sha/a.js" {
		t.Errorf("replaced asset = %q", rec.Body.String())
	}
}

func TestNewErrors(t *testing.T) {
	good := fstest.MapFS{
		"layout.html": {Data: []byte(`{{template "content" .}}`)},
		"a/home.html": {Data: []byte(`{{define "content"}}x{{end}}`)},
		"b/home.html": {Data: []byte(`y`)},
		"bad.html":    {Data: []byte(`{{if}}`)},
	}
	tests := []struct {
		name string
		o    Options
		want string
	}{
		{"pattern matches nothing", Options{Pages: []string{"nope/*.html"}}, `"nope/*.html" matches no file`},
		{"shared pattern matches nothing", Options{Shared: []string{"x.html"}, Pages: []string{"a/*.html"}}, `"x.html" matches no file`},
		{"bad pattern", Options{Pages: []string{"["}}, `pattern "["`},
		{"duplicate page", Options{Pages: []string{"a/*.html", "b/*.html"}}, `two pages are named "home"`},
		{"syntax error names the file", Options{Pages: []string{"bad.html"}}, "bad.html"},
		{"syntax error in a shared file", Options{Shared: []string{"bad.html"}, Pages: []string{"a/*.html"}}, "bad.html"},
		{"missing layout", Options{Pages: []string{"a/*.html"}, Layout: "layout"}, `no template "layout"`},
		{"no pages", Options{Shared: []string{"layout.html"}, Pages: []string{"layout.html"}}, "no pages"},
	}
	for _, tt := range tests {
		if _, err := New(good, tt.o); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: err = %v, want %q", tt.name, err, tt.want)
		}
	}
	dupShared := fstest.MapFS{"x/n.html": {Data: []byte(`a`)}, "y/n.html": {Data: []byte(`b`)}, "p.html": {Data: []byte(`p`)}}
	if _, err := New(dupShared, Options{Shared: []string{"x/*.html", "y/*.html"}, Pages: []string{"p.html"}}); err == nil {
		t.Error("two shared files with one name: want error")
	}
}

func TestHas(t *testing.T) {
	v, err := New(fstest.MapFS{"a.html": {Data: []byte(`a`)}}, Options{Pages: []string{"*.html"}})
	if err != nil {
		t.Fatal(err)
	}
	if !v.Has("a") || v.Has("b") {
		t.Errorf("Has(a) = %v, Has(b) = %v", v.Has("a"), v.Has("b"))
	}
}

func TestRenderErrorDropsCachingAndCookies(t *testing.T) {
	v, err := New(fstest.MapFS{"a.html": {Data: []byte(`{{fail}}`)}}, Options{Pages: []string{"*.html"},
		Funcs: template.FuncMap{"fail": func() (string, error) { return "", errors.New("boom") }}})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	for k, val := range map[string]string{"Cache-Control": "public, max-age=86400", "Set-Cookie": "a=b", "ETag": `"x"`, "Last-Modified": "Mon, 01 Jan 2024 00:00:00 GMT", "Expires": "Mon, 01 Jan 2099 00:00:00 GMT", "X-Keep": "1"} {
		rec.Header().Set(k, val)
	}
	renderTo(rec, v, http.StatusOK, "a", nil)
	h := rec.Header()
	if h.Get("Cache-Control") != "no-store" || h.Get("Set-Cookie") != "" || h.Get("ETag") != "" || h.Get("Last-Modified") != "" || h.Get("Expires") != "" || h.Get("X-Keep") != "1" {
		t.Errorf("headers = %v", h)
	}
}

func TestOnlyHTML(t *testing.T) {
	fsys := fstest.MapFS{"sitemap.xml": {Data: []byte("<urlset></urlset>")}, "a.HTM": {Data: []byte("<p>a</p>")}, "b.html": {Data: []byte("b")}}
	for _, o := range []Options{{Pages: []string{"*"}}, {Shared: []string{"sitemap.xml"}, Pages: []string{"b.html"}}} {
		if _, err := New(fsys, o); err == nil || !strings.Contains(err.Error(), "sitemap.xml: not an .html or .htm file") {
			t.Errorf("%+v: err = %v", o, err)
		}
	}
	v, err := New(fsys, Options{Pages: []string{"*.HTM"}})
	if err != nil {
		t.Fatal(err)
	}
	if rec, _, _ := render(t, v, "a", nil); rec.Body.String() != "<p>a</p>" {
		t.Errorf(".HTM page = %q", rec.Body.String())
	}
}
