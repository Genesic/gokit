package e2ekit_test

import (
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Genesic/gokit/e2ekit"
)

var prog string

func TestMain(m *testing.M) {
	flag.Parse()
	dir, err := os.MkdirTemp("", "e2ekit")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	// a deploy build's settings in the environment must not reach the build
	other := "windows"
	if runtime.GOOS == "windows" {
		other = "linux"
	}
	os.Setenv("GOOS", other)
	goenv := filepath.Join(dir, "goenv") // as after go env -w GOOS=... GOARCH=...
	os.WriteFile(goenv, []byte("GOOS="+other+"\nGOARCH=s390x\n"), 0o644)
	os.Setenv("GOENV", goenv)
	err = e2ekit.Build(dir, e2ekit.BuildOptions{LDFlags: "-X main.stamp=s123", Tags: "e2ekit", Commit: commit}, "./testdata/prog")
	os.Unsetenv("GOOS")
	os.Unsetenv("GOENV")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	prog = filepath.Join(dir, "prog")
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// fakeT records failures instead of failing the test, so a test can check
// that e2ekit fails one. Fatal ends the goroutine as testing does.
type fakeT struct {
	testing.TB
	mu       sync.Mutex
	failed   bool
	msgs     []string
	logs     []string
	cleanups []func()
}

func (f *fakeT) Helper() {}
func (f *fakeT) Fatal(args ...any) {
	f.fail(fmt.Sprint(args...))
	runtime.Goexit()
}
func (f *fakeT) Fatalf(format string, args ...any) {
	f.fail(fmt.Sprintf(format, args...))
	runtime.Goexit()
}
func (f *fakeT) fail(msg string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failed = true
	f.msgs = append(f.msgs, msg)
}
func (f *fakeT) Failed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.failed
}
func (f *fakeT) Logf(format string, args ...any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logs = append(f.logs, fmt.Sprintf(format, args...))
}
func (f *fakeT) Cleanup(fn func()) { f.cleanups = append(f.cleanups, fn) }

// run calls fn with a fakeT in its own goroutine, then runs its cleanups, and
// returns it.
func run(t *testing.T, fn func(f *fakeT)) *fakeT {
	t.Helper()
	f := &fakeT{TB: t}
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn(f)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("fn did not return")
	}
	for i := len(f.cleanups) - 1; i >= 0; i-- {
		f.cleanups[i]()
	}
	return f
}

func (f *fakeT) msg() string { return strings.Join(f.msgs, "\n") }

func serve(port string, extra ...string) e2ekit.Cmd {
	return e2ekit.Cmd{
		Path:  prog,
		Env:   append(e2ekit.BaseEnv(), append([]string{"PROG=serve", "PORT=" + port}, extra...)...),
		Ready: "http://127.0.0.1:" + port + "/ping",
	}
}

func ping(port string) int {
	resp, err := http.Get("http://127.0.0.1:" + port + "/ping")
	if err != nil {
		return 0
	}
	resp.Body.Close()
	return resp.StatusCode
}

// commit is the deploy-tool stamp TestMain builds prog with.
const commit = "0123456789abcdef0123456789abcdef01234567"

// Build builds for this machine with the flags given, whatever GOOS and the
// go env file say (TestMain set them), and stamps Commit beside -ldflags.
func TestBuild(t *testing.T) {
	r := e2ekit.Run(t, e2ekit.Cmd{Path: prog, Env: []string{"PROG=build"}})
	if want := "stamp=s123 commit=" + commit + " tagged=true os=" + runtime.GOOS + "\n"; r.Code != 0 || r.Stdout != want {
		t.Errorf("%+v, want %q", r, want)
	}
}

func TestBuildError(t *testing.T) {
	err := e2ekit.Build(t.TempDir(), e2ekit.BuildOptions{}, "./testdata/nosuch")
	if err == nil || !strings.Contains(err.Error(), "nosuch") {
		t.Errorf("err = %v", err)
	}
}

// Start returns once Ready answers 200, not before.
func TestStartWaitsReady(t *testing.T) {
	port := e2ekit.FreePort(t)
	p := e2ekit.Start(t, serve(port, "READY_AFTER=400ms"))
	if code := ping(port); code != 200 {
		t.Errorf("ping right after Start = %d", code)
	}
	if state, ok := p.Exited(); ok {
		t.Errorf("Exited while it runs = %v, true", state)
	}
	p.Stdout.Wait(t, "serving", time.Second, func(s string) bool { return s == "serving" })
	p.Stderr.Wait(t, "on stderr", time.Second, func(s string) bool { return s == "on stderr" })
}

