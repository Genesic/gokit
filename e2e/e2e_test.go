// Package e2e builds e2e/site, runs it as a real process and checks gokit's
// packages from outside: JSON logs on stdout and stderr, client IPs, graceful
// shutdown on SIGTERM, and exit codes. go test -short skips it.
package e2e

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Genesic/gokit/e2ekit"
)

var siteBin, minifyBin string

// stamp is the commit the site is built with, as deploy-tool stamps it.
const stamp = "0123456789abcdef0123456789abcdef01234567"

func TestMain(m *testing.M) {
	flag.Parse()
	if testing.Short() {
		fmt.Println("e2e: skipped in -short mode")
		os.Exit(0)
	}
	dir, err := os.MkdirTemp("", "gokit-e2e")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	siteBin, minifyBin = filepath.Join(dir, "site"), filepath.Join(dir, "minify")
	err = e2ekit.Build(dir, e2ekit.BuildOptions{Commit: stamp},
		"./site", "../cmd/minify")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	stopPostgres()
	os.RemoveAll(dir)
	os.Exit(code)
}

type record = e2ekit.Record

// stream is one output of the site, as log records: Records, WaitRecord,
// and the helpers below.
type stream struct{ *e2ekit.Lines }

// wait returns the first record with msg, waiting up to 5s.
func (s stream) wait(t *testing.T, msg string) record {
	t.Helper()
	return s.WaitMsg(t, msg, 5*time.Second)
}

// access waits for the access record of a request to path.
func (s stream) access(t *testing.T, path string) record {
	t.Helper()
	return s.WaitRecord(t, "access "+path, 5*time.Second, func(r record) bool {
		return r.Str("msg") == "access" && r.Str("path") == path
	})
}

// index is the position of the first record with msg, or -1.
func (s stream) index(msg string) int {
	for i, r := range s.Records() {
		if r.Str("msg") == msg {
			return i
		}
	}
	return -1
}

type site struct {
	proc        *e2ekit.Proc
	out, errOut stream
	addr        string
}

// start runs the site with env added and, unless noWait, waits until it
// listens.
func start(t *testing.T, noWait bool, env ...string) *site {
	t.Helper()
	return startIn(t, "", noWait, env...)
}

// startIn is start with the site's working directory set to dir.
func newSite(p *e2ekit.Proc) *site {
	return &site{proc: p, out: stream{p.Stdout}, errOut: stream{p.Stderr}}
}

func startIn(t *testing.T, dir string, noWait bool, env ...string) *site {
	t.Helper()
	p := e2ekit.Start(t, e2ekit.Cmd{Path: siteBin, Dir: dir, Env: append(e2ekit.BaseEnv(), env...)})
	s := newSite(p)
	if !noWait {
		s.addr = s.out.wait(t, "http server listening").Str("addr")
	}
	return s
}

func (s *site) get(t *testing.T, path string, header ...string) string {
	t.Helper()
	resp, body := s.do(t, path, header...)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s = %d %s", path, resp.StatusCode, body)
	}
	return body
}

// do sends GET path with header pairs (a key twice is two lines) and returns the response and its body.
func (s *site) do(t *testing.T, path string, header ...string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest("GET", "http://"+s.addr+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Add(header[i], header[i+1])
	}
	return send(t, req)
}

// post sends form to path with header pairs and returns the response and its
// body.
func (s *site) post(t *testing.T, path string, form url.Values, header ...string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest("POST", "http://"+s.addr+path, strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Add(header[i], header[i+1])
	}
	return send(t, req)
}

