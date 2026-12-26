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
