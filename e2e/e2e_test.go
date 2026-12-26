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
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

var siteBin string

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
	siteBin = filepath.Join(dir, "site")
	build := exec.Command("go", "build", "-o", siteBin, "./site")
	build.Stdout, build.Stderr = os.Stdout, os.Stderr
	if err := build.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "build site:", err)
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
	deadline := time.After(5 * time.Second)
	for {
		s.mu.Lock()
		for _, r := range s.recs {
			if r.str("msg") == msg {
				s.mu.Unlock()
				return r
			}
		}
		more := s.more
		s.mu.Unlock()
		select {
		case <-more:
		case <-deadline:
			t.Fatalf("no record %q; got %v", msg, s.all())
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
	cmd := exec.Command(siteBin)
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
	req, err := http.NewRequest("GET", "http://"+s.addr+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s = %d %s", path, resp.StatusCode, b)
	}
	return string(b)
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