func send(t *testing.T, req *http.Request) (*http.Response, string) {
	t.Helper()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func (s *site) signal(t *testing.T, sig syscall.Signal) {
	t.Helper()
	s.proc.Signal(t, sig)
}

// exit waits for the process to end and returns its state.
func (s *site) exit(t *testing.T, within time.Duration) *os.ProcessState {
	t.Helper()
	return s.proc.Wait(t, within)
}

func TestLogging(t *testing.T) {
	s := start(t, false)
	s.get(t, "/log")

	info := s.out.wait(t, "hello")
	if info.Str("level") != "INFO" || info.Str("logger") != "site.handler" || info.Str("path") != "/log" {
		t.Errorf("info record = %v", info)
	}
	if src := info.Str("source"); !strings.HasPrefix(src, "site/main.go:") {
		t.Errorf("source = %q, want site/main.go:<line>", src)
	}
	if info.Str("time") == "" {
		t.Errorf("no time: %v", info)
	}
	e := s.errOut.wait(t, "oops")
	if e.Str("level") != "ERROR" || e.Str("logger") != "site.handler" || e.Str("err") != "boom" {
		t.Errorf("error record = %v", e)
	}
	if s.out.index("oops") != -1 {
		t.Error("error record also went to stdout")
	}
	for _, r := range append(s.out.Records(), s.errOut.Records()...) {
		if r["raw"] != nil {
			t.Errorf("line is not JSON: %q", r["raw"])
		}
	}
}

// At warn level info records are not written (not even "http server
// listening", so the test picks the port).
func TestLogLevelWarn(t *testing.T) {
	addr := "127.0.0.1:" + e2ekit.FreePort(t)
	p := e2ekit.Start(t, e2ekit.Cmd{Path: siteBin, Env: append(e2ekit.BaseEnv(), "LOG_LEVEL=warn", "ADDR="+addr), Ready: "http://" + addr + "/version"})
	s := newSite(p)
	s.addr = addr
	s.get(t, "/log")
	s.errOut.wait(t, "oops")
	if i := s.out.index("hello"); i != -1 {
		t.Errorf("info record written at warn level: %v", s.out.Records())
	}
}

// A bad level is a JSON FATAL record on stderr, like any startup error.
func TestBadLogLevel(t *testing.T) {
	if _, f := startFails(t, "", "log level", "LOG_LEVEL=loud"); !strings.Contains(f.Str("err"), `"loud"`) {
		t.Errorf("record = %v", f)
	}
}

// A configuration error is a JSON FATAL record whatever level it names.
func TestBadConfigBadLogLevel(t *testing.T) {
	if err := configFails(t, "", "LOG_LEVEL=loud", "WORKER_FAIL_MS=x"); !strings.Contains(err, "WorkerFailMS") {
		t.Errorf("err = %q", err)
	}
}

func TestClientIP(t *testing.T) {
	s := start(t, false)
	if got := s.get(t, "/ip", "X-Real-IP", "203.0.113.7"); got != "203.0.113.7" {
		t.Errorf("loopback peer with X-Real-IP: got %q", got)
	}
	if got := s.get(t, "/ip"); got != "" {
		t.Errorf("loopback peer without X-Real-IP: got %q, want empty", got)
	}
	if got := s.get(t, "/ip", "X-Real-IP", "1.2.3.4, 5.6.7.8"); got != "" {
		t.Errorf("X-Real-IP list: got %q, want empty", got)
	}
}

// With an explicit proxy list, the test's loopback connection is not a proxy:
// its forged header is ignored and the peer itself is returned.
func TestClientIPUntrustedPeer(t *testing.T) {
	s := start(t, false, "TRUSTED_PROXIES=10.140.0.5")
	if got := s.get(t, "/ip", "X-Real-IP", "203.0.113.7"); got != "127.0.0.1" {
		t.Errorf("got %q, want the peer 127.0.0.1", got)
	}
	// The access log uses the same resolver as the handler.
	if ip := s.out.wait(t, "access").Str("ip"); ip != "127.0.0.1" {
		t.Errorf("access log ip = %q, want 127.0.0.1", ip)
	}
}

// SIGTERM lets a request in flight finish, stops the server before the
// worker, and exits 0.
func TestGracefulShutdown(t *testing.T) {
	s := start(t, false)
	resp := make(chan string, 1)
	go func() {
		r, err := http.Get("http://" + s.addr + "/slow?ms=500")
		if err != nil {
			resp <- "error: " + err.Error()
			return
		}
		defer r.Body.Close()
		b, _ := io.ReadAll(r.Body)
		resp <- fmt.Sprintf("%d %s", r.StatusCode, b)
	}()
	time.Sleep(100 * time.Millisecond) // the request is in the handler
	s.signal(t, syscall.SIGTERM)

	if got := <-resp; got != "200 ok" {
		t.Errorf("in-flight request = %q, want 200 ok", got)
	}
	st := s.exit(t, 5*time.Second)
	if st.ExitCode() != 0 {
		t.Fatalf("exit code = %d, want 0; stderr %v", st.ExitCode(), s.errOut.Records())
	}
	stopping := s.out.wait(t, "app stopping")
	if !strings.Contains(stopping.Str("reason"), "terminated") {
		t.Errorf("stop reason = %q", stopping.Str("reason"))
	}
	server, worker := s.out.index("http server shutting down"), s.out.index("worker closing")
	if server == -1 || worker == -1 || server > worker {
		t.Errorf("server must stop before the worker: %v", s.out.Records())
	}
	s.out.wait(t, "app stopped")
}

func TestListenError(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	s := start(t, true, "ADDR="+ln.Addr().String())
	st := s.exit(t, 5*time.Second)
	if st.ExitCode() != 1 {
		t.Fatalf("exit code = %d, want 1", st.ExitCode())
	}
	fatal := s.errOut.wait(t, "app failed")
	if fatal.Str("level") != "FATAL" || !strings.Contains(fatal.Str("err"), "address already in use") {
		t.Errorf("fatal record = %v", fatal)
	}
	if s.out.index("worker closing") == -1 {
		t.Error("worker was not stopped")
	}
}

// A part that stops by itself stops the whole program with an error, so
// systemd restarts it.
func TestWorkerFailureStopsProgram(t *testing.T) {
	s := start(t, false, "WORKER_FAIL_MS=200")
	st := s.exit(t, 5*time.Second)
	if st.ExitCode() != 1 {
		t.Fatalf("exit code = %d, want 1", st.ExitCode())
	}
	fatal := s.errOut.wait(t, "app failed")
	if !strings.Contains(fatal.Str("err"), "part 1 stopped by itself: worker failed") {
		t.Errorf("fatal record = %v", fatal)
	}
	s.out.wait(t, "http server shutting down")
}

// While a part hangs in shutdown, a second SIGTERM kills the process at once
// instead of waiting for app's 30s timeout.
func TestSecondSignalKills(t *testing.T) {
	s := start(t, false, "WORKER_STUCK=1")
	s.signal(t, syscall.SIGTERM)
	s.out.wait(t, "worker closing")
	s.signal(t, syscall.SIGTERM)
	st := s.exit(t, 5*time.Second)
	ws, ok := st.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGTERM {
		t.Fatalf("process state = %v, want killed by SIGTERM", st)
	}
}

// The site is built with deploy-tool's stamp, and buildinfo reads it.
func TestBuildinfo(t *testing.T) {
	s := start(t, false)
	if got := s.get(t, "/version"); got != stamp+" "+stamp[:12] {
		t.Errorf("/version = %q", got)
	}
	b := s.out.wait(t, "build")
	if b.Str("commit") != stamp || b.Str("version") != stamp[:12] {
		t.Errorf("build record = %v", b)
	}
}

// Every request gets an ID, in the response and in every record logged for it.
func TestRequestIDAndAccessLog(t *testing.T) {
	s := start(t, false)
	resp, _ := s.do(t, "/log", "User-Agent", "e2e", "X-Real-IP", "203.0.113.7")
	id := resp.Header.Get("X-Request-Id")
	if id == "" {
		t.Fatal("no X-Request-Id in the response")
	}
	if got := s.out.wait(t, "hello").Str("request_id"); got != id {
		t.Errorf("handler record request_id = %q, want %q", got, id)
	}
	if got := s.errOut.wait(t, "oops").Str("request_id"); got != id {
		t.Errorf("error record request_id = %q, want %q", got, id)
	}
	a := s.out.wait(t, "access")
	want := map[string]any{"request_id": id, "method": "GET", "path": "/log", "status": float64(200),
		"ip": "203.0.113.7", "user_agent": "e2e", "logger": "site", "level": "INFO"}
	for k, v := range want {
		if a[k] != v {
			t.Errorf("access %s = %v, want %v", k, a[k], v)
		}
	}

	resp, _ = s.do(t, "/ip", "X-Request-Id", "from-nginx-42")
	if got := resp.Header.Get("X-Request-Id"); got != "from-nginx-42" {
		t.Errorf("incoming request id not kept: %q", got)
	}
}

// A 503 the handler marks with Expected(503) is logged at the access level,
// on stdout. Any other 5xx is an error: an unmarked 503, a 500 after a mark
// for 503, and the 500 of a panic after a mark for 500.
func TestAccessLogExpected(t *testing.T) {
	s := start(t, false)
	resp, _ := s.do(t, "/busy?expected=503")
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("/busy?expected=503 = %d, want 503", resp.StatusCode)
	}
	id := resp.Header.Get("X-Request-Id")
	if a := s.out.wait(t, "access"); a.Str("request_id") != id || a["status"] != float64(503) || a.Str("level") != "INFO" {
		t.Errorf("access record for the expected 503 = %v", a)
	}
	for _, c := range []struct {
		path   string
		status int
	}{
		{"/busy", 503},
		{"/busy?expected=503&code=500", 500},
		{"/busy?expected=500&panic", 500},
	} {
		resp, _ := s.do(t, c.path)
		if resp.StatusCode != c.status {
			t.Fatalf("%s = %d, want %d", c.path, resp.StatusCode, c.status)
		}
		rid := resp.Header.Get("X-Request-Id")
		s.errOut.WaitRecord(t, "ERROR access for "+c.path, 5*time.Second, func(r record) bool {
			return r.Str("msg") == "access" && r.Str("request_id") == rid && r["status"] == float64(c.status) && r.Str("level") == "ERROR"
		})
	}
	for _, r := range s.errOut.Records() {
		if r.Str("request_id") == id {
			t.Errorf("expected 503 logged on stderr: %v", r)
		}
	}
}

