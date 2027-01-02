// Command site is a small web site built only from gokit packages, run by the
// e2e tests as a real process. It is configured by the environment variables
// of config, loaded with envconfig from ./.env and ./.env_local (or ENV_PATH).
//
// Routes:
//
//	GET /ip       the client IP as clientip sees it
//	GET /listen-env  LISTEN_PID|LISTEN_FDS|LISTEN_FDNAMES as the site sees them after httpserver.Listen
//	GET /slow?ms= answers "ok" after ms milliseconds
//	GET /log      logs one info and one error record
//	GET /panic    panics
//	GET /busy?[expected=][&code=][&panic]  code (503) with Retry-After; expected: the status passed to middleware.Expected; panic: then panics
//	GET /partial-panic  sends part of a response, then panics
//	GET /stream?ms=     sends "first", flushes, waits ms milliseconds, sends "second"
//	GET /version  buildinfo.Commit and buildinfo.Version
//	GET /config   SITE_NAME and GREETING, one per line
//	GET /secret/{purpose}/seal?name=&ttl=  token of {name, expiry}; GET /secret/{purpose}/open/{tok}[?ptr]  name (403 invalid, 410 expired; ptr: into a **claim)
//	POST /password/hash (pw)  bcrypt hash (400 if too long); POST /password/check (hash, pw), /password/ishash (s)  true or false
//	POST /turnstile (token, action)  ok, 403 rejected, 503 siteverify unavailable; 404 without TURNSTILE_SECRET
//	POST /sitemap?n=&max=&gzip&foreign&odd&fail_at=&slow=  writes n URLs to SITEMAP_DIR; 409 while another run writes
//	GET /i18n/{key}?lang=[&name=]  code|html|name|text in the visitor's language (?lang, cookie lang, Accept-Language); /view/greet uses t
//	GET /hashid/encode/{id}  hashid of id (400 if negative); GET /hashid/{s}  the id s stands for (404 if invalid)
//	GET /framed   changes the X-Frame-Options SecurityHeaders set to SAMEORIGIN, in place
//	GET /cached   Headers sets "cache-control" (lower case), the handler sets Cache-Control
//	GET /api/ping "pong", through NoStore
//	GET /view/{page}?name=&nocache=1&cache=1&cookie=1  a page of templates/pages: layout executed, [[ ]]; 404 if none
//	GET /own/{page}?name=             a page of templates/pages through Execute; on error 500 with the site's own error page
//	GET /main/{page}?name=            a page of templates/main: pages call base.html, {{ }}
//	GET /static/...                   static/ with its .js and .css minified, through assets.Handler
//	GET /files/...                    the same, one route per name of Names; other paths get "our own 404"
//	GET /pg/...                       pgdb, only with DB_DSN (see withDB)
//
// Every route goes through middleware RequestID, AccessLog(info; WithQuery if
// ACCESS_QUERY is set), Recoverer and SecurityHeaders.
package main

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/Genesic/gokit/app"
	"github.com/Genesic/gokit/assets"
	"github.com/Genesic/gokit/buildinfo"
	"github.com/Genesic/gokit/clientip"
	"github.com/Genesic/gokit/envconfig"
	"github.com/Genesic/gokit/hashid"
	"github.com/Genesic/gokit/httpserver"
	"github.com/Genesic/gokit/i18n"
	"github.com/Genesic/gokit/logging"
	"github.com/Genesic/gokit/middleware"
	"github.com/Genesic/gokit/password"
	"github.com/Genesic/gokit/secret"
	"github.com/Genesic/gokit/sitemap"
	"github.com/Genesic/gokit/turnstile"
	"github.com/Genesic/gokit/view"
)

//go:embed templates badtemplates i18n badi18n
var templateFS embed.FS

//go:embed static badassets
var staticFS embed.FS

// newStatic minifies static/ from the embedded files, or STATIC_DIR from disk;
// ASSETS_BROKEN=1 takes badassets/ instead, which has a JS syntax error.
func newStatic(cfg config) (*assets.Files, error) {
	min, err := minifyStatic(cfg)
	if err != nil {
		return nil, err
	}
	return assets.Handler(min, assets.Options{CacheControl: cfg.StaticCache})
}

