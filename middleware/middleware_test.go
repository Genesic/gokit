package middleware

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Genesic/gokit/logging"
)

// logs collects what a test logger writes, split as logging does.
type logs struct{ out, err bytes.Buffer }

func (l *logs) records(t *testing.T) []map[string]any {
	t.Helper()
	var recs []map[string]any
	for _, b := range []*bytes.Buffer{&l.out, &l.err} {
		for _, line := range strings.Split(strings.TrimSpace(b.String()), "\n") {
			if line == "" {
				continue
			}
			var m map[string]any
			if err := json.Unmarshal([]byte(line), &m); err != nil {
				t.Fatalf("not JSON: %q", line)
			}
			recs = append(recs, m)
		}
	}
	return recs
}

func (l *logs) find(t *testing.T, msg string) map[string]any {
	t.Helper()
	for _, r := range l.records(t) {
		if r["msg"] == msg {
			return r
		}
	}
	t.Fatalf("no record %q in %s%s", msg, l.out.String(), l.err.String())
	return nil
}

// serve runs h with a logger in the request context, as httpserver does.
func serve(h http.Handler, l *logs, level slog.Level, req *http.Request) *httptest.ResponseRecorder {
	log := logging.NewWithWriters(level, &l.out, &l.err)
	req = req.WithContext(logging.WithContext(context.Background(), log))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestChainOrder(t *testing.T) {
	var order []string
	mw := func(name string) func(http.Handler) http.Handler {
		return func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				order = append(order, name)
				next.ServeHTTP(w, r)
			})
		}
	}
	h := Chain(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { order = append(order, "h") }), mw("a"), mw("b"))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	if strings.Join(order, ",") != "a,b,h" {
		t.Fatalf("order = %v", order)
	}
}

func TestRequestID(t *testing.T) {
	var seen string
	h := RequestID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = RequestIDFrom(r.Context())
		logging.FromContext(r.Context()).Info("inside")
	}))

	var l logs
	rec := serve(h, &l, slog.LevelInfo, httptest.NewRequest("GET", "/", nil))
	id := rec.Header().Get(RequestIDHeader)
	if len(id) != 26 || seen != id {
		t.Fatalf("generated id = %q, handler saw %q", id, seen)
	}
	if got := l.find(t, "inside")["request_id"]; got != id {
		t.Errorf("logger request_id = %v, want %s", got, id)
	}

	for in, keep := range map[string]bool{
		"nginx-0123abcd":          true,
		"a.b_c-D":                 true,
		strings.Repeat("x", 64):   true,
		strings.Repeat("x", 65):   false,
		"has space":               false,
		`quote"`:                  false,
		"\n{\"level\":\"ERROR\"}": false,
	} {
		req := httptest.NewRequest("GET", "/", nil)
		req.Header.Set(RequestIDHeader, in)
		var l logs
		got := serve(h, &l, slog.LevelInfo, req).Header().Get(RequestIDHeader)
		if (got == in) != keep {
			t.Errorf("incoming %q: response id %q, keep=%v", in, got, keep)
		}
	}
	if RequestIDFrom(context.Background()) != "" {
		t.Error("RequestIDFrom without RequestID should be empty")
	}
}

func TestAccessLog(t *testing.T) {
	h := Chain(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte("hello"))
	}), RequestID, AccessLog(slog.LevelInfo, nil))

	req := httptest.NewRequest("POST", "/a?b=1", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("X-Real-IP", "203.0.113.7")
	req.Header.Set("User-Agent", "test-agent")
	var l logs
	rec := serve(h, &l, slog.LevelInfo, req)

	r := l.find(t, "access")
	want := map[string]any{
		"level": "INFO", "method": "POST", "path": "/a", "status": float64(201), "bytes": float64(5),
		"ip": "203.0.113.7", "user_agent": "test-agent", "request_id": rec.Header().Get(RequestIDHeader),
	}
	for k, v := range want {
		if r[k] != v {
			t.Errorf("%s = %v, want %v", k, r[k], v)
		}
	}
	if d, _ := r["duration"].(string); d == "" {
		t.Error("no duration")
	}
}

func TestAccessLogLevels(t *testing.T) {
	status := http.StatusOK
	h := AccessLog(slog.LevelDebug, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if status != http.StatusOK {
			w.WriteHeader(status)
		}
	}))

	var l logs
	serve(h, &l, slog.LevelInfo, httptest.NewRequest("GET", "/", nil))
	if len(l.records(t)) != 0 {
		t.Fatalf("debug access record written at info level: %s", l.out.String())
	}

	status = http.StatusBadGateway
	l = logs{}
	serve(h, &l, slog.LevelInfo, httptest.NewRequest("GET", "/", nil))
	if r := l.find(t, "access"); r["level"] != "ERROR" || r["status"] != float64(502) {
		t.Fatalf("5xx record = %v", r)
	}
	if l.out.Len() != 0 {
		t.Error("5xx record went to stdout")
	}
}