// Start's probes leave no connection open: a server's Shutdown waits for
// one that never sent a request.
func TestStartLeavesNoConnection(t *testing.T) {
	port := e2ekit.FreePort(t)
	e2ekit.Start(t, serve(port, "READY_AFTER=200ms"))
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	got := ""
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		resp, err := client.Get("http://127.0.0.1:" + port + "/conns")
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if got = string(b); got == "1" { // this request's own
			return
		}
	}
	t.Errorf("open connections = %s, want 1", got)
}

// A program that ends before it is ready fails the test at once, not after
// the timeout.
func TestStartEndsBeforeReady(t *testing.T) {
	start := time.Now()
	f := run(t, func(f *fakeT) {
		e2ekit.Start(f, e2ekit.Cmd{Path: prog, Env: []string{"PROG=exit", "EXIT_CODE=3"}, Ready: "http://127.0.0.1:1/ping"})
	})
	if !strings.Contains(f.msg(), "ended (exit status 3) before") {
		t.Errorf("msgs %q", f.msgs)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %s", d)
	}
	// the failure shows the program's output
	if !strings.Contains(f.msg(), "out line") || !strings.Contains(f.msg(), "err line") {
		t.Errorf("msgs %q", f.msgs)
	}
}

// A failing test logs the end of a started program's output.
func TestFailedTestShowsOutput(t *testing.T) {
	port := e2ekit.FreePort(t)
	f := run(t, func(f *fakeT) {
		e2ekit.Start(f, serve(port))
		f.Fatal("the test failed")
	})
	if logs := strings.Join(f.logs, "\n"); !strings.Contains(logs, "serving") || !strings.Contains(logs, "on stderr") {
		t.Errorf("logs %q", f.logs)
	}
}

// StartProc works without a test, for TestMain: it reports, and Close stops.
func TestStartProc(t *testing.T) {
	port := e2ekit.FreePort(t)
	p, err := e2ekit.StartProc(serve(port))
	if err != nil {
		t.Fatal(err)
	}
	if ping(port) != 200 {
		t.Error("not ready")
	}
	if tail := p.Tail(5); !strings.Contains(tail, "(running)") || !strings.Contains(tail, "serving") {
		t.Errorf("tail %q", tail)
	}
	p.Close()
	if ping(port) != 0 {
		t.Error("still answering after Close")
	}
	if tail := p.Tail(5); !strings.Contains(tail, "(signal: killed)") {
		t.Errorf("tail after Close %q", tail)
	}
	_, err = e2ekit.StartProc(e2ekit.Cmd{Path: prog, Env: []string{"PROG=exit", "EXIT_CODE=4"}, Ready: "http://127.0.0.1:1/"})
	if err == nil || !strings.Contains(err.Error(), "exit status 4") || !strings.Contains(err.Error(), "err line") {
		t.Errorf("err = %v", err)
	}
}

func TestStartReadyTimeout(t *testing.T) {
	port := e2ekit.FreePort(t)
	c := serve(port, "READY_AFTER=1h")
	c.ReadyTimeout = 300 * time.Millisecond
	f := run(t, func(f *fakeT) { e2ekit.Start(f, c) })
	if !strings.Contains(f.msg(), "did not answer 200") {
		t.Errorf("msgs %q", f.msgs)
	}
}

// The program is killed when the test ends; a passing test logs nothing.
func TestStartKilledAtCleanup(t *testing.T) {
	port := e2ekit.FreePort(t)
	var p *e2ekit.Proc
	f := run(t, func(f *fakeT) { p = e2ekit.Start(f, serve(port)) })
	if strings.Contains(p.Tail(1), "(running)") {
		t.Error("still running after cleanup")
	}
	if ping(port) != 0 || len(f.logs) != 0 || f.failed {
		t.Errorf("ping %d logs %q msgs %q", ping(port), f.logs, f.msgs)
	}
}

// Env nil is BaseEnv: this environment's other variables stay out.
func TestDefaultEnv(t *testing.T) {
	t.Setenv("E2EKIT_SECRET", "s")
	r := e2ekit.Run(t, e2ekit.Cmd{Path: prog})
	if r.Code != 2 { // no PROG
		t.Fatalf("%+v", r)
	}
	t.Setenv("PROG", "env")
	r = e2ekit.Run(t, e2ekit.Cmd{Path: prog})
	if r.Code != 2 {
		t.Errorf("PROG reached the program: %+v", r)
	}
	r = e2ekit.Run(t, e2ekit.Cmd{Path: prog, Env: append(e2ekit.BaseEnv(), "PROG=env")})
	var keys []string
	for l := range strings.Lines(r.Stdout) {
		k, _, _ := strings.Cut(l, "=")
		keys = append(keys, k)
	}
	for _, k := range keys {
		if !slices.Contains([]string{"PATH", "HOME", "TMPDIR", "PROG"}, k) {
			t.Errorf("%s reached the program", k)
		}
	}
	if !slices.Contains(keys, "PATH") {
		t.Errorf("no PATH: %q", keys)
	}
}

