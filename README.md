# gokit

Packages shared by the Genesic sites (reurl, whocall, imgus, babymap, renews, creditcards, youtils).

## envconfig

Fills a config struct from the environment, seeded from `.env` files. Tags are those of
[caarlos0/env](https://github.com/caarlos0/env) (`env`, `envDefault`, `required`, `notEmpty`, ...).

```go
type config struct {
	Addr     string `env:"ADDR" envDefault:"127.0.0.1:8080"`
	LogLevel string `env:"LOG_LEVEL"`
	DSN      string `env:"DSN,required"`
}
var cfg config
err := envconfig.Load(&cfg)                       // ./.env if present
err := envconfig.Load(&cfg, ".env", ".env_local") // host secrets first, dev defaults fill the rest
```

- Variables already set win over the files; an earlier file wins over a later one. Missing files are skipped,
  unreadable ones are an error. The files' variables stay set in the process.
- `$` is kept as it is: `$NAME` and `${NAME}` are not expanded (godotenv alone would turn `pa$S1word` into `paword`).
- In a value without quotes, the first `#` after a space or tab starts a comment: `LOG_LEVEL=info # see #12` is `info`,
  `LOG_LEVEL= # default` is empty, `X=abc#123` keeps its `#` (godotenv alone reads the first as `info # see`).
- `ENV_PATH=/path/site.env` loads that file instead, and it must exist.
- Errors name the file or field but never quote a line or a value (they may hold a password).

## secret and password

`secret` seals a value into a token only the key's holders can read or make (JSON, AES-GCM with a random nonce, hex).
The format is reurl's `secret.Encrypt`, so its tokens and stored sealed values open with the same key and purpose.

```go
c, err := secret.New(cfg.SecretKey, "session") // hex of 16, 24 or 32 random bytes; errors never show the key
type claims struct {
	UserID int64 `json:"id"`
	secret.Expires // optional, embedded: Open refuses the token after this (ErrExpired)
}
v := claims{UserID: 7}
v.ExpireIn(7 * 24 * time.Hour)
tok, err := c.Seal(v)
err = c.Open(tok, &v) // secret.ErrInvalid (forged, altered, other key or purpose) or secret.ErrExpired
```

The purpose is authenticated: a token sealed for "session" does not open as "reset", even with the same key.
For random tokens use the standard library's `crypto/rand.Text()`; to compare secrets, `crypto/subtle`.

`password` stores passwords as bcrypt hashes: `password.Hash(pw)` (`password.ErrTooLong` past 72 bytes, the most bcrypt
reads), `password.Compare(hash, pw)`, and `password.IsHash(s)` (a whole hash only, so one pasted cut short fails a
startup check) to tell stored hashes from values a site still has to convert. bcrypt is slow on purpose: limit how often a client may try.

## turnstile

Cloudflare Turnstile checks (reurl's hardened verifier).

```go
type config struct {
	Turnstile turnstile.Config `envPrefix:"TURNSTILE_"` // TURNSTILE_SITE_KEY, _SECRET, _HOSTNAMES (required), _ALLOW_TEST_KEY
}
tv, err := turnstile.New(cfg.Turnstile) // refuses Cloudflare's test keys unless AllowTestKey; see Config.UsesTestKey
err = tv.Verify(r.Context(), r.PostFormValue("cf-turnstile-response"), clientIP, "login")
// nil, or an error matching turnstile.ErrRejected (and ErrUnavailable if Cloudflare gave no answer)
```

It passes only on HTTP 200 with success, an allowed hostname and the expected action. It follows no redirects, waits
5 s (Config.Timeout; New refuses a negative one), reads at most 64 KB, and takes the answer only as exactly one JSON object with each field once.
Cloudflare being down means no one passes: turn the check off by config during an outage.

## sitemap

A sitemap for robots.txt: data files of at most 50,000 URLs and 50 MB (`sitemap1.xml`... or `.xml.gz`) and the index
`sitemap.xml`. Written to `.<base>.sitemap-tmp` beside dir (so keep dir's parent out of the web root) and moved in
only when Close succeeds, so crawlers never see a partial file and a failed run changes nothing; files the new index no
longer lists are removed; a second run at once gets `ErrLocked`.

```go
w, err := sitemap.Create("sitemaps", sitemap.Options{Site: "https://example.com", Path: "/sitemaps/", Gzip: true})
defer w.Abort() // after Close, does nothing
err = w.Add(sitemap.URL{Loc: "/search/0912345678", ChangeFreq: "weekly", Priority: "0.8"}) // sitemap.ErrInvalidURL: skip it
files, err := w.Close()
```

## i18n

One flat JSON file of key to text per language, the same keys in each (checked at startup).

```go
cat, err := i18n.Load(files, "i18n", // i18n/zh-Hant.json, i18n/en.json
	i18n.Lang{Code: "zh-Hant", Name: "繁體中文", Aliases: []string{"zh-TW", "zh"}}, // the first is the default
	i18n.Lang{Code: "en", Name: "English"})
lang := cat.Match(r.PathValue("lang"), cookie, i18n.AcceptLanguage(r.Header.Values("Accept-Language")...)...)
text, err := cat.T(lang, "title")                                  // in view.Options.Funcs: {"t": cat.T}, then {{t .Lang "title"}}
body, err := cat.Format(lang, "mail_body", map[string]any{"url": u}) // texts with {{.url}} are text/templates
```

Match takes the first tag that is a language's code or alias in any case, then one whose primary part is ("en" for
"en-GB"), else the default.

## hashid

Database IDs as short strings ([go-hashids](https://github.com/speps/go-hashids), default alphabet), the same strings
go-hashids v2.0.0+incompatible gives for the same salt. Keep the salt secret (an env setting, not a default in code).

```go
ids := hashid.New(cfg.HashSalt)      // safe for concurrent use; make one at startup
s, err := ids.Encode(42)             // error if negative
id, err := ids.Decode(s)             // hashid.ErrInvalid unless s is exactly what Encode gives for one ID
```

A string holding several numbers, in another letter case, or otherwise not canonical is refused, so each ID has one
string. A string longer than any ID gives is refused before decoding, so long paths cost nothing. It hides IDs from
casual eyes; it is not encryption.

## logging

JSON `log/slog` logger for journald: below error to stdout, error and above to stderr.

```go
log := logging.Init() // first: JSON at info, and slog.Default (FromContext falls back to it)
if err := envconfig.Load(&cfg, ".env", ".env_local"); err != nil {
	logging.Fatal(log, "config", "err", err) // a JSON record on stderr too
}
if err := logging.SetLevel(cfg.LogLevel); err != nil { // debug | info | warn | error | fatal
	logging.Fatal(log, "log level", "err", err)
}
ctx := logging.WithContext(context.Background(), log)

l := logging.Named(logging.FromContext(ctx), "user") // "logger":"user"
l.Info("login", "user_id", id)
logging.Fatal(l, "open db", "err", err) // level FATAL, exit 1
```

Output:

```json
{"time":"2026-12-26T11:00:00.000+08:00","level":"INFO","source":"user/login.go:42","msg":"login","user_id":7,"logger":"user"}
```

For a library that takes one fixed `*slog.Logger` but logs with the caller's context (gorm), pass
`slog.New(logging.ContextHandler())`: each record goes to `FromContext(ctx)`, so it carries the request ID.

## pgdb

PostgreSQL for gorm, opened with safe defaults.

```go
type config struct {
	DB pgdb.Config `envPrefix:"DB_"` // DB_DSN (required, not empty), DB_MAX_OPEN_CONNS 10, DB_MAX_IDLE_TIME 5m,
	                                  // DB_CONNECT_TIMEOUT 10s, DB_SLOW_THRESHOLD 200ms, DB_LOG_QUERIES, DB_SIMPLE_PROTOCOL
}
db, err := pgdb.Open(ctx, cfg.DB) // *gorm.DB
if err != nil {
	logging.Fatal(log, "db", "err", err) // e.g. "pgdb: connect: server said SQLSTATE 28P01"
}
db.WithContext(r.Context()).First(&user, id) // its log records carry the request ID
```

- Every connection attempt, at start and every reconnect later, gives up after `ConnectTimeout`; Open's check as a
  whole too (pgx tries each address of the host, TLS then plain), and the check of a pooled connection idle for
  over 1s before reuse (one a firewall dropped silently would otherwise hang the query).
- A failed start says only why (DSN does not parse, SQLSTATE, host lookup failed, connection refused, no answer):
  pgx's errors can quote part of a mistyped password. Percent-encode a password with characters other than `A-Za-z0-9-._~`.
- gorm logs failed queries as errors, slower ones than `SlowThreshold` as warnings (every query with
  `LogQueries`), with placeholders instead of values; record-not-found is not logged.
- The pool keeps `MaxOpenConns` connections open when idle, each for up to `MaxIdleTime`: shorter than the 10 minutes
  after which GCP's firewall drops an idle connection silently. Single writes are not wrapped in a transaction.
- `SimpleProtocol` turns off server-side prepared statements, for queries whose text changes every time.
- A zero setting takes the default; a negative one fails Open (`pgdb: MaxOpenConns is negative`), since database/sql
  would take a negative pool size or idle time as no limit.

## clientip

The visitor's address behind nginx (nginx must be the outermost proxy and set `X-Real-IP $remote_addr`).
`X-Real-IP` is believed only from loopback or private peers (nginx on the same host or in the VPC);
a public peer bypassed nginx, so its header is ignored and the peer is returned.

```go
ip := clientip.From(r) // "" = unknown: do not count it as one visitor

// Trust only given proxies instead of every private address:
res, err := clientip.New("10.140.0.5")
ip := res.From(r)
```

## httpserver

`ListenAndServe(ctx, addr, handler)` serves until ctx is cancelled, then shuts down gracefully (requests in flight
get `ShutdownTimeout`, 10s). Default timeouts: ReadHeader 5s, Read 15s, Write 30s, Idle 120s; behind a load balancer set
`IdleTimeout` above its own (GCP: 600s, so 620s). `Serve(ctx, srv, ln)`
takes your own `*http.Server` for other settings. A nil `ErrorLog` becomes ctx's logger at error level, so
net/http's own errors (e.g. a superfluous WriteHeader) are not logged at info.

`Listen(addr)`, which `ListenAndServe` uses, takes the socket systemd socket activation passes (a `.socket` unit,
`Accept=no`), so connections made while the service restarts wait instead of being refused; otherwise it is
`net.Listen("tcp", addr)`. Its doc has the checks. To fail at startup, before other parts run:

```go
ln, err := httpserver.Listen(addr)
if err != nil {
	logging.Fatal(log, "listen", "err", err)
}
// ... app.Run(ctx, func(ctx context.Context) error { return httpserver.Serve(ctx, &http.Server{Handler: h}, ln) })
```

In e2e tests, `e2ekit.Cmd.ExtraFiles` passes a listener as fd 3 (see gokit's e2e/systemd_test.go).

## app

`app.Run` runs a program's long-running parts and stops them together: on SIGINT/SIGTERM, or when any part
returns (even nil, which is reported as an error). Parts stop one at a time in the order given, within 30s.
A second signal during shutdown kills the process.

```go
err := app.Run(ctx,
	func(ctx context.Context) error { return httpserver.ListenAndServe(ctx, addr, h) }, // stopped first
	app.WithClose(counter.Process, counter.Close),                                      // Process/Close style
)
if err != nil {
	logging.Fatal(log, "app failed", "err", err)
}
```

## buildinfo

`Commit()` is the commit deploy-tool stamped ("" for a local build); `Version()` is its first 12 characters, or
`dev-<start time>` without a stamp, for asset URLs (`?v=`). It wraps `github.com/Genesic/deploy-tool/buildinfo`,
so a binary using it passes deploy-tool's stamp check.

## middleware

```go
h := middleware.Chain(mux,
	middleware.RequestID,                        // X-Request-Id; "request_id" on every record of the request
	middleware.AccessLog(slog.LevelInfo, ipOf),  // one "access" record; 5xx and aborted at error; nil ipOf = clientip.From
	middleware.Recoverer(errorPage),             // panic -> 500 (nil = plain text) and an error record with the stack
)
```

A handler that answers 5xx on purpose (a 503 with Retry-After to turn a client away) calls
`middleware.Expected(r, http.StatusServiceUnavailable)`, and AccessLog logs that status at its own level instead
of error; any other 5xx is still an error.

The access record leaves out the query. `middleware.AccessLog(level, ipOf, middleware.WithQuery("code", "state"))`
adds it as `query`, as sent, with the values of the parameters named (case ignored) replaced by `***`, and a pair
with a `;` or a `%` that does not decode replaced whole.

Have nginx overwrite the request ID (`proxy_set_header X-Request-Id $request_id;`), or clients can choose it.
To follow one ID into another service, call it with a client that sends it on:

```go
client := &http.Client{Transport: middleware.RequestIDTransport(nil)} // nil = http.DefaultTransport
req, err := http.NewRequestWithContext(r.Context(), "GET", authURL, nil)  // X-Request-Id: the request's ID
```

RequestID and AccessLog remove the temporary files of an upload parsed into their copies of the request. A wrapper inside them that
copies the request again (your own `r.WithContext`, or `http.StripPrefix`, `http.MaxBytesHandler`,
`http.TimeoutHandler`) leaves them on disk unless it calls `r.MultipartForm.RemoveAll()` itself.

More, each `func(http.Handler) http.Handler`:

```go
middleware.SecurityHeaders        // nosniff, X-Frame-Options: DENY, Referrer-Policy: strict-origin-when-cross-origin
middleware.NoStore                // Cache-Control: no-store (APIs, admin pages)
middleware.Headers(http.Header{}) // any fixed headers; set before the handler, which can still change them
```

A wrapper of your own that acts on how the handler answered can record it:

```go
rec := middleware.NewStatusRecorder(w) // passes Flush, Hijack, sendfile and ResponseController on
next.ServeHTTP(rec, r)
rec.Status()  // final status; 200 if nothing was written (as net/http sends), 101 after Hijack
rec.Written() // whether the response started
rec.Bytes()   // body size
```

HSTS belongs in nginx, which holds the TLS. For CSRF use the standard library:
`http.NewCrossOriginProtection().Handler(h)` refuses cross-site writes (forms and uploads included) by Sec-Fetch-Site/Origin.

## view

```go
//go:embed templates
var templateFS embed.FS

v, err := view.New(templateFS, view.Options{
	Shared: []string{"templates/layout.html", "templates/partials/*.html"}, // every page gets these
	Pages:  []string{"templates/pages/*.html"},  // page name = file name without .html: "home"
	Layout: "layout.html",                        // template to execute; "" = the page file (pages call the base themselves)
	Delims: [2]string{"[[", "]]"},                // leave {{ }} to Vue; zero = {{ }}
	Funcs:  template.FuncMap{"t": text.get},      // may replace the built-in asset
})

v.Render(w, r, http.StatusOK, "home", data) // buffered: a template error logs and answers a plain 500

var buf bytes.Buffer                           // or the site's own error page:
if err := v.Execute(&buf, "home", data); err != nil { /* log, send the error page */ }
```

- `[[asset "/js/app.js"]]` gives `/js/app.js?v=<buildinfo.Version()>`.
- Files must be `.html` or `.htm`: html/template escapes other formats, so use text/template for XML.
- Check `v.Has(name)` when the name comes from the URL, so unknown pages are a 404, not a logged 500. A failed render
  answers 500 with `Cache-Control: no-store` and no cookie.
- Each page is its own template set, so pages can define the same blocks. Template errors stop `New`, naming the file.
- For pages with different bases, or one set per language, make one View each.

## assets

Minifies the site's own `.js` and `.css` files ([tdewolff/minify](https://github.com/tdewolff/minify); JS is about
half the size, and a fifth smaller after gzip). `*.min.js` and `*.min.css` are left as they are. A syntax error in JS,
or a bracket, comment or string not closed in CSS, stops startup, naming the file and line. There are no source maps:
errors point at line 1 and a column of the minified file, where local names are shortened but strings, property and
method names remain.

Assets served from Go, minified once at startup and served from memory:

```go
//go:embed static
var staticFS embed.FS

sub, _ := fs.Sub(staticFS, "static")
min, err := assets.Minify(sub)
static, err := assets.Handler(min, assets.Options{}) // or CacheControl
mux.Handle("GET /static/", http.StripPrefix("/static", static))
```

`assets.Handler` reads every file once and sends:

- a fixed Content-Type per extension (not the host's mime.types; other files are sniffed);
- a strong ETag (the gzipped bytes have their own), so revalidation gets a 304 and resumed downloads (If-Range) a 206;
  Range and HEAD work, with Content-Length gzipped or not;
- `Cache-Control: public, max-age=0` (or `Options.CacheControl`); a year and `immutable` when `?v=` is this release's
  `buildinfo.Version()`, as view's `asset` writes (another release's `v` gets the plain value);
- text gzipped once at startup, to clients that accept gzip, when that is smaller (`Vary: Accept-Encoding`; never for a Range);
- 404 for directories (symlinked ones too) and missing files. Mount it at `GET /` for root files such as `/favicon.ico`.

A site with its own 404 page registers one route per file instead, so other URLs reach its catch-all:

```go
for name := range static.Names() { // "favicon.ico", "css/site.css", ..., escaped for the pattern
	mux.Handle("GET /"+name, static)
}
```

Assets served by nginx, minified before deploying (the output directory must not exist nor lie inside the source;
nothing is left on failure; symlinks are not supported):

```sh
go run github.com/Genesic/gokit/cmd/minify -o dist/assets assets
```

## e2ekit

For a site's e2e tests: build its real programs for this machine (GOOS and GOARCH of a deploy build are ignored), start
one on a free port and wait until it answers, or run a command once. Programs get only PATH, HOME and TMPDIR unless
given an environment, so this machine's secrets stay out; `UnitEnv` adds a systemd unit's `Environment=` settings.
Programs are killed when the test ends, and a failed test shows the end of their output. What a program starts and
leaves running is not killed (its hold on the output is cut off after a second, so nothing hangs). Only the standard
library.

```go
bin := t.TempDir()
err := e2ekit.Build(bin, e2ekit.BuildOptions{Dir: "..", Commit: sha}, "./cmd/web", "./cmd/db-migrate") // in TestMain too; Commit: stamped as deploy-tool does
r := e2ekit.Run(t, e2ekit.Cmd{Path: bin + "/db-migrate", Env: append(e2ekit.BaseEnv(), "db_dsn="+dsn)}) // r.Code, r.Stdout
port := e2ekit.FreePort(t) // in TestMain: port, err := e2ekit.PickFreePort()
web := e2ekit.Start(t, e2ekit.Cmd{
	Path:  bin + "/web",
	Env:   append(append(e2ekit.BaseEnv(), e2ekit.UnitEnv(t, "../systemd/web.service")...), "port="+port),
	Ready: "http://127.0.0.1:" + port + "/ping",
})
web.Stdout.Wait(t, "listening", 5*time.Second, func(l string) bool { return strings.Contains(l, "listening") })
rec := web.Stderr.WaitMsg(t, "oops", 5*time.Second) // JSON log records: rec.Str("err"); WaitRecord(t, what, within, match), Records()
rec = e2ekit.FindMsg(e2ekit.ParseRecords(r.Stderr), "migrated") // r from Run above, its output as records; nil if none
// in TestMain, with no test yet: p, err := e2ekit.StartProc(cmd); defer p.Close(); on failure print p.Tail(60)
state, ended := web.Exited() // without waiting; web.Wait(t, within) waits
```

`Cmd.Stdin` feeds a program's input; an `*os.File`, such as a pty's tty, is passed as is.

Run e2e tests with `-count=1`: go test cannot see that a program it did not build has changed.

## testkit

A module of its own (`go get github.com/Genesic/gokit/testkit`), so its Docker dependencies stay out of gokit:
throwaway PostgreSQL, MongoDB and Valkey with testcontainers, in the images production runs, and checks of Atlas migrations. With a local Docker the database containers listen on 127.0.0.1 only.
testcontainers' reaper, Ryuk, still listens on every interface while tests run, and it takes commands to remove containers without authentication.
testkit cannot change that, and on Docker Desktop for Mac neither can daemon.json's `"ip"` (tried on 4.99.0).
Needs Docker; the migration checks need Atlas (`E2E_ATLAS` or on PATH) and fail without it. Run with `-count=1`:
go test cannot see the files Atlas reads.

```go
pg := testkit.NewPostgres(t, testkit.ComposeImage(t, "../infra/docker-compose.yaml", "postgres")) // pg.DSN; StartPostgres in TestMain
// in TestMain: image, err := testkit.ReadComposeImage("../infra/docker-compose.yaml", "postgres")
dsn := pg.NewDB(t, "case1")                                                                      // an empty database, dropped after the test
kv := testkit.NewValkey(t, "valkey/valkey:9.2.2")                                                // kv.Addr
mg := testkit.NewMongo(t, "mongo:4.4.10")                                                        // mg.DSN, no authentication; StartMongo in TestMain
mgURL := mg.NewDB(t, "case1")                                                                    // mongodb://host:port/case1, a database not in use, dropped after the test

m := testkit.Migrations{Root: "..", Env: "whocall"} // atlas.hcl in .., env "whocall" with url = var.url and its migration dir
m.Apply(t, dsn)                                     // as a deploy does; returns how many were applied
// in TestMain: n, err := m.ApplyTo(dsn)
m.Check(t, pg, modelsSQL)                           // atlas.sum, replay, apply with Env, and the models' DDL (a gorm loader's output) matches
```

## e2e

`e2e/site` is a small site built only from gokit packages. `e2e` builds it, runs it as a real process and checks
config from .env files and ENV_PATH (errors hiding secrets), sealed tokens, bcrypt passwords, Turnstile (against a fake siteverify, and the real one with Cloudflare's public test keys when online), sitemaps, translations and language choice, hashids, pgdb (against a PostgreSQL container: needs Docker), JSON logs on stdout/stderr, client IPs, request IDs, the access log, panic recovery, page rendering, minified assets (run in goja before and after), static file headers, 304s and gzip, the build stamp, graceful
shutdown on SIGTERM, a second SIGTERM, and exit codes.

```sh
go test ./...          # unit tests and e2e
go test -short ./...   # unit tests only
```