func TestAccessLogExpected(t *testing.T) {
	h := AccessLog(slog.LevelInfo, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		Expected(r, http.StatusServiceUnavailable)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	var l logs
	serve(h, &l, slog.LevelInfo, httptest.NewRequest("GET", "/", nil))
	if r := l.find(t, "access"); r["level"] != "INFO" || r["status"] != float64(503) {
		t.Fatalf("expected 503 record = %v", r)
	}
	if l.err.Len() != 0 {
		t.Errorf("expected 503 went to stderr: %s", l.err.String())
	}
	// Without AccessLog, Expected does nothing.
	Expected(httptest.NewRequest("GET", "/", nil), http.StatusServiceUnavailable)
}

func TestAccessLogNothingWritten(t *testing.T) {
	h := AccessLog(slog.LevelInfo, nil)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	var l logs
	serve(h, &l, slog.LevelInfo, httptest.NewRequest("GET", "/", nil))
	if r := l.find(t, "access"); r["status"] != float64(200) || r["bytes"] != float64(0) {
		t.Fatalf("record = %v", r)
	}
}

func TestRecoverer(t *testing.T) {
	boom := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") })

	var l logs
	rec := serve(Chain(boom, RequestID, AccessLog(slog.LevelInfo, nil), Recoverer(nil)), &l, slog.LevelInfo, httptest.NewRequest("GET", "/x", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	p := l.find(t, "panic")
	if p["panic"] != "boom" || p["path"] != "/x" || p["request_id"] != rec.Header().Get(RequestIDHeader) {
		t.Errorf("panic record = %v", p)
	}
	if s, _ := p["stack"].(string); !strings.Contains(s, "middleware_test.go") {
		t.Errorf("stack does not reach the handler: %q", s)
	}
	if a := l.find(t, "access"); a["status"] != float64(500) || a["level"] != "ERROR" {
		t.Errorf("access record = %v", a)
	}

	page := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte("error page"))
	})
	l = logs{}
	rec = serve(Recoverer(page)(boom), &l, slog.LevelInfo, httptest.NewRequest("GET", "/", nil))
	if rec.Code != http.StatusServiceUnavailable || rec.Body.String() != "error page" {
		t.Errorf("onPanic response = %d %q", rec.Code, rec.Body.String())
	}
}

func TestRecovererPassesAbortHandler(t *testing.T) {
	h := Recoverer(nil)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }))
	defer func() {
		if v := recover(); v != http.ErrAbortHandler {
			t.Fatalf("recovered %v, want http.ErrAbortHandler", v)
		}
	}()
	var l logs
	serve(h, &l, slog.LevelInfo, httptest.NewRequest("GET", "/", nil))
	t.Fatal("ErrAbortHandler was swallowed")
}

// http.ResponseController reaches the real writer through StatusRecorder.
func TestFlushThroughStatusRecorder(t *testing.T) {
	var flushErr error
	h := AccessLog(slog.LevelInfo, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("part"))
		flushErr = http.NewResponseController(w).Flush()
	}))
	var l logs
	rec := serve(h, &l, slog.LevelInfo, httptest.NewRequest("GET", "/", nil))
	if flushErr != nil || !rec.Flushed {
		t.Fatalf("Flush = %v, flushed = %v", flushErr, rec.Flushed)
	}
}

func TestAccessLogUsesIPOf(t *testing.T) {
	h := AccessLog(slog.LevelInfo, func(*http.Request) string { return "resolver-ip" })(http.NotFoundHandler())
	req := httptest.NewRequest("GET", "/", nil)
	req.RemoteAddr = "127.0.0.1:1"
	req.Header.Set("X-Real-IP", "203.0.113.7")
	var l logs
	serve(h, &l, slog.LevelInfo, req)
	if r := l.find(t, "access"); r["ip"] != "resolver-ip" {
		t.Fatalf("ip = %v, want the ipOf result", r["ip"])
	}
}

// A panic after the response started must not append a second response: the
// connection is dropped and the request is logged as aborted.
func TestRecovererAfterResponseStarted(t *testing.T) {
	h := Chain(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("partial"))
		panic("late")
	}), AccessLog(slog.LevelInfo, nil), Recoverer(nil))

	var l logs
	func() {
		defer func() {
			if v := recover(); v != http.ErrAbortHandler {
				t.Fatalf("recovered %v, want http.ErrAbortHandler", v)
			}
		}()
		serve(h, &l, slog.LevelInfo, httptest.NewRequest("GET", "/", nil))
	}()
	if p := l.find(t, "panic"); p["panic"] != "late" {
		t.Errorf("panic record = %v", p)
	}
	a := l.find(t, "access")
	if a["level"] != "ERROR" || a["aborted"] != true {
		t.Errorf("access record = %v, want ERROR aborted", a)
	}
}

// Code that asserts the optional interfaces still gets them through
// StatusRecorder.
func TestOptionalInterfaces(t *testing.T) {
	var flusher, hijacker, readerFrom bool
	h := AccessLog(slog.LevelInfo, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, flusher = w.(http.Flusher)
		_, hijacker = w.(http.Hijacker)
		var rf io.ReaderFrom
		rf, readerFrom = w.(io.ReaderFrom)
		rf.ReadFrom(strings.NewReader("copied"))
		w.(http.Flusher).Flush()
	}))
	var l logs
	rec := serve(h, &l, slog.LevelInfo, httptest.NewRequest("GET", "/", nil))
	if !flusher || !hijacker || !readerFrom {
		t.Fatalf("Flusher %v Hijacker %v ReaderFrom %v", flusher, hijacker, readerFrom)
	}
	if rec.Body.String() != "copied" || !rec.Flushed {
		t.Errorf("body %q flushed %v", rec.Body.String(), rec.Flushed)
	}
	if r := l.find(t, "access"); r["bytes"] != float64(6) || r["status"] != float64(200) {
		t.Errorf("access record = %v", r)
	}
}

func TestEarlyHintsIsNotTheStatus(t *testing.T) {
	h := AccessLog(slog.LevelInfo, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusEarlyHints)
		w.WriteHeader(http.StatusNotFound)
	}))
	var l logs
	serve(h, &l, slog.LevelInfo, httptest.NewRequest("GET", "/", nil))
	if r := l.find(t, "access"); r["status"] != float64(404) {
		t.Fatalf("status = %v, want 404", r["status"])
	}
}
