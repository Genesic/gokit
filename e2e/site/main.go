// Command site is a small web site built only from gokit packages, run by the
// e2e tests as a real process. It is configured by environment variables:
//
//	ADDR             listen address (default 127.0.0.1:0; the address in use is logged)
//	LOG_LEVEL        logging level (default info)
//	TRUSTED_PROXIES  comma-separated proxies for clientip.New (default: clientip.From)
//	WORKER_FAIL_MS   the worker fails by itself after this many milliseconds
//	WORKER_STUCK     "1": the worker never finishes closing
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
//
// Every route goes through middleware RequestID, AccessLog(info) and
// Recoverer.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Genesic/gokit/app"
	"github.com/Genesic/gokit/buildinfo"
	"github.com/Genesic/gokit/clientip"
	"github.com/Genesic/gokit/httpserver"
	"github.com/Genesic/gokit/logging"
	"github.com/Genesic/gokit/middleware"
)

func main() {
	log, err := logging.New(os.Getenv("LOG_LEVEL"))
	if err != nil {
		logging.Fatal(slog.Default(), "log level", "err", err)
	}
	log = logging.Named(log, "site")
	slog.SetDefault(log)
	ctx := logging.WithContext(context.Background(), log)
	log.Info("build", "commit", buildinfo.Commit(), "version", buildinfo.Version())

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
	h := middleware.Chain(routes(ipOf), middleware.RequestID, middleware.AccessLog(slog.LevelInfo, ipOf), middleware.Recoverer(nil))
	err = app.Run(ctx,
		func(ctx context.Context) error { return httpserver.ListenAndServe(ctx, addr, h) },
		app.WithClose(w.run, w.close),
	)
	if err != nil {
		logging.Fatal(log, "app failed", "err", err)
	}
	log.Info("app stopped")
}

func routes(ipOf func(*http.Request) string) http.Handler {
	mux := http.NewServeMux()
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
