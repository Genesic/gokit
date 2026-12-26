# gokit

Packages shared by the Genesic sites (reurl, whocall, imgus, babymap).

## logging

JSON `log/slog` logger for journald: below error to stdout, error and above to stderr.

```go
log, err := logging.New(cfg.LogLevel) // debug | info | warn | error | fatal
if err != nil {
	logging.Fatal(slog.Default(), "log level", "err", err)
}
slog.SetDefault(log) // FromContext falls back to slog.Default()
ctx := logging.WithContext(context.Background(), log)

l := logging.Named(logging.FromContext(ctx), "user") // "logger":"user"
l.Info("login", "user_id", id)
logging.Fatal(l, "open db", "err", err) // level FATAL, exit 1
```

Output:

```json
{"time":"2026-12-26T11:00:00.000+08:00","level":"INFO","source":"user/login.go:42","msg":"login","user_id":7,"logger":"user"}
```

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
get `ShutdownTimeout`, 10s). Default timeouts: ReadHeader 5s, Read 15s, Write 30s, Idle 60s. `Serve(ctx, srv, ln)`
takes your own `*http.Server` for other settings.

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

## e2e

`e2e/site` is a small site built only from gokit packages. `e2e` builds it, runs it as a real process and checks
JSON logs on stdout/stderr, client IPs, graceful shutdown on SIGTERM, a second SIGTERM, and exit codes.

```sh
go test ./...          # unit tests and e2e
go test -short ./...   # unit tests only
```