func minifyStatic(cfg config) (fs.FS, error) {
	if cfg.StaticDir != "" {
		return assets.Minify(os.DirFS(cfg.StaticDir))
	}
	dir := "static"
	if cfg.AssetsBroken {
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

func newCatalog(cfg config) (*i18n.Catalog, error) {
	dir := "i18n"
	if cfg.I18nBroken != "" {
		dir = "badi18n/" + cfg.I18nBroken
	}
	return i18n.Load(templateFS, dir,
		i18n.Lang{Code: "zh-Hant", Name: "繁體中文", Aliases: []string{"zh-TW", "zh", "tw"}},
		i18n.Lang{Code: "en", Name: "English"})
}

func newViews(cfg config, cat *i18n.Catalog) (views, error) {
	pages, err := view.New(templateFS, view.Options{
		Shared: []string{"templates/layout.html", "templates/partials/*.html"},
		Pages:  []string{"templates/pages/*.html"},
		Layout: "layout.html",
		Delims: [2]string{"[[", "]]"},
		Funcs:  template.FuncMap{"fail": func() (string, error) { return "", errors.New("template failed") }, "t": cat.T},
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
	if cfg.ViewBroken != "" {
		if _, err := view.New(templateFS, view.Options{Pages: []string{"badtemplates/" + cfg.ViewBroken}, Delims: [2]string{"[[", "]]"}}); err != nil {
			return views{}, err
		}
	}
	return views{pages: pages, main: main}, nil
}

// config is the site's environment.
type config struct {
	Addr           string   `env:"ADDR" envDefault:"127.0.0.1:0"` // the address in use is logged
	LogLevel       string   `env:"LOG_LEVEL"`
	TrustedProxies []string `env:"TRUSTED_PROXIES"`                  // for clientip.New; none: clientip.From
	WorkerFailMS   int      `env:"WORKER_FAIL_MS"`                   // the worker fails by itself after this long
	WorkerStuck    bool     `env:"WORKER_STUCK"`                     // the worker never finishes closing
	ViewBroken     string   `env:"VIEW_BROKEN"`                      // a file of badtemplates/ to parse too: bad.html has a syntax error, feed.xml is not HTML
	AssetsBroken   bool     `env:"ASSETS_BROKEN"`                    // serve badassets/, which has a JS syntax error
	StaticDir      string   `env:"STATIC_DIR"`                       // serve this directory from disk instead of static/
	StaticCache    string   `env:"STATIC_CACHE"`                     // assets.Options.CacheControl
	SiteName       string   `env:"SITE_NAME"`                        // shown by GET /config
	Greeting       string   `env:"GREETING"`                         // shown by GET /config
	HashSalt       string   `env:"HASH_SALT" envDefault:"gokit-e2e"` // for hashid.New
	Secret         string   `env:"SECRET_FILE,file"`                 // read from the file SECRET_FILE names

	Turnstile     turnstile.Config `envPrefix:"TURNSTILE_"`                                                                       // no TURNSTILE_SECRET: POST /turnstile is 404
	SiteverifyURL string           `env:"SITEVERIFY_URL"`                                                                         // the fake siteverify, put in Turnstile.Endpoint by code
	SitemapDir    string           `env:"SITEMAP_DIR"`                                                                            // where POST /sitemap writes
	I18nBroken    string           `env:"I18N_BROKEN"`                                                                            // load badi18n/<this> instead of i18n
	AccessQuery   []string         `env:"ACCESS_QUERY"`                                                                           // log the query, with the values of these parameters masked
	SealKey       string           `env:"SEAL_KEY" envDefault:"00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"` // for secret.New; made up
}

func main() {
	log := logging.Init()
	var cfg config
	if err := envconfig.Load(&cfg, ".env", ".env_local"); err != nil {
		logging.Fatal(log, "config", "err", err)
	}
	if err := logging.SetLevel(cfg.LogLevel); err != nil {
		logging.Fatal(log, "log level", "err", err)
	}
	log = logging.Named(log, "site")
	slog.SetDefault(log)
	ctx := logging.WithContext(context.Background(), log)
	log.Info("build", "commit", buildinfo.Commit(), "version", buildinfo.Version())

	cat, err := newCatalog(cfg)
	if err != nil {
		logging.Fatal(log, "i18n", "err", err)
	}
	vs, err := newViews(cfg, cat)
	if err != nil {
		logging.Fatal(log, "views", "err", err)
	}
	static, err := newStatic(cfg)
	if err != nil {
		logging.Fatal(log, "assets", "err", err)
	}
	ids := hashid.New(cfg.HashSalt)
	if _, err := secret.New(cfg.SealKey, "e2e"); err != nil {
		logging.Fatal(log, "secret", "err", err)
	}
	var tv *turnstile.Verifier
	if cfg.Turnstile.Secret != "" {
		if cfg.SiteverifyURL != "" {
			cfg.Turnstile.Endpoint = cfg.SiteverifyURL
		}
		tv, err = turnstile.New(cfg.Turnstile)
		if err != nil {
			logging.Fatal(log, "turnstile", "err", err)
		}
	}

	ipOf := clientip.From
	if len(cfg.TrustedProxies) > 0 {
		res, err := clientip.New(cfg.TrustedProxies...)
		if err != nil {
			logging.Fatal(log, "trusted proxies", "err", err)
		}
		ipOf = res.From
	}

	db := openDB(ctx, log)

	w := &worker{stop: make(chan struct{}), stuck: cfg.WorkerStuck, failAfter: time.Duration(cfg.WorkerFailMS) * time.Millisecond}

	var accessOpts []middleware.AccessOption
	if cfg.AccessQuery != nil {
		accessOpts = append(accessOpts, middleware.WithQuery(cfg.AccessQuery...))
	}
	h := middleware.Chain(withDB(routes(cfg, ipOf, vs, static, ids, tv, cat), db),
		middleware.RequestID, middleware.AccessLog(slog.LevelInfo, ipOf, accessOpts...), middleware.Recoverer(nil),
		middleware.SecurityHeaders)
	err = app.Run(ctx,
		func(ctx context.Context) error { return httpserver.ListenAndServe(ctx, cfg.Addr, h) },
		app.WithClose(w.run, w.close),
	)
	if err != nil {
		logging.Fatal(log, "app failed", "err", err)
	}
	log.Info("app stopped")
}

func routes(cfg config, ipOf func(*http.Request) string, vs views, static *assets.Files, ids *hashid.Codec, tv *turnstile.Verifier, cat *i18n.Catalog) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /static/", http.StripPrefix("/static", static))
	// /files/ is the same files with the site's own 404 page for the rest.
	files := http.StripPrefix("/files", static)
	for name := range static.Names() {
		mux.Handle("GET /files/"+name, files)
	}
	mux.HandleFunc("/files/", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "our own 404", http.StatusNotFound)
	})
	type pageData struct{ Name, Lang string }
	langOf := func(r *http.Request) string { // the path's, then the cookie's, then the browser's
		c, _ := r.Cookie("lang")
		var cookie string
		if c != nil {
			cookie = c.Value
		}
		return cat.Match(append([]string{r.URL.Query().Get("lang"), cookie}, i18n.AcceptLanguage(r.Header.Values("Accept-Language")...)...)...)
	}
	mux.HandleFunc("GET /i18n/{key}", func(w http.ResponseWriter, r *http.Request) {
		lang := langOf(r)
		l, _ := cat.Lang(lang)
		var text string
		var err error
		if r.URL.Query().Has("name") {
			text, err = cat.Format(lang, r.PathValue("key"), map[string]string{"name": r.URL.Query().Get("name")})
		} else {
			text, err = cat.T(lang, r.PathValue("key"))
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		fmt.Fprintf(w, "%s|%s|%s|%s", l.Code, l.HTML, l.Name, text)
	})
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
		vs.pages.Render(w, r, http.StatusOK, r.PathValue("page"), pageData{Name: q.Get("name"), Lang: langOf(r)})
	})
	// A site's own error page: Execute into a buffer, send it only on success.
	mux.HandleFunc("GET /own/{page}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		var buf bytes.Buffer
		if err := vs.pages.Execute(&buf, r.PathValue("page"), pageData{Name: r.URL.Query().Get("name"), Lang: langOf(r)}); err != nil {
			logging.FromContext(r.Context()).Error("own page failed", "err", err)
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, "<h1>our own error page</h1>")
			return
		}
		w.Write(buf.Bytes())
	})
	mux.HandleFunc("GET /main/{page}", func(w http.ResponseWriter, r *http.Request) {
		vs.main.Render(w, r, http.StatusOK, r.PathValue("page"), pageData{Name: r.URL.Query().Get("name")})
	})
	mux.HandleFunc("GET /ip", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, ipOf(r))
	})
	// Reports the file's size and whether it was stored on disk (over 1 KiB);
	// with ?panic it then panics.
	mux.HandleFunc("POST /upload", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 10); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f, hd, err := r.FormFile("file")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		defer f.Close()
		_, onDisk := f.(*os.File)
		fmt.Fprintf(w, "%d %t", hd.Size, onDisk)
		if r.URL.Query().Has("panic") { // after the response started: Recoverer aborts it
			w.(http.Flusher).Flush()
			panic("upload handler failed")
		}
	})
	// /recorded logs what a StatusRecorder saw the handler send: ?as= picks
	// the answer (a 418 with a body, nothing at all, or 103 then 201).
	mux.HandleFunc("GET /recorded", func(w http.ResponseWriter, r *http.Request) {
		rec := middleware.NewStatusRecorder(w)
		switch r.URL.Query().Get("as") {
		case "teapot":
			rec.WriteHeader(http.StatusTeapot)
			io.WriteString(rec, "short and stout")
		case "hints":
			rec.WriteHeader(http.StatusEarlyHints)
			rec.WriteHeader(http.StatusCreated)
		}
		logging.FromContext(r.Context()).Info("recorded", "status", rec.Status(), "written", rec.Written(), "bytes", rec.Bytes())
	})
	// /hijack takes the connection, as a websocket handshake does; ?panic then
	// panics, which Recoverer must not answer on the hijacked writer.
	mux.HandleFunc("GET /hijack", func(w http.ResponseWriter, r *http.Request) {
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer conn.Close()
		rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: e2e\r\n\r\n")
		rw.Flush()
		if r.URL.Query().Has("panic") {
			panic("after hijack")
		}
	})
	// net/http itself logs the second WriteHeader, through Server.ErrorLog.
	mux.HandleFunc("GET /twice", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.WriteHeader(http.StatusTeapot)
	})
	// /relay asks this site for /reqid, as a call to another service would.
	mux.HandleFunc("GET /reqid", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, middleware.RequestIDFrom(r.Context()))
	})
	relay := &http.Client{Transport: middleware.RequestIDTransport(nil)}
	mux.HandleFunc("GET /relay", func(w http.ResponseWriter, r *http.Request) {
		self := r.Context().Value(http.LocalAddrContextKey).(net.Addr) // not r.Host, which the client chooses
		req, err := http.NewRequestWithContext(r.Context(), "GET", "http://"+self.String()+"/reqid", nil)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		resp, err := relay.Do(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		io.Copy(w, resp.Body)
	})
	mux.HandleFunc("GET /listen-env", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, os.Getenv("LISTEN_PID")+"|"+os.Getenv("LISTEN_FDS")+"|"+os.Getenv("LISTEN_FDNAMES"))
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
	mux.HandleFunc("GET /busy", func(w http.ResponseWriter, r *http.Request) {
		if c, err := strconv.Atoi(r.URL.Query().Get("expected")); err == nil {
			middleware.Expected(r, c)
		}
		if r.URL.Query().Has("panic") {
			panic("after Expected")
		}
		w.Header().Set("Retry-After", "60")
		code, err := strconv.Atoi(r.URL.Query().Get("code"))
		if err != nil {
			code = http.StatusServiceUnavailable
		}
		http.Error(w, "busy", code)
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
	mux.HandleFunc("GET /framed", func(w http.ResponseWriter, r *http.Request) {
		w.Header()["X-Frame-Options"][0] = "SAMEORIGIN" // in place
		fmt.Fprint(w, "may be framed")
	})
	mux.Handle("GET /cached", middleware.Headers(http.Header{"cache-control": {"no-store"}})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "max-age=60")
	})))
	mux.Handle("GET /api/ping", middleware.NoStore(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "pong") })))
	type claim struct {
		Name string `json:"name"`
		secret.Expires
	}
	codec := func(r *http.Request) *secret.Codec {
		c, _ := secret.New(cfg.SealKey, r.PathValue("purpose")) // key checked at startup
		return c
	}
	mux.HandleFunc("GET /secret/{purpose}/seal", func(w http.ResponseWriter, r *http.Request) {
		ttl, err := time.ParseDuration(r.URL.Query().Get("ttl"))
		if err != nil {
			http.Error(w, "bad ttl", http.StatusBadRequest)
			return
		}
		v := claim{Name: r.URL.Query().Get("name")}
		v.ExpireIn(ttl)
		tok, err := codec(r).Seal(v)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		fmt.Fprint(w, tok)
	})
	mux.HandleFunc("GET /secret/{purpose}/open/{tok}", func(w http.ResponseWriter, r *http.Request) {
		var v claim
		err := codec(r).Open(r.PathValue("tok"), &v)
		if r.URL.Query().Has("ptr") { // into a **claim
			var p *claim
			err = codec(r).Open(r.PathValue("tok"), &p)
			if p != nil {
				v = *p
			}
		}
		switch {
		case errors.Is(err, secret.ErrExpired):
			http.Error(w, "expired", http.StatusGone)
		case err != nil:
			http.Error(w, "invalid", http.StatusForbidden)
		default:
			fmt.Fprint(w, v.Name)
		}
	})
	mux.HandleFunc("POST /password/hash", func(w http.ResponseWriter, r *http.Request) {
		h, err := password.Hash(r.PostFormValue("pw"))
		if errors.Is(err, password.ErrTooLong) {
			http.Error(w, "too long", http.StatusBadRequest)
			return
		} else if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		fmt.Fprint(w, h)
	})
	mux.HandleFunc("POST /password/check", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, password.Compare(r.PostFormValue("hash"), r.PostFormValue("pw")))
	})
	mux.HandleFunc("POST /turnstile", func(w http.ResponseWriter, r *http.Request) {
		if tv == nil {
			http.NotFound(w, r)
			return
		}
		err := tv.Verify(r.Context(), r.PostFormValue("token"), ipOf(r), r.PostFormValue("action"))
		w.Header().Set("Rejected", fmt.Sprint(errors.Is(err, turnstile.ErrRejected)))
		switch {
		case errors.Is(err, turnstile.ErrUnavailable):
			http.Error(w, "unavailable: "+err.Error(), http.StatusServiceUnavailable)
		case err != nil: // wraps ErrRejected
			http.Error(w, "rejected: "+err.Error(), http.StatusForbidden)
		default:
			fmt.Fprint(w, "ok")
		}
	})
	mux.HandleFunc("POST /sitemap", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		n, _ := strconv.Atoi(q.Get("n"))
		max, _ := strconv.Atoi(q.Get("max"))
		failAt, _ := strconv.Atoi(q.Get("fail_at"))
		slow, _ := time.ParseDuration(q.Get("slow"))
		sm, err := sitemap.Create(cfg.SitemapDir, sitemap.Options{
			Site: "https://site.example", Path: "/sitemaps/", Gzip: q.Has("gzip"), MaxURLs: max,
		})
		if errors.Is(err, sitemap.ErrLocked) {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		} else if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer sm.Abort()
		skipped := 0
		for i := 1; i <= n; i++ {
			if i == failAt { // the source fails midway
				http.Error(w, "source failed", http.StatusInternalServerError)
				return
			}
			u := sitemap.URL{Loc: fmt.Sprintf("/item/%d?a=1&b=<%d>&c=圖 x", i, i), ChangeFreq: "weekly", Priority: "0.8"}
			if i == 1 {
				u.LastMod = time.Date(2026, 1, 2, 3, 4, 5, 0, time.FixedZone("", 8*3600))
			}
			if q.Has("foreign") && i%10 == 0 {
				u.Loc = "https://other.example/item"
			}
			if q.Has("odd") && i == 2 {
				u.Loc = "https://user:pw@site.example/x" // credentials: refused
			}
			if q.Has("odd") && i == 3 {
				u.Loc = "/page#top" // the fragment is dropped
			}
			err := sm.Add(u)
			if errors.Is(err, sitemap.ErrInvalidURL) {
				skipped++
				continue
			} else if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			time.Sleep(slow)
		}
		files, err := sm.Close()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		fmt.Fprintf(w, "files=%d urls=%d skipped=%d", files, sm.Count(), skipped)
	})
	mux.HandleFunc("POST /password/ishash", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, password.IsHash(r.PostFormValue("s")))
	})
	mux.HandleFunc("GET /hashid/encode/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			http.Error(w, "bad id", http.StatusBadRequest)
			return
		}
		s, err := ids.Encode(id)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		fmt.Fprint(w, s)
	})
	mux.HandleFunc("GET /hashid/{s}", func(w http.ResponseWriter, r *http.Request) {
		id, err := ids.Decode(r.PathValue("s"))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, id)
	})
	mux.HandleFunc("GET /config", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s\n%s", cfg.SiteName, cfg.Greeting)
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
