// Package middleware holds the net/http wrappers every site uses: a request
// ID carried in the logger, an access log, panic recovery, fixed response
// headers (SecurityHeaders, NoStore). For CSRF use the standard library's
// http.CrossOriginProtection.
//
// The usual order, outermost first:
//
//	h = middleware.Chain(mux, middleware.RequestID, middleware.AccessLog(slog.LevelInfo, nil), middleware.Recoverer(nil))
//
// RequestID comes first so the other two log with the request's ID, and
// Recoverer comes inside AccessLog so a recovered panic is logged as a 500.
package middleware

import (
	"bufio"
	"context"
	"crypto/rand"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"runtime/debug"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Genesic/gokit/clientip"
	"github.com/Genesic/gokit/logging"
)

// Chain wraps h in mws; the first is the outermost.
func Chain(h http.Handler, mws ...func(http.Handler) http.Handler) http.Handler {
	for i := len(mws) - 1; i >= 0; i-- {
		h = mws[i](h)
	}
	return h
}

// RequestIDHeader carries the request ID, in the request (from nginx, if it
// sets one) and in the response.
const RequestIDHeader = "X-Request-Id"

type requestIDKey struct{}

// RequestID gives each request an ID: the incoming X-Request-Id when it is 1
// to 64 characters of [A-Za-z0-9._-], otherwise a new random one. The ID goes
// in the response header, in the context (RequestIDFrom) and in the context's
// logger as "request_id", so every record logged for the request carries it.
//
// A client can send its own X-Request-Id. To make the ID nginx's, have nginx
// always overwrite it: proxy_set_header X-Request-Id $request_id;
//
// net/http removes an upload's temporary files only from the request it passed
// in, so RequestID (and AccessLog) removes those of a form parsed into its copy.
// A wrapper inside it that copies the request again (your own r.WithContext, or
// http.StripPrefix, MaxBytesHandler, TimeoutHandler) must call
// r.MultipartForm.RemoveAll() itself, or they stay on disk.
func RequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get(RequestIDHeader)
		if !validID(id) {
			id = rand.Text()
		}
		w.Header().Set(RequestIDHeader, id)
		ctx := context.WithValue(r.Context(), requestIDKey{}, id)
		ctx = logging.WithContext(ctx, logging.FromContext(ctx).With("request_id", id))
		serveWith(next, w, r, ctx)
	})
}

// serveWith passes next a copy of r with ctx, and removes the temporary files
// of an upload parsed into the copy (see RequestID).
func serveWith(next http.Handler, w http.ResponseWriter, r *http.Request, ctx context.Context) {
	r2 := r.WithContext(ctx)
	defer func() {
		if f := r2.MultipartForm; f != nil && f != r.MultipartForm {
			f.RemoveAll()
		}
	}()
	next.ServeHTTP(w, r2)
}

// RequestIDFrom returns the ID RequestID gave the request, or "", e.g. to show
// it on an error page or pass it on to another service.
func RequestIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

// RequestIDTransport wraps next (http.DefaultTransport if nil) so a request
// whose context carries an ID from RequestID sends it as X-Request-Id, for one
// ID to follow a request into another service that uses RequestID too:
//
//	client := &http.Client{Transport: middleware.RequestIDTransport(nil)}
//	req, err := http.NewRequestWithContext(r.Context(), "GET", url, nil)
func RequestIDTransport(next http.RoundTripper) http.RoundTripper {
	if next == nil {
		next = http.DefaultTransport
	}
	return roundTripper(func(req *http.Request) (*http.Response, error) {
		if id := RequestIDFrom(req.Context()); id != "" {
			req = req.Clone(req.Context()) // a RoundTripper must not change the request
			req.Header.Set(RequestIDHeader, id)
		}
		return next.RoundTrip(req)
	})
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func validID(s string) bool {
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '.' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// AccessLog logs one "access" record per request at level, or at error for a
// 5xx response or an aborted one: method, path (without the query, which may
// hold tokens: see WithQuery), status, bytes, duration, ip and user_agent. ipOf gives the ip,
// and should be what the handlers use (a clientip.Resolver's From); nil means
// clientip.From. Sites behind nginx, which keeps its own access log, can pass
// slog.LevelDebug to log only failures in production. A handler that answers
// 5xx on purpose calls Expected, and its record keeps level.
func AccessLog(level slog.Level, ipOf func(*http.Request) string, opts ...AccessOption) func(http.Handler) http.Handler {
	if ipOf == nil {
		ipOf = clientip.From
	}
	var o accessOptions
	for _, opt := range opts {
		opt(&o)
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			rec := NewStatusRecorder(w)
			aborted := true
			var expected atomic.Int32
			defer func() {
				// Also runs while a panic (http.ErrAbortHandler) unwinds.
				lv := level
				if aborted || rec.Status() >= 500 && rec.Status() != int(expected.Load()) {
					lv = max(lv, slog.LevelError)
				}
				log := logging.FromContext(r.Context())
				if !log.Enabled(r.Context(), lv) {
					return
				}
				args := []any{
					"method", r.Method,
					"path", r.URL.Path,
					"status", rec.Status(),
					"bytes", rec.Bytes(),
					"duration", time.Since(start).String(),
					"ip", ipOf(r),
					"user_agent", r.UserAgent(),
				}
				if o.query && r.URL.RawQuery != "" {
					args = append(args, "query", maskQuery(r.URL.RawQuery, o.secret))
				}
				if aborted {
					args = append(args, "aborted", true)
				}
				log.Log(r.Context(), lv, "access", args...)
			}()
			serveWith(next, rec, r, context.WithValue(r.Context(), expectedKey{}, &expected))
			aborted = false
		})
	}
}