func TestRun(t *testing.T) {
	r := e2ekit.Run(t, e2ekit.Cmd{Path: prog, Env: []string{"PROG=exit", "EXIT_CODE=7"}})
	if r != (e2ekit.Result{Code: 7, Stdout: "out line\n", Stderr: "err line\n"}) {
		t.Errorf("%+v", r)
	}
}

// Stdin reaches the program, and an *os.File is passed as is (a device
// stays one, as a pty would), not copied through a pipe.
func TestStdin(t *testing.T) {
	r := e2ekit.Run(t, e2ekit.Cmd{Path: prog, Env: []string{"PROG=stdin"}, Stdin: strings.NewReader("pw\npw\n")})
	if r.Code != 0 || r.Stdout != "device=false read=\"pw\\npw\\n\"\n" {
		t.Errorf("reader: %+v", r)
	}
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	r = e2ekit.Run(t, e2ekit.Cmd{Path: prog, Env: []string{"PROG=stdin"}, Stdin: null})
	if r.Code != 0 || r.Stdout != "device=true read=\"\"\n" {
		t.Errorf("file: %+v", r)
	}
}

func TestRunTimeout(t *testing.T) {
	f := run(t, func(f *fakeT) {
		e2ekit.Run(f, e2ekit.Cmd{Path: prog, Env: []string{"PROG=sleep"}, Timeout: 300 * time.Millisecond})
	})
	if !strings.Contains(f.msg(), "still running after 300ms") {
		t.Errorf("msgs %q", f.msgs)
	}
}

// A line of any length is read whole, and the program never blocks on it.
func TestLongLine(t *testing.T) {
	p := e2ekit.Start(t, e2ekit.Cmd{Path: prog, Env: []string{"PROG=long"}})
	p.Stdout.Wait(t, "after", 5*time.Second, func(s string) bool { return s == "after" })
	if all := p.Stdout.All(); len(all) != 2 || len(all[0]) != 1<<20 {
		t.Errorf("%d lines, first %d bytes", len(all), len(all[0]))
	}
}

// Waiting for a line from a program that has ended fails at once.
func TestWaitAfterEnd(t *testing.T) {
	start := time.Now()
	f := run(t, func(f *fakeT) {
		p := e2ekit.Start(f, e2ekit.Cmd{Path: prog, Env: []string{"PROG=exit"}})
		p.Stdout.Wait(f, "never", 10*time.Second, func(s string) bool { return s == "never" })
	})
	if !strings.Contains(f.msg(), `no line "never" before the output ended`) || time.Since(start) > 5*time.Second {
		t.Errorf("after %s: %q", time.Since(start), f.msgs)
	}
	// a line written just before the end is still found
	p := e2ekit.Start(t, e2ekit.Cmd{Path: prog, Env: []string{"PROG=exit", "EXIT_CODE=3"}})
	p.Wait(t, 5*time.Second)
	if state, ok := p.Exited(); !ok || state.ExitCode() != 3 {
		t.Errorf("Exited after Wait = %v, %v", state, ok)
	}
	p.Stderr.Wait(t, "err line", time.Second, func(s string) bool { return s == "err line" })
}

func TestUnitEnv(t *testing.T) {
	dir := t.TempDir()
	unit := filepath.Join(dir, "site.service")
	os.WriteFile(unit, []byte("[Service]\nEnvironment=port=8080\nExecStart=/srv/site\nEnvironment=log_level=info\n#Environment=off=1\n"), 0o644)
	if got := e2ekit.UnitEnv(t, unit); !slices.Equal(got, []string{"port=8080", "log_level=info"}) {
		t.Errorf("%q", got)
	}
	for body, want := range map[string]string{
		"[Service]\nExecStart=/srv/site\n":     "no Environment=",
		"[Service]\nEnvironment=\"a=b c=d\"\n": "not supported",
		"[Service]\nEnvironment=a=b c=d\n":     "not supported",
	} {
		os.WriteFile(unit, []byte(body), 0o644)
		f := run(t, func(f *fakeT) { e2ekit.UnitEnv(f, unit) })
		if !strings.Contains(f.msg(), want) {
			t.Errorf("%q: %q", body, f.msgs)
		}
	}
}

