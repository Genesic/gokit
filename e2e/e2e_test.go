// Package e2e builds e2e/site, runs it as a real process and checks gokit's
// packages from outside: JSON logs on stdout and stderr, client IPs, graceful
// shutdown on SIGTERM, and exit codes. go test -short skips it.
package e2e

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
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
	build := exec.Command("go", "build", "-o", dir,
		"-ldflags", "-X github.com/Genesic/deploy-tool/buildinfo.stamp=DEPLOY_COMMIT:"+stamp, "./site", "../cmd/minify")
	build.Stdout, build.Stderr = os.Stdout, os.Stderr
	if err := build.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "build:", err)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// record is one log line; raw holds a line that is not JSON.
type record map[string]any

func (r record) str(k string) string { s, _ := r[k].(string); return s }

// stream collects the records of one output of the site.
type stream struct {
	mu   sync.Mutex
	recs []record
	more chan struct{} // closed and replaced on each new record
}

func newStream(r io.Reader) *stream {
	s := &stream{more: make(chan struct{})}
	go func() {
		sc := bufio.NewScanner(r)
		// after a line too long for the scanner (an access log of a long
		// path), keep reading so the site never blocks on a full pipe
		defer io.Copy(io.Discard, r)
		for sc.Scan() {
			var rec record
			if err := json.Unmarshal(sc.Bytes(), &rec); err != nil {
				rec = record{"raw": sc.Text()}
			}
			s.mu.Lock()
			s.recs = append(s.recs, rec)
			close(s.more)
			s.more = make(chan struct{})
			s.mu.Unlock()
		}
	}()
	return s
}

func (s *stream) all() []record {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]record(nil), s.recs...)
}

// wait returns the first record with msg, waiting up to 5s.
func (s *stream) wait(t *testing.T, msg string) record {
	t.Helper()
	return s.waitFor(t, msg, func(r record) bool { return r.str("msg") == msg })
}

// waitFor returns the first record match accepts, waiting up to 5s; what
// describes it in the failure.
func (s *stream) waitFor(t *testing.T, what string, match func(record) bool) record {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		s.mu.Lock()
		for _, r := range s.recs {
			if match(r) {
				s.mu.Unlock()
				return r
			}
		}
		more := s.more
		s.mu.Unlock()
		select {
		case <-more:
		case <-deadline:
			t.Fatalf("no record %q; got %v", what, s.all())
		}
	}
}

// index is the position of the first record with msg, or -1.
func (s *stream) index(msg string) int {
	for i, r := range s.all() {
		if r.str("msg") == msg {
			return i
		}
	}
	return -1
}

type site struct {
	cmd         *exec.Cmd
	out, errOut *stream
	exited      chan struct{}
	addr        string
}

// start runs the site with env added and, unless noWait, waits until it
// listens.
func start(t *testing.T, noWait bool, env ...string) *site {
	t.Helper()
	return startIn(t, "", noWait, env...)
}

