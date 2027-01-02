// Package e2ekit runs a site's real programs in tests: build them for this
// machine, start a server on a free port and wait until it answers, or run a
// command once, and show the end of their output when a test fails.
//
//	bin := t.TempDir()
//	if err := e2ekit.Build(bin, e2ekit.BuildOptions{Dir: ".."}, "./cmd/web"); err != nil {
//		t.Fatal(err)
//	}
//	port := e2ekit.FreePort(t)
//	web := e2ekit.Start(t, e2ekit.Cmd{
//		Path:  filepath.Join(bin, "web"),
//		Env:   append(e2ekit.BaseEnv(), "port="+port),
//		Ready: "http://127.0.0.1:" + port + "/ping",
//	})
//
// Run go test with -count=1: go test cannot see that a program it did not
// build has changed, and would report a cached result.
package e2ekit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// BuildOptions are the go build settings.
type BuildOptions struct {
	Dir     string // where go build runs, the module's directory or below; "" is the current directory
	LDFlags string // -ldflags
	Tags    string // -tags
	// Commit is stamped as deploy-tool stamps a deployed build (the full 40
	// characters), for buildinfo.Commit and Version.
	Commit string
}

// Build compiles pkgs with go build into out (a directory), for this machine:
// GOOS and GOARCH in the environment, set for a deploy build, are left out. Each program is named after its package's directory. It
// takes no testing.TB so TestMain can call it.
func Build(out string, o BuildOptions, pkgs ...string) error {
	if len(pkgs) == 0 {
		return errors.New("e2ekit: Build: no packages")
	}
	out, err := filepath.Abs(out)
	if err != nil {
		return err
	}
	args := []string{"build", "-o", out + string(filepath.Separator)}
	ldflags := o.LDFlags
	if o.Commit != "" {
		ldflags = strings.TrimSpace(ldflags + " -X github.com/Genesic/deploy-tool/buildinfo.stamp=DEPLOY_COMMIT:" + o.Commit)
	}
	if ldflags != "" {
		args = append(args, "-ldflags", ldflags)
	}
	if o.Tags != "" {
		args = append(args, "-tags", o.Tags)
	}
	cmd := exec.Command("go", append(args, pkgs...)...)
	cmd.Dir = o.Dir
	// set, not emptied: an empty one falls back to the go env file
	cmd.Env = append(os.Environ(), "GOOS="+runtime.GOOS, "GOARCH="+runtime.GOARCH)
	if b, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("e2ekit: go build %s: %w\n%s", strings.Join(pkgs, " "), err, b)
	}
	return nil
}

// FreePort returns a TCP port on 127.0.0.1 that was free a moment ago.
func FreePort(t testing.TB) string {
	t.Helper()
	port, err := PickFreePort()
	if err != nil {
		t.Fatal(err)
	}
	return port
}

// PickFreePort is FreePort for TestMain, which has no t.
func PickFreePort() (string, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", fmt.Errorf("e2ekit: %w", err)
	}
	defer l.Close()
	_, port, _ := net.SplitHostPort(l.Addr().String())
	return port, nil
}

// BaseEnv returns PATH, HOME and TMPDIR from this environment: enough to run
// a program, while this machine's other settings and secrets stay out of it.
func BaseEnv() []string {
	env := []string{} // never nil: exec reads a nil Env as this whole environment
	for _, k := range []string{"PATH", "HOME", "TMPDIR"} {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return env
}

var unitEnvRe = regexp.MustCompile(`(?m)^Environment=(.+)$`)

// UnitEnv returns the settings of the Environment= lines of a systemd unit,
// so a test runs a program with production's settings and a missing or
// mistyped one shows. Quoted values ("a=b c=d") are not supported.
func UnitEnv(t testing.TB, unit string) []string {
	t.Helper()
	b, err := os.ReadFile(unit)
	if err != nil {
		t.Fatal(err)
	}
	var env []string
	for _, m := range unitEnvRe.FindAllSubmatch(b, -1) {
		v := strings.TrimSpace(string(m[1]))
		if strings.ContainsAny(v, `"'`) || strings.Contains(v, " ") {
			t.Fatalf("%s: Environment=%s: quoted or several settings on one line are not supported", unit, v)
		}
		env = append(env, v)
	}
	if len(env) == 0 {
		t.Fatalf("%s: no Environment= lines", unit)
	}
	return env
}

// Cmd is a program to run.
type Cmd struct {
	Path string
	Args []string
	Dir  string   // working directory; "" is the test's
	Env  []string // the whole environment; nil means BaseEnv()

	// Stdin is the program's input; nil is none (/dev/null). An *os.File is
	// passed as is: to test a program that reads a password from a terminal,
	// open a pty (e.g. github.com/creack/pty), pass its tty here and write to
	// the pty side.
	Stdin io.Reader

	// ExtraFiles are open files the program gets as fds 3, 4, ..., such as a
	// listening socket to test systemd socket activation.
	ExtraFiles []*os.File

	// Ready, for Start, is a URL to GET until it answers 200; "" does not
	// wait. ReadyTimeout defaults to 30s.
	Ready        string
	ReadyTimeout time.Duration

	// Timeout, for Run, bounds the run (default 60s): the program is then
	// killed and the test fails.
	Timeout time.Duration
}

// waitDelay is how long output is still read after the program ends, from
// processes it started that keep its output open.
const waitDelay = time.Second

func (c Cmd) command(ctx context.Context) *exec.Cmd {
	cmd := exec.CommandContext(ctx, c.Path, c.Args...)
	cmd.Dir, cmd.Env, cmd.Stdin, cmd.ExtraFiles = c.Dir, c.Env, c.Stdin, c.ExtraFiles
	if cmd.Env == nil {
		cmd.Env = BaseEnv()
	}
	cmd.WaitDelay = waitDelay
	return cmd
}

// wait is cmd.Wait, with output cut off by WaitDelay not an error.
func wait(cmd *exec.Cmd) error {
	if err := cmd.Wait(); !errors.Is(err, exec.ErrWaitDelay) {
		return err
	}
	return nil
}

// Proc is a started program.
type Proc struct {
	Stdout, Stderr *Lines
	cmd            *exec.Cmd
	exited         chan struct{}
}

// Start starts c and, if c.Ready is set, waits until it answers 200 there;
// the test fails if the program ends or the time runs out first. The program
// is killed when the test ends; if the test failed, the end of its output is
// logged.
func Start(t testing.TB, c Cmd) *Proc {
	t.Helper()
	p, err := StartProc(c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		p.Close()
		if t.Failed() {
			t.Logf("== %s\n%s", p.name(), p.Tail(60))
		}
	})
	return p
}