// A panicking handler answers 500, is logged with its request ID and stack,
// and the site keeps serving.
func TestPanicRecovered(t *testing.T) {
	s := start(t, false)
	resp, _ := s.do(t, "/panic")
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("/panic = %d, want 500", resp.StatusCode)
	}
	id := resp.Header.Get("X-Request-Id")
	p := s.errOut.wait(t, "panic")
	if p.Str("panic") != "boom" || p.Str("request_id") != id || !strings.Contains(p.Str("stack"), "site/main.go") {
		t.Errorf("panic record = %v", p)
	}
	if a := s.errOut.wait(t, "access"); a["status"] != float64(500) || a.Str("level") != "ERROR" {
		t.Errorf("access record for the panic = %v", a)
	}
	if got := s.get(t, "/ip", "X-Real-IP", "198.51.100.1"); got != "198.51.100.1" {
		t.Errorf("site broken after panic: /ip = %q", got)
	}
}

// A panic after the response started drops the connection instead of
// appending a 500 to the partial body, and the request is logged as aborted.
func TestPanicAfterResponseStarted(t *testing.T) {
	s := start(t, false)
	resp, err := http.Get("http://" + s.addr + "/partial-panic")
	if err != nil {
		t.Fatal(err)
	}
	body, readErr := io.ReadAll(resp.Body)
	resp.Body.Close()
	if readErr == nil {
		t.Errorf("body read completed (%q); want the connection dropped", body)
	}
	if strings.Contains(string(body), "Internal Server Error") {
		t.Errorf("a second response was appended: %q", body)
	}
	if p := s.errOut.wait(t, "panic"); p.Str("panic") != "late" {
		t.Errorf("panic record = %v", p)
	}
	if a := s.errOut.wait(t, "access"); a["aborted"] != true || a.Str("level") != "ERROR" {
		t.Errorf("access record = %v, want ERROR aborted", a)
	}
	if got := s.get(t, "/ip", "X-Real-IP", "198.51.100.1"); got != "198.51.100.1" {
		t.Errorf("site broken after the abort: /ip = %q", got)
	}
}