// A last line without a newline is kept.
func TestLastLineNoNewline(t *testing.T) {
	p := e2ekit.Start(t, e2ekit.Cmd{Path: prog, Env: []string{"PROG=nonl"}})
	p.Wait(t, 5*time.Second)
	if got := p.Stdout.All(); !slices.Equal(got, []string{"first", "last"}) {
		t.Errorf("%q", got)
	}
}

// A match that fails the test does not hang its cleanup, and the program can
// still write meanwhile.
func TestMatchFails(t *testing.T) {
	port := e2ekit.FreePort(t)
	start := time.Now()
	f := run(t, func(f *fakeT) {
		p := e2ekit.Start(f, serve(port))
		p.Stdout.Wait(f, "anything", 5*time.Second, func(s string) bool {
			f.Fatal("match failed on " + s)
			return false
		})
	})
	if !strings.Contains(f.msg(), "match failed on serving") || time.Since(start) > 10*time.Second {
		t.Errorf("after %s: %q", time.Since(start), f.msgs)
	}
}

// With none of PATH, HOME and TMPDIR set, the program still gets nothing of
// this environment.
func TestBaseEnvEmpty(t *testing.T) {
	for _, k := range []string{"PATH", "HOME", "TMPDIR"} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
	t.Setenv("PROG", "env")
	t.Setenv("E2EKIT_SECRET", "s")
	if r := e2ekit.Run(t, e2ekit.Cmd{Path: prog, Env: e2ekit.BaseEnv()}); r.Code != 2 || strings.Contains(r.Stdout, "E2EKIT_SECRET") {
		t.Errorf("the program got this environment: %+v", r)
	}
}

// Lines reads JSON log lines as Records; other lines keep their text in raw.
func TestRecords(t *testing.T) {
	p := e2ekit.Start(t, e2ekit.Cmd{Path: prog, Env: []string{"PROG=json"}})
	if r := p.Stdout.WaitMsg(t, "oops", 5*time.Second); r.Str("err") != "boom" || r.Str("level") != "ERROR" {
		t.Errorf("oops: %v", r)
	}
	r := p.Stdout.WaitRecord(t, "n is 1", 5*time.Second, func(r e2ekit.Record) bool { return r["n"] == 1.0 })
	if r.Str("msg") != "start" || r.Str("n") != "" || r.Str("nosuch") != "" {
		t.Errorf("start: %v", r)
	}
	rs := p.Stdout.Records()
	if len(rs) != 4 || rs[1].Str("raw") != "plain text" || rs[2].Str("raw") != "null" || rs[0].Str("raw") != "" {
		t.Errorf("records %v", rs)
	}
	f := run(t, func(f *fakeT) { p.Stdout.WaitMsg(f, "nosuch", 5*time.Second) })
	if !strings.Contains(f.msg(), `no line "nosuch" before the output ended`) {
		t.Errorf("msgs %q", f.msgs)
	}
}

// Run's output reads as Records the way Lines does.
func TestParseRecords(t *testing.T) {
	r := e2ekit.Run(t, e2ekit.Cmd{Path: prog, Env: []string{"PROG=json"}})
	rs := e2ekit.ParseRecords(r.Stdout)
	if len(rs) != 4 || rs[1].Str("raw") != "plain text" || rs[2].Str("raw") != "null" {
		t.Errorf("records %v", rs)
	}
	if e2ekit.FindMsg(rs, "oops").Str("err") != "boom" || e2ekit.FindMsg(rs, "nosuch") != nil {
		t.Errorf("FindMsg on %v", rs)
	}
	if rs := e2ekit.ParseRecords(""); len(rs) != 0 {
		t.Errorf("no output: %v", rs)
	}
	if rs := e2ekit.ParseRecords("a\n\nb"); len(rs) != 3 || rs[1].Str("raw") != "" {
		t.Errorf("blank line: %v", rs)
	}
}

// PickFreePort, for TestMain, gives a port that can be listened on.
func TestPickFreePort(t *testing.T) {
	port, err := e2ekit.PickFreePort()
	if n, _ := strconv.Atoi(port); err != nil || n <= 0 {
		t.Fatalf("PickFreePort = %q, %v", port, err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:"+port)
	if err != nil {
		t.Fatalf("port %s: %v", port, err)
	}
	l.Close()
}