// StartProc is Start without a test, for TestMain: it returns an error
// (with the end of the output) instead of failing, and Close stops the
// program.
func StartProc(c Cmd) (*Proc, error) {
	cmd := c.command(context.Background())
	p := &Proc{cmd: cmd, exited: make(chan struct{}), Stdout: newLines(), Stderr: newLines()}
	cmd.Stdout, cmd.Stderr = p.Stdout, p.Stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("e2ekit: %w", err)
	}
	go func() {
		wait(cmd)
		p.Stdout.end()
		p.Stderr.end()
		close(p.exited)
	}()
	if c.Ready != "" {
		if err := p.waitReady(c.Ready, c.ReadyTimeout); err != nil {
			p.Close()
			return nil, fmt.Errorf("%w\n%s", err, p.Tail(60))
		}
	}
	return p, nil
}

func (p *Proc) name() string { return filepath.Base(p.cmd.Path) }

func (p *Proc) waitReady(url string, within time.Duration) error {
	if within <= 0 {
		within = 30 * time.Second
	}
	// Its own connections, each closed after one request, apart from the pool
	// the test's requests use: probing through that pool left a connection open,
	// sometimes one that never sent a request, which a server's Shutdown waits
	// for.
	client := &http.Client{Timeout: time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	deadline := time.Now().Add(within)
	for {
		if resp, err := client.Get(url); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		select {
		case <-p.exited:
			return fmt.Errorf("e2ekit: %s ended (%s) before %s answered", p.name(), p.cmd.ProcessState, url)
		case <-time.After(50 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("e2ekit: %s did not answer 200 at %s within %s", p.name(), url, within)
		}
	}
}

// Close kills the program and waits until it has ended. What the program
// started and left running is not killed; its hold on the output is cut off
// after a second.
func (p *Proc) Close() {
	p.cmd.Process.Kill()
	<-p.exited
}

// Tail returns the last n lines of each output, and how the program ended
// if it has.
func (p *Proc) Tail(n int) string {
	state := "running"
	if s, ok := p.Exited(); ok {
		state = s.String()
	}
	return fmt.Sprintf("%s (%s)\nstdout:\n%s\nstderr:\n%s", p.name(), state, p.Stdout.tail(n), p.Stderr.tail(n))
}

// Signal sends sig to the program.
func (p *Proc) Signal(t testing.TB, sig syscall.Signal) {
	t.Helper()
	if err := p.cmd.Process.Signal(sig); err != nil {
		t.Fatal(err)
	}
}

// Exited reports whether the program has ended, and how, without waiting.
func (p *Proc) Exited() (*os.ProcessState, bool) {
	if isClosed(p.exited) {
		return p.cmd.ProcessState, true
	}
	return nil, false
}

// Wait waits up to within for the program to end and returns its state.
func (p *Proc) Wait(t testing.TB, within time.Duration) *os.ProcessState {
	t.Helper()
	select {
	case <-p.exited:
		return p.cmd.ProcessState
	case <-time.After(within):
		t.Fatalf("%s still running after %s", p.name(), within)
		return nil
	}
}

// Result is how a command ended.
type Result struct {
	Code           int // exit code; -1 if killed by a signal
	Stdout, Stderr string
}

// Run runs c to the end, up to c.Timeout, and returns its exit code and
// output. A non-zero exit does not fail the test.
func Run(t testing.TB, c Cmd) Result {
	t.Helper()
	within := c.Timeout
	if within <= 0 {
		within = time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	cmd := c.command(ctx)
	// timed out only if the kill hit the program: Wait can outlast it by
	// WaitDelay while a child holds the output, past the deadline
	timedOut := false
	cmd.Cancel = func() error {
		err := cmd.Process.Kill()
		timedOut = err == nil
		return err
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	err := wait(cmd)
	if timedOut {
		t.Fatalf("%s still running after %s\nstdout:\n%s\nstderr:\n%s", filepath.Base(c.Path), within, tail(stdout.String(), 60), tail(stderr.String(), 60))
	}
	if exit := (*exec.ExitError)(nil); err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	return Result{Code: cmd.ProcessState.ExitCode(), Stdout: stdout.String(), Stderr: stderr.String()}
}

// Lines collects one output of a program, line by line, however long. The
// program never waits on it.
type Lines struct {
	mu      sync.Mutex
	lines   []string
	partial []byte        // the start of a line not ended yet
	more    chan struct{} // closed and replaced on each new line
	eof     chan struct{}
}

func newLines() *Lines { return &Lines{more: make(chan struct{}), eof: make(chan struct{})} }

// Write takes output from the program.
func (l *Lines) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := len(b)
	added := false
	for {
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			break
		}
		l.lines = append(l.lines, string(append(l.partial, b[:i]...)))
		l.partial, b, added = l.partial[:0], b[i+1:], true
	}
	l.partial = append(l.partial, b...)
	if added {
		close(l.more)
		l.more = make(chan struct{})
	}
	return n, nil
}

// end takes the last line, if it has no newline, and marks the end.
func (l *Lines) end() {
	l.mu.Lock()
	if len(l.partial) > 0 {
		l.lines = append(l.lines, string(l.partial))
		l.partial = nil
	}
	close(l.more)
	l.more = make(chan struct{})
	l.mu.Unlock()
	close(l.eof)
}

// All returns the lines so far.
func (l *Lines) All() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.lines...)
}