// Flush reaches the client through AccessLog and Recoverer: the first part
// arrives while the handler is still running.
func TestStreamingThroughMiddleware(t *testing.T) {
	s := start(t, false)
	// The clock starts before the request: without a working Flush, even the
	// headers only arrive when the handler ends, 3s later.
	type result struct {
		status int
		line   string
		err    error
	}
	first := make(chan result, 1)
	go func() {
		resp, err := http.Get("http://" + s.addr + "/stream?ms=3000")
		if err != nil {
			first <- result{err: err}
			return
		}
		defer resp.Body.Close()
		line, err := bufio.NewReader(resp.Body).ReadString('\n')
		first <- result{resp.StatusCode, line, err}
	}()
	select {
	case r := <-first:
		if r.err != nil || r.status != http.StatusOK || r.line != "first\n" {
			t.Fatalf("/stream = %d %q %v", r.status, r.line, r.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("first part not received while the handler runs: Flush did not reach the client")
	}
}

// The access log keeps the path but not the query, which may hold secrets.
func TestAccessLogOmitsQuery(t *testing.T) {
	s := start(t, false)
	s.get(t, "/log?token=secret123")
	a := s.out.wait(t, "access")
	if a.Str("path") != "/log" {
		t.Errorf("access path = %q, want /log", a.Str("path"))
	}
	if _, ok := a["query"]; ok {
		t.Errorf("access has query without WithQuery: %v", a["query"])
	}
	for _, r := range append(s.out.Records(), s.errOut.Records()...) {
		b, _ := json.Marshal(r)
		if strings.Contains(string(b), "secret123") {
			t.Errorf("query value logged: %s", b)
		}
	}
}

// WithQuery logs the query as sent, with the values of the secret parameters
// masked whatever their case or encoding, and a pair that cannot be decoded
// masked whole. A request without a query has no "query".
func TestAccessLogWithQuery(t *testing.T) {
	s := start(t, false, "ACCESS_QUERY=code,state")
	q := "code=QQ1&lang=tw&Code=QQ2&code=QQ3&STATE=QQ4&c%6Fde=QQ5&x=%zzQQ6&y=1;QQ7&%zz=QQ8&z=a%20b&&flag"
	s.get(t, "/log?"+q)
	a := s.out.access(t, "/log")
	if want := "code=***&lang=tw&Code=***&code=***&STATE=***&c%6Fde=***&***&***&***&z=a%20b&&flag"; a.Str("query") != want {
		t.Errorf("access query = %q, want %q", a.Str("query"), want)
	}
	s.get(t, "/ip")
	if b := s.out.access(t, "/ip"); b["query"] != nil {
		t.Errorf("access without a query has query = %v", b["query"])
	}
	for _, r := range append(s.out.Records(), s.errOut.Records()...) {
		if b, _ := json.Marshal(r); strings.Contains(string(b), "QQ") {
			t.Errorf("secret logged: %s", b)
		}
	}
}

// The layout is executed with the page's blocks and the shared partial; asset
// adds the build's version; Vue's {{ }} passes through [[ ]] templates.
func TestViewLayout(t *testing.T) {
	s := start(t, false)
	resp, body := s.do(t, "/view/home?name=Ann")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	for _, want := range []string{
		"<title>Home</title>",
		`<link rel="stylesheet" href="/css/site.css?v=` + stamp[:12] + `">`,
		"<nav>\n  <a href=\"/\">Home</a>",
		"<p>Hello Ann</p>",
		`<span id="vue">{{ count }}</span>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in %s", want, body)
		}
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Errorf("Content-Type = %q", ct)
	}
}

func TestViewEscapes(t *testing.T) {
	s := start(t, false)
	body := s.get(t, "/view/home?name="+url.QueryEscape("<script>alert(1)</script>"))
	if strings.Contains(body, "<script>alert(1)") || !strings.Contains(body, "Hello &lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Errorf("data not escaped: %s", body)
	}
}

// Pages that call base.html themselves, in subdirectories, with {{ }}; a
// page that calls no base renders alone.
func TestViewPageCallsBase(t *testing.T) {
	s := start(t, false)
	body := s.get(t, "/main/profile?name=Bob")
	if !strings.Contains(body, "<main><p>profile of Bob</p></main>") {
		t.Errorf("profile = %q", body)
	}
	body = s.get(t, "/main/signin")
	if strings.TrimSpace(body) != `<form id="signin"></form>` {
		t.Errorf("signin = %q", body)
	}
	// base.html matches Pages too, but a shared file is not a page.
	if resp, body := s.do(t, "/main/base"); resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("shared base.html served as a page: %d %q", resp.StatusCode, body)
	}
}

// A template that fails halfway sends no half page: a plain 500 that is not
// cached and sets no cookie, and an error record with the request's ID. An
// unknown page in /main (no Has check) is a 500 as well.
func TestViewRenderError(t *testing.T) {
	s := start(t, false)
	for _, path := range []string{"/view/broken?cache=1&cookie=1", "/main/nosuchpage"} {
		resp, body := s.do(t, path)
		if resp.StatusCode != http.StatusInternalServerError || strings.Contains(body, "before the error") {
			t.Errorf("%s = %d %q", path, resp.StatusCode, body)
		}
		if cc := resp.Header.Get("Cache-Control"); cc != "no-store" || resp.Header.Get("Set-Cookie") != "" {
			t.Errorf("%s: Cache-Control %q, Set-Cookie %q", path, cc, resp.Header.Get("Set-Cookie"))
		}
		id := resp.Header.Get("X-Request-Id")
		s.errOut.WaitRecord(t, "render failed "+id, 5*time.Second, func(r record) bool {
			return r.Str("msg") == "render failed" && r.Str("request_id") == id
		})
	}
}

// Execute gives a site the page or the error, and nothing else: the site
// sends the same page Render would, or its own error page instead of the
// plain 500, and Execute logs nothing itself.
func TestViewExecute(t *testing.T) {
	s := start(t, false)
	if own, rendered := s.get(t, "/own/home?name=Ann"), s.get(t, "/view/home?name=Ann"); own != rendered || !strings.Contains(own, "<p>Hello Ann</p>") {
		t.Errorf("own = %q, Render = %q", own, rendered)
	}
	for _, path := range []string{"/own/broken", "/own/nosuchpage"} {
		resp, body := s.do(t, path)
		if resp.StatusCode != http.StatusInternalServerError || body != "<h1>our own error page</h1>" {
			t.Errorf("%s = %d %q", path, resp.StatusCode, body)
		}
		id := resp.Header.Get("X-Request-Id")
		s.errOut.WaitRecord(t, "own page failed "+id, 5*time.Second, func(r record) bool {
			return r.Str("msg") == "own page failed" && r.Str("request_id") == id && r.Str("err") != ""
		})
	}
	if r := e2ekit.FindMsg(s.errOut.Records(), "render failed"); r != nil {
		t.Errorf("Execute logged: %v", r)
	}
}

// Has lets a site answer 404 for a page name from the URL, without an error
// record.
func TestViewUnknownPageNotFound(t *testing.T) {
	s := start(t, false)
	resp, _ := s.do(t, "/view/wp-login")
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("status = %d, want 404", resp.StatusCode)
	}
	s.out.wait(t, "access") // the request is over
	if r := e2ekit.FindMsg(s.errOut.Records(), "render failed"); r != nil {
		t.Errorf("unknown page logged an error: %v", r)
	}
}

func TestViewKeepsHeaders(t *testing.T) {
	s := start(t, false)
	resp, _ := s.do(t, "/view/home?nocache=1")
	if cc := resp.Header.Get("Cache-Control"); resp.StatusCode != http.StatusOK || cc != "no-store" {
		t.Errorf("Cache-Control = %q", cc)
	}
}

// A template syntax error, or a file that is not HTML, stops the site at
// startup.
func TestViewSyntaxErrorAtStartup(t *testing.T) {
	for file, want := range map[string]string{
		"bad.html": "bad.html",
		"feed.xml": "feed.xml: not an .html or .htm file",
	} {
		s := start(t, true, "VIEW_BROKEN="+file)
		if st := s.exit(t, 5*time.Second); st.ExitCode() != 1 {
			t.Fatalf("%s: exit code = %d, want 1", file, st.ExitCode())
		}
		if f := s.errOut.wait(t, "views"); f.Str("level") != "FATAL" || !strings.Contains(f.Str("err"), want) {
			t.Errorf("%s: fatal record = %v", file, f)
		}
	}
}

// A file over ParseMultipartForm's memory limit goes to a temporary file, which
// must be gone after the request even though RequestID passes on a copy of it,
// and even when the handler panics after the response started.
func TestUploadTempFileRemoved(t *testing.T) {
	tmp := t.TempDir()
	s := start(t, false, "TMPDIR="+tmp)
	upload := func(query string) (*http.Response, string, error) {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		fw, err := mw.CreateFormFile("file", "big.bin")
		if err != nil {
			t.Fatal(err)
		}
		fw.Write(bytes.Repeat([]byte("x"), 64<<10))
		mw.Close()
		req, err := http.NewRequest("POST", "http://"+s.addr+"/upload"+query, &body)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", mw.FormDataContentType())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, "", err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		return resp, string(b), err
	}
	noneLeft := func() {
		t.Helper()
		// net/http removes it after the response is sent.
		for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			left, err := os.ReadDir(tmp)
			if err != nil {
				t.Fatal(err)
			}
			if len(left) == 0 {
				return
			} else if time.Now().After(deadline) {
				t.Fatalf("temporary files left in TMPDIR: %v", left)
			}
		}
	}

	resp, got, err := upload("")
	if err != nil || resp.StatusCode != http.StatusOK || got != "65536 true" {
		t.Fatalf("POST /upload = %v %q %v, want 200 \"65536 true\" (stored on disk)", resp, got, err)
	}
	noneLeft()

	if _, got, err := upload("?panic"); err == nil || got != "65536 true" {
		t.Fatalf("POST /upload?panic = %q %v, want the body cut off by the abort", got, err)
	}
	noneLeft()
}

// net/http's own errors reach the site's logger at error level (stderr), not
// the log package's default at info.
func TestServerErrorLog(t *testing.T) {
	s := start(t, false)
	s.do(t, "/twice")
	r := s.errOut.WaitRecord(t, "superfluous WriteHeader", 5*time.Second, func(r record) bool {
		return strings.Contains(r.Str("msg"), "superfluous response.WriteHeader")
	})
	if r.Str("level") != "ERROR" || r.Str("addr") != s.addr {
		t.Errorf("record = %v, want level ERROR and addr %s", r, s.addr)
	}
}

// RequestIDTransport sends the request's ID on, so the service called logs
// the same one, whether it came in with the request or RequestID made it.
func TestRequestIDTransport(t *testing.T) {
	s := start(t, false)
	if _, got := s.do(t, "/relay", "X-Request-Id", "trace-me-7"); got != "trace-me-7" {
		t.Errorf("ID seen by the called service = %q, want trace-me-7", got)
	}
	resp, got := s.do(t, "/relay")
	if id := resp.Header.Get("X-Request-Id"); got != id {
		t.Errorf("ID seen by the called service = %q, want this request's %q", got, id)
	}
}

// A connection idle past 60s (nginx's upstream keepalive_timeout) is still
// open: the server keeps it longer than its clients do.
func TestIdleConnectionKept(t *testing.T) {
	t.Parallel()
	s := start(t, false)
	conn, err := net.Dial("tcp", s.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	br := bufio.NewReader(conn)
	get := func() error {
		if _, err := io.WriteString(conn, "GET /version HTTP/1.1\r\nHost: e2e\r\n\r\n"); err != nil {
			return err
		}
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		_, err = io.Copy(io.Discard, resp.Body)
		return err
	}
	if err := get(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(65 * time.Second)
	if err := get(); err != nil {
		t.Fatalf("second request on the connection after 65s idle: %v", err)
	}
}

// StatusRecorder reports the final status, whether the response started, and
// the body size, as the client got them.
func TestStatusRecorder(t *testing.T) {
	s := start(t, false)
	for as, want := range map[string]struct {
		status  int
		written bool
		bytes   int
	}{
		"teapot": {http.StatusTeapot, true, len("short and stout")},
		"":       {http.StatusOK, false, 0}, // nothing written: net/http sends 200
		"hints":  {http.StatusCreated, true, 0},
	} {
		resp, _ := s.do(t, "/recorded?as="+as)
		if resp.StatusCode != want.status {
			t.Errorf("as=%q: client got %d, want %d", as, resp.StatusCode, want.status)
		}
		r := s.out.WaitRecord(t, "recorded as="+as, 5*time.Second, func(r record) bool {
			return r.Str("msg") == "recorded" && r.Str("request_id") == resp.Header.Get("X-Request-Id")
		})
		if r["status"] != float64(want.status) || r["written"] != want.written || r["bytes"] != float64(want.bytes) {
			t.Errorf("as=%q: recorded %v %v %v, want %+v", as, r["status"], r["written"], r["bytes"], want)
		}
	}
}

// A hijacked connection counts as answered (101): AccessLog logs that, and a
// panic after it drops the connection instead of writing a 500 on it.
func TestHijackRecorded(t *testing.T) {
	s := start(t, false)
	// The response is the handler's own, without X-Request-Id; a panicked
	// request is logged at error level, on stderr.
	for q, out := range map[string]stream{"": s.out, "?panic": s.errOut} {
		resp, _ := s.do(t, "/hijack"+q)
		if resp.StatusCode != http.StatusSwitchingProtocols {
			t.Fatalf("/hijack%s = %d, want 101", q, resp.StatusCode)
		}
		a := out.access(t, "/hijack")
		if a["status"] != float64(http.StatusSwitchingProtocols) {
			t.Errorf("/hijack%s access status = %v, want 101", q, a["status"])
		}
	}
	for _, r := range s.errOut.Records() {
		if strings.Contains(r.Str("msg"), "hijacked") {
			t.Errorf("wrote on the hijacked connection: %v", r)
		}
	}
}