// AccessOption changes what AccessLog logs.
type AccessOption func(*accessOptions)

type accessOptions struct {
	query  bool
	secret []string
}

// WithQuery adds the query to the access record, as "query", when the URL has
// one. The value of each parameter secret names (case ignored, the name
// decoded) becomes ***, as does a whole pair with a ';' or a '%' that does not
// decode, since it cannot be told apart. The rest is logged as sent, in order:
// with no names, nothing is masked.
func WithQuery(secret ...string) AccessOption {
	return func(o *accessOptions) {
		o.query = true
		o.secret = append(o.secret, secret...)
	}
}

func maskQuery(raw string, secret []string) string {
	pairs := strings.Split(raw, "&")
	for i, p := range pairs {
		name, value, _ := strings.Cut(p, "=")
		n, errName := url.QueryUnescape(name)
		_, errValue := url.QueryUnescape(value)
		if errName != nil || errValue != nil || strings.Contains(p, ";") {
			pairs[i] = "***"
		} else if slices.ContainsFunc(secret, func(s string) bool { return strings.EqualFold(s, n) }) {
			pairs[i] = name + "=***"
		}
	}
	return strings.Join(pairs, "&")
}

type expectedKey struct{}

// Expected tells AccessLog that if r is answered with status code, that is
// deliberate, such as a 503 with Retry-After to turn a client away, so it is
// logged at AccessLog's level and not as an error. Any other 5xx, an aborted
// request, and a panic after it (Recoverer clears it) are still errors.
// Without AccessLog it does nothing.
func Expected(r *http.Request, code int) { setExpected(r, code) }

func setExpected(r *http.Request, code int) {
	if c, ok := r.Context().Value(expectedKey{}).(*atomic.Int32); ok {
		c.Store(int32(code))
	}
}

// Recoverer turns a panic in a handler into a 500 and an error record with the
// stack, instead of a dropped connection. onPanic writes the response (an
// error page); nil writes a plain 500. If the handler had already started its
// response, a second one would corrupt it, so the connection is dropped
// instead (panic(http.ErrAbortHandler), which net/http handles quietly).
// http.ErrAbortHandler from the handler is passed on as is.
func Recoverer(onPanic http.Handler) func(http.Handler) http.Handler {
	if onPanic == nil {
		onPanic = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		})
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rec := NewStatusRecorder(w)
			defer func() {
				v := recover()
				if v == nil {
					return
				}
				if v == http.ErrAbortHandler {
					panic(v)
				}
				logging.FromContext(r.Context()).Error("panic",
					"panic", v, "path", r.URL.Path, "stack", string(debug.Stack()))
				if rec.Written() {
					panic(http.ErrAbortHandler)
				}
				setExpected(r, 0) // the 500 below is not the one Expected meant
				onPanic.ServeHTTP(w, r)
			}()
			next.ServeHTTP(rec, r)
		})
	}
}

// StatusRecorder wraps a ResponseWriter and records the response's status and
// body size, for a wrapper that acts on how the handler answered. It passes
// Flush, Hijack and ReadFrom (sendfile) on to the real writer, and Unwrap lets
// http.ResponseController reach it too.
//
//	rec := middleware.NewStatusRecorder(w)
//	next.ServeHTTP(rec, r)
//	if rec.Status() != http.StatusOK { ... }
type StatusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int
}

// NewStatusRecorder wraps w.
func NewStatusRecorder(w http.ResponseWriter) *StatusRecorder {
	return &StatusRecorder{ResponseWriter: w}
}

// Status is the final status sent: 200 when the handler wrote nothing, as
// net/http then sends, and 101 after Hijack. A 1xx such as 103 Early Hints
// written by the handler is not final.
func (s *StatusRecorder) Status() int {
	if s.status == 0 {
		return http.StatusOK
	}
	return s.status
}

// Written reports whether the response has started (its status is sent).
func (s *StatusRecorder) Written() bool { return s.status != 0 }

// Bytes is how much of the body has been written.
func (s *StatusRecorder) Bytes() int { return s.bytes }

func (s *StatusRecorder) WriteHeader(code int) {
	if s.status == 0 && code >= 200 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *StatusRecorder) Write(b []byte) (int, error) {
	s.start()
	n, err := s.ResponseWriter.Write(b)
	s.bytes += n
	return n, err
}

func (s *StatusRecorder) ReadFrom(src io.Reader) (int64, error) {
	s.start()
	n, err := io.Copy(s.ResponseWriter, src)
	s.bytes += int(n)
	return n, err
}

func (s *StatusRecorder) Flush() {
	s.start()
	_ = http.NewResponseController(s.ResponseWriter).Flush()
}

// Hijack hands the connection over; the response then counts as started, with
// status 101 Switching Protocols (what the handler writes itself is not seen).
func (s *StatusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(s.ResponseWriter).Hijack()
	if err == nil && s.status == 0 {
		s.status = http.StatusSwitchingProtocols
	}
	return conn, rw, err
}

func (s *StatusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// start notes that writing the body sends a 200 if no status was set.
func (s *StatusRecorder) start() {
	if s.status == 0 {
		s.status = http.StatusOK
	}
}
