// Package httpserver runs an HTTP server until its context is cancelled, then
// shuts it down gracefully. ListenAndServe has the signature app.Run takes once
// wrapped in a closure.
package httpserver

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/Genesic/gokit/logging"
)

// Timeouts Serve sets on an http.Server whose field is zero. A negative field
// means no timeout, as in net/http.
//
// IdleTimeout must be longer than a client keeps an idle connection, or the
// client can send a request on a connection the server is just closing, and
// Go's client does not retry a POST or PUT on it. The default outlasts Go's
// own client (90s) and nginx's upstream keepalive_timeout (60s); behind a
// load balancer set more than its timeout (GCP's is 600s, so 620s).
const (
	DefaultReadHeaderTimeout = 5 * time.Second
	DefaultReadTimeout       = 15 * time.Second
	DefaultWriteTimeout      = 30 * time.Second
	DefaultIdleTimeout       = 120 * time.Second
)

// ShutdownTimeout is how long requests in flight get to finish after ctx is
// cancelled; then their connections are closed. It is fixed, and shorter than
// app.DefaultShutdownTimeout, so app.Run never gives up on a server that is
// still draining.
const ShutdownTimeout = 10 * time.Second

// shutdownTimeout is ShutdownTimeout; the test shortens it.
var shutdownTimeout = ShutdownTimeout

// ListenAndServe serves handler on Listen(addr), so on systemd's socket when
// there is one, with the default timeouts until ctx is cancelled. A listen
// failure (e.g. the port is in use) is returned at once.
func ListenAndServe(ctx context.Context, addr string, handler http.Handler) error {
	ln, err := Listen(addr)
	if err != nil {
		return err
	}
	return Serve(ctx, &http.Server{Handler: handler}, ln)
}

// Serve runs srv on ln until ctx is cancelled, for a server that needs more
// than a handler (other timeouts, MaxHeaderBytes, ErrorLog...). It fills in
// the zero timeouts, and a nil ErrorLog logs net/http's own errors to ctx's
// logger at error level. It sets BaseContext: request contexts carry ctx's
// values (the logger) but are not cancelled with it, so requests in flight at
// shutdown can finish. On cancel it stops accepting and waits up to
// ShutdownTimeout. Serve closes ln. It returns nil after a clean shutdown, and
// the serve or shutdown error otherwise.
//
// net/http's Shutdown checks for idle connections at most every 0.5s and not
// once more at its deadline, so a request that finishes in the last 0.5s of
// ShutdownTimeout still gets its full response, yet Serve may return
// context.DeadlineExceeded.
func Serve(ctx context.Context, srv *http.Server, ln net.Listener) error {
	base := context.WithoutCancel(ctx)
	srv.BaseContext = func(net.Listener) context.Context { return base }
	srv.ReadHeaderTimeout = cmp.Or(srv.ReadHeaderTimeout, DefaultReadHeaderTimeout)
	srv.ReadTimeout = cmp.Or(srv.ReadTimeout, DefaultReadTimeout)
	srv.WriteTimeout = cmp.Or(srv.WriteTimeout, DefaultWriteTimeout)
	srv.IdleTimeout = cmp.Or(srv.IdleTimeout, DefaultIdleTimeout)

	log := logging.FromContext(ctx).With("addr", ln.Addr().String())
	if srv.ErrorLog == nil {
		srv.ErrorLog = slog.NewLogLogger(log.Handler(), slog.LevelError)
	}
	log.Info("http server listening")

	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()

	select {
	case err := <-errCh:
		return err // never ErrServerClosed: only Shutdown below closes srv
	case <-ctx.Done():
	}
	log.Info("http server shutting down")
	shutCtx, cancel := context.WithTimeout(base, shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutCtx); err != nil {
		srv.Close() // drop the connections still in flight
		return err
	}
	if err := <-errCh; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
