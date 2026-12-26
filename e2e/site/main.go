// Command site is a small web site built only from gokit packages, run by the
// e2e tests as a real process. It is configured by environment variables:
//
//	ADDR             listen address (default 127.0.0.1:0; the address in use is logged)
//	LOG_LEVEL        logging level (default info)
//	TRUSTED_PROXIES  comma-separated proxies for clientip.New (default: clientip.From)
//	WORKER_FAIL_MS   the worker fails by itself after this many milliseconds
//	WORKER_STUCK     "1": the worker never finishes closing
//	VIEW_BROKEN      a file of badtemplates/ to parse as well: bad.html has a
//	                 syntax error, feed.xml is not HTML
//	ASSETS_BROKEN    "1": serve badassets/, which has a JS syntax error
//	STATIC_DIR       serve this directory from disk instead of static/
//
// Routes:
//
//	GET /ip       the client IP as clientip sees it
//	GET /slow?ms= answers "ok" after ms milliseconds
//	GET /log      logs one info and one error record
//	GET /panic    panics
//	GET /partial-panic  sends part of a response, then panics
//	GET /stream?ms=     sends "first", flushes, waits ms milliseconds, sends "second"
//	GET /version  buildinfo.Commit and buildinfo.Version
//	GET /view/{page}?name=&nocache=1&cache=1&cookie=1  a page of templates/pages: layout executed, [[ ]]; 404 if none
//	GET /main/{page}?name=            a page of templates/main: pages call base.html, {{ }}
//	GET /static/...                   static/ with its .js and .css minified
//
// Every route goes through middleware RequestID, AccessLog(info) and
// Recoverer.
package main

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Genesic/gokit/app"
	"github.com/Genesic/gokit/assets"
	"github.com/Genesic/gokit/buildinfo"
	"github.com/Genesic/gokit/clientip"
	"github.com/Genesic/gokit/httpserver"
	"github.com/Genesic/gokit/logging"
	"github.com/Genesic/gokit/middleware"
	"github.com/Genesic/gokit/view"
)

//go:embed templates badtemplates
var templateFS embed.FS

//go:embed static badassets
var staticFS embed.FS

// newStatic minifies static/ from the embedded files, or STATIC_DIR from disk;
// ASSETS_BROKEN=1 takes badassets/ instead, which has a JS syntax error.
func newStatic() (fs.FS, error) {
	if d := os.Getenv("STATIC_DIR"); d != "" {
		return assets.Minify(os.DirFS(d))
	}
	dir := "static"
	if os.Getenv("ASSETS_BROKEN") == "1" {
		dir = "badassets"
	}
	sub, err := fs.Sub(staticFS, dir)
	if err != nil {
		return nil, err
	}
	return assets.Minify(sub)
}

// views are the two template layouts the site serves.
type views struct {
	pages *view.View // layout executed, [[ ]] delimiters
	main  *view.View // pages call base.html, {{ }}
}

func newViews() (views, error) {
	pages, err := view.New(templateFS, view.Options{
		Shared: []string{"templates/layout.html", "templates/partials/*.html"},
		Pages:  []string{"templates/pages/*.html"},
		Layout: "layout.html",
		Delims: [2]string{"[[", "]]"},
		Funcs:  template.FuncMap{"fail": func() (string, error) { return "", errors.New("template failed") }},
	})
	if err != nil {
		return views{}, err
	}
	main, err := view.New(templateFS, view.Options{
		Shared: []string{"templates/main/base.html"},
		Pages:  []string{"templates/main/*.html", "templates/main/*/*.html"},
	})
	if err != nil {
		return views{}, err
	}
	if f := os.Getenv("VIEW_BROKEN"); f != "" {
		if _, err := view.New(templateFS, view.Options{Pages: []string{"badtemplates/" + f}, Delims: [2]string{"[[", "]]"}}); err != nil {
			return views{}, err
		}
	}
	return views{pages: pages, main: main}, nil
}