// startIn is start with the site's working directory set to dir.
func startIn(t *testing.T, dir string, noWait bool, env ...string) *site {
	t.Helper()
	cmd := exec.Command(siteBin)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	s := &site{cmd: cmd, out: newStream(stdout), errOut: newStream(stderr), exited: make(chan struct{})}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		cmd.Wait() // after the streams hit EOF
		close(s.exited)
	}()
	t.Cleanup(func() {
		cmd.Process.Kill()
		<-s.exited
	})
	if !noWait {
		s.addr = s.out.wait(t, "http server listening").str("addr")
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

// do sends GET path with header pairs and returns the response and its body.
func (s *site) do(t *testing.T, path string, header ...string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest("GET", "http://"+s.addr+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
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
		req.Header.Set(header[i], header[i+1])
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
	if err := s.cmd.Process.Signal(sig); err != nil {
		t.Fatal(err)
	}
}

// exit waits for the process to end and returns its state.
func (s *site) exit(t *testing.T, within time.Duration) *os.ProcessState {
	t.Helper()
	select {
	case <-s.exited:
		return s.cmd.ProcessState
	case <-time.After(within):
		t.Fatalf("site still running after %s; stdout %v stderr %v", within, s.out.all(), s.errOut.all())
		return nil
	}
}

func TestLogging(t *testing.T) {
	s := start(t, false)
	s.get(t, "/log")

	info := s.out.wait(t, "hello")
	if info.str("level") != "INFO" || info.str("logger") != "site.handler" || info.str("path") != "/log" {
		t.Errorf("info record = %v", info)
	}
	if src := info.str("source"); !strings.HasPrefix(src, "site/main.go:") {
		t.Errorf("source = %q, want site/main.go:<line>", src)
	}
	if info.str("time") == "" {
		t.Errorf("no time: %v", info)
	}
	e := s.errOut.wait(t, "oops")
	if e.str("level") != "ERROR" || e.str("logger") != "site.handler" || e.str("err") != "boom" {
		t.Errorf("error record = %v", e)
	}
	if s.out.index("oops") != -1 {
		t.Error("error record also went to stdout")
	}
	for _, r := range append(s.out.all(), s.errOut.all()...) {
		if r["raw"] != nil {
			t.Errorf("line is not JSON: %q", r["raw"])
		}
	}
}

// At warn level info records are not written (not even "http server
// listening", so the test picks the port).
func TestLogLevelWarn(t *testing.T) {
	addr := freeAddr(t)
	s := start(t, true, "LOG_LEVEL=warn", "ADDR="+addr)
	s.addr = addr
	waitListening(t, addr)
	s.get(t, "/log")
	s.errOut.wait(t, "oops")
	if i := s.out.index("hello"); i != -1 {
		t.Errorf("info record written at warn level: %v", s.out.all())
	}
}

func TestBadLogLevel(t *testing.T) {
	s := start(t, true, "LOG_LEVEL=loud")
	st := s.exit(t, 5*time.Second)
	if st.ExitCode() != 1 {
		t.Fatalf("exit code = %d, want 1", st.ExitCode())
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
	if ip := s.out.wait(t, "access").str("ip"); ip != "127.0.0.1" {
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
		t.Fatalf("exit code = %d, want 0; stderr %v", st.ExitCode(), s.errOut.all())
	}
	stopping := s.out.wait(t, "app stopping")
	if !strings.Contains(stopping.str("reason"), "terminated") {
		t.Errorf("stop reason = %q", stopping.str("reason"))
	}
	server, worker := s.out.index("http server shutting down"), s.out.index("worker closing")
	if server == -1 || worker == -1 || server > worker {
		t.Errorf("server must stop before the worker: %v", s.out.all())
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
	if fatal.str("level") != "FATAL" || !strings.Contains(fatal.str("err"), "address already in use") {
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
	if !strings.Contains(fatal.str("err"), "part 1 stopped by itself: worker failed") {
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

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

func waitListening(t *testing.T, addr string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if c, err := net.Dial("tcp", addr); err == nil {
			c.Close()
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal(errors.New("site did not listen on " + addr))
}

// The site is built with deploy-tool's stamp, and buildinfo reads it.
func TestBuildinfo(t *testing.T) {
	s := start(t, false)
	if got := s.get(t, "/version"); got != stamp+" "+stamp[:12] {
		t.Errorf("/version = %q", got)
	}
	b := s.out.wait(t, "build")
	if b.str("commit") != stamp || b.str("version") != stamp[:12] {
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
	if got := s.out.wait(t, "hello").str("request_id"); got != id {
		t.Errorf("handler record request_id = %q, want %q", got, id)
	}
	if got := s.errOut.wait(t, "oops").str("request_id"); got != id {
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
	if p.str("panic") != "boom" || p.str("request_id") != id || !strings.Contains(p.str("stack"), "site/main.go") {
		t.Errorf("panic record = %v", p)
	}
	if a := s.errOut.wait(t, "access"); a["status"] != float64(500) || a.str("level") != "ERROR" {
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
	if p := s.errOut.wait(t, "panic"); p.str("panic") != "late" {
		t.Errorf("panic record = %v", p)
	}
	if a := s.errOut.wait(t, "access"); a["aborted"] != true || a.str("level") != "ERROR" {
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
	if a := s.out.wait(t, "access"); a.str("path") != "/log" {
		t.Errorf("access path = %q, want /log", a.str("path"))
	}
	for _, r := range append(s.out.all(), s.errOut.all()...) {
		b, _ := json.Marshal(r)
		if strings.Contains(string(b), "secret123") {
			t.Errorf("query value logged: %s", b)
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
		s.errOut.waitFor(t, "render failed "+id, func(r record) bool {
			return r.str("msg") == "render failed" && r.str("request_id") == id
		})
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
	for _, r := range s.errOut.all() {
		if r.str("msg") == "render failed" {
			t.Errorf("unknown page logged an error: %v", r)
		}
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
		if f := s.errOut.wait(t, "views"); f.str("level") != "FATAL" || !strings.Contains(f.str("err"), want) {
			t.Errorf("%s: fatal record = %v", file, f)
		}
	}
}