// Wait returns the first line match accepts, waiting up to within; the test
// fails if none comes, naming what (e.g. "listening").
func (l *Lines) Wait(t testing.TB, what string, within time.Duration, match func(string) bool) string {
	t.Helper()
	deadline := time.After(within)
	for i := 0; ; {
		ended := isClosed(l.eof) // before the scan: every line is in by then
		l.mu.Lock()
		lines, more := l.lines[i:len(l.lines):len(l.lines)], l.more
		l.mu.Unlock()
		// matched unlocked: a match that fails the test, or is slow, holds
		// neither the program nor the cleanup
		for _, s := range lines {
			i++
			if match(s) {
				return s
			}
		}
		if ended {
			t.Fatalf("no line %q before the output ended; got:\n%s", what, l.tail(60))
		}
		select {
		case <-more:
		case <-l.eof:
		case <-deadline:
			t.Fatalf("no line %q within %s; got:\n%s", what, within, l.tail(60))
		}
	}
}

func isClosed(c chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

func (l *Lines) tail(n int) string {
	ls := l.All()
	return strings.Join(ls[max(0, len(ls)-n):], "\n")
}

func tail(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	return strings.Join(lines[max(0, len(lines)-n):], "\n")
}

// Record is one JSON log line, as logging writes them; a line that is not
// JSON is a Record with only "raw", the line.
type Record map[string]any

// Str is the string at key, or "" if there is none.
func (r Record) Str(key string) string {
	s, _ := r[key].(string)
	return s
}

func parseRecord(line string) Record {
	var r Record
	if err := json.Unmarshal([]byte(line), &r); err != nil || r == nil {
		r = Record{"raw": line}
	}
	return r
}

// Records are the lines so far as Records.
func (l *Lines) Records() []Record { return records(l.All()) }

// ParseRecords reads output, such as Run's Result.Stdout, as Records, one a
// line.
func ParseRecords(output string) []Record {
	if output = strings.TrimSuffix(output, "\n"); output == "" {
		return nil
	}
	return records(strings.Split(output, "\n"))
}

func records(lines []string) []Record {
	rs := make([]Record, 0, len(lines))
	for _, line := range lines {
		rs = append(rs, parseRecord(line))
	}
	return rs
}

// FindMsg is the first of rs whose msg is msg, or nil.
func FindMsg(rs []Record, msg string) Record {
	for _, r := range rs {
		if r.Str("msg") == msg {
			return r
		}
	}
	return nil
}

// WaitRecord is Wait for the first Record match accepts.
func (l *Lines) WaitRecord(t testing.TB, what string, within time.Duration, match func(Record) bool) Record {
	t.Helper()
	return parseRecord(l.Wait(t, what, within, func(s string) bool { return match(parseRecord(s)) }))
}

// WaitMsg is WaitRecord for the first Record whose msg is msg.
func (l *Lines) WaitMsg(t testing.TB, msg string, within time.Duration) Record {
	t.Helper()
	return l.WaitRecord(t, msg, within, func(r Record) bool { return r.Str("msg") == msg })
}