func main() {
	log, err := logging.New(os.Getenv("LOG_LEVEL"))
	if err != nil {
		logging.Fatal(slog.Default(), "log level", "err", err)
	}
	log = logging.Named(log, "site")
	slog.SetDefault(log)
	ctx := logging.WithContext(context.Background(), log)
	log.Info("build", "commit", buildinfo.Commit(), "version", buildinfo.Version())

	vs, err := newViews()
	if err != nil {
		logging.Fatal(log, "views", "err", err)
	}
	static, err := newStatic()
	if err != nil {
		logging.Fatal(log, "assets", "err", err)
	}

	ipOf := clientip.From
	if s := os.Getenv("TRUSTED_PROXIES"); s != "" {
		res, err := clientip.New(strings.Split(s, ",")...)
		if err != nil {
			logging.Fatal(log, "trusted proxies", "err", err)
		}
		ipOf = res.From
	}

	w := &worker{stop: make(chan struct{}), stuck: os.Getenv("WORKER_STUCK") == "1"}
	if ms, err := strconv.Atoi(os.Getenv("WORKER_FAIL_MS")); err == nil {
		w.failAfter = time.Duration(ms) * time.Millisecond
	}

	addr := os.Getenv("ADDR")
	if addr == "" {
		addr = "127.0.0.1:0"
	}
	h := middleware.Chain(routes(ipOf, vs, static), middleware.RequestID, middleware.AccessLog(slog.LevelInfo, ipOf), middleware.Recoverer(nil))
	err = app.Run(ctx,
		func(ctx context.Context) error { return httpserver.ListenAndServe(ctx, addr, h) },
		app.WithClose(w.run, w.close),
	)
	if err != nil {
		logging.Fatal(log, "app failed", "err", err)
	}
	log.Info("app stopped")
}

func routes(ipOf func(*http.Request) string, vs views, static fs.FS) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))
	type pageData struct{ Name string }
	mux.HandleFunc("GET /view/{page}", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if !vs.pages.Has(r.PathValue("page")) {
			http.NotFound(w, r)
			return
		}
		if q.Get("nocache") == "1" {
			w.Header().Set("Cache-Control", "no-store")
		}
		if q.Get("cache") == "1" {
			w.Header().Set("Cache-Control", "public, max-age=86400")
		}
		if q.Get("cookie") == "1" {
			http.SetCookie(w, &http.Cookie{Name: "seen", Value: "1"})
		}
		vs.pages.Render(w, r, http.StatusOK, r.PathValue("page"), pageData{Name: q.Get("name")})
	})
	mux.HandleFunc("GET /main/{page}", func(w http.ResponseWriter, r *http.Request) {
		vs.main.Render(w, r, http.StatusOK, r.PathValue("page"), pageData{Name: r.URL.Query().Get("name")})
	})
	mux.HandleFunc("GET /ip", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, ipOf(r))
	})
	mux.HandleFunc("GET /slow", func(w http.ResponseWriter, r *http.Request) {
		ms, _ := strconv.Atoi(r.URL.Query().Get("ms"))
		time.Sleep(time.Duration(ms) * time.Millisecond)
		fmt.Fprint(w, "ok")
	})
	mux.HandleFunc("GET /log", func(w http.ResponseWriter, r *http.Request) {
		l := logging.Named(logging.FromContext(r.Context()), "handler")
		l.Info("hello", "path", r.URL.Path)
		l.Error("oops", "err", "boom")
		fmt.Fprint(w, "ok")
	})
	mux.HandleFunc("GET /panic", func(w http.ResponseWriter, r *http.Request) {
		panic("boom")
	})
	mux.HandleFunc("GET /partial-panic", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "partial")
		w.(http.Flusher).Flush() // the client has the status and the start of the body
		panic("late")
	})
	mux.HandleFunc("GET /stream", func(w http.ResponseWriter, r *http.Request) {
		f, ok := w.(http.Flusher) // the type assertion streaming code makes
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}
		fmt.Fprint(w, "first\n")
		f.Flush()
		ms, _ := strconv.Atoi(r.URL.Query().Get("ms"))
		time.Sleep(time.Duration(ms) * time.Millisecond)
		fmt.Fprint(w, "second\n")
	})
	mux.HandleFunc("GET /version", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s %s", buildinfo.Commit(), buildinfo.Version())
	})
	return mux
}

// worker stands for a Process/Close style part such as reurl's counter.
type worker struct {
	stop      chan struct{}
	failAfter time.Duration
	stuck     bool
}

func (w *worker) run(ctx context.Context) error {
	var fail <-chan time.Time
	if w.failAfter > 0 {
		fail = time.After(w.failAfter)
	}
	select {
	case <-w.stop:
		return nil
	case <-fail:
		return errors.New("worker failed")
	}
}

func (w *worker) close(ctx context.Context) error {
	logging.FromContext(ctx).Info("worker closing")
	if w.stuck {
		time.Sleep(time.Hour)
	}
	close(w.stop)
	logging.FromContext(ctx).Info("worker closed")
	return nil
}
