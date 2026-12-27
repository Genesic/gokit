//go:build unix

package e2ekit_test

import (
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Genesic/gokit/e2ekit"
)

// childOf returns the pid prog's fork mode printed.
func childOf(t testing.TB, line string) int {
	t.Helper()
	pid, err := strconv.Atoi(strings.TrimPrefix(line, "child="))
	if err != nil {
		t.Fatalf("%q", line)
	}
	return pid
}

// A program whose child keeps its output open is still stopped at the end
// of the test without hanging; the child is not e2ekit's to stop.
func TestCloseWithChild(t *testing.T) {
	var pid int
	start := time.Now()
	run(t, func(f *fakeT) {
		p := e2ekit.Start(f, e2ekit.Cmd{Path: prog, Env: []string{"PROG=fork"}})
		pid = childOf(f, p.Stdout.Wait(f, "child=", 5*time.Second, isChild))
	})
	if pid > 0 { // 0 would be this whole process group
		syscall.Kill(pid, syscall.SIGKILL)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("cleanup took %s", d)
	}
}

// Run returns when the program ends, though its child keeps the output
// open.
func TestRunChildKeepsOutput(t *testing.T) {
	start := time.Now()
	r := e2ekit.Run(t, e2ekit.Cmd{Path: prog, Env: []string{"PROG=fork", "FORK_EXIT=1"}, Timeout: 20 * time.Second})
	if r.Code != 0 || !isChild(r.Stdout) {
		t.Fatalf("%+v", r)
	}
	syscall.Kill(childOf(t, strings.TrimSpace(r.Stdout)), syscall.SIGKILL)
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("took %s", d)
	}
}

// Run's timeout holds though the child keeps the output open.
func TestRunTimeoutChild(t *testing.T) {
	start := time.Now()
	f := run(t, func(f *fakeT) {
		e2ekit.Run(f, e2ekit.Cmd{Path: prog, Env: []string{"PROG=fork"}, Timeout: 300 * time.Millisecond})
	})
	if !strings.Contains(f.msg(), "still running after 300ms") || time.Since(start) > 10*time.Second {
		t.Errorf("after %s: %q", time.Since(start), f.msgs)
	}
	if i := strings.Index(f.msg(), "child="); i >= 0 {
		syscall.Kill(childOf(t, strings.Fields(f.msg()[i:])[0]), syscall.SIGKILL)
	}
}

func isChild(s string) bool { return strings.HasPrefix(s, "child=") }

// A program that ended in time is not a timeout, though its child holds the
// output past the deadline.
func TestRunEndedChildPastTimeout(t *testing.T) {
	var r e2ekit.Result
	f := run(t, func(f *fakeT) {
		r = e2ekit.Run(f, e2ekit.Cmd{Path: prog, Env: []string{"PROG=fork", "FORK_EXIT=1"}, Timeout: 500 * time.Millisecond})
	})
	if i := strings.Index(r.Stdout+f.msg(), "child="); i >= 0 {
		syscall.Kill(childOf(t, strings.Fields((r.Stdout + f.msg())[i:])[0]), syscall.SIGKILL)
	}
	if f.failed || r.Code != 0 || !isChild(r.Stdout) {
		t.Errorf("result %+v, msgs %q", r, f.msgs)
	}
}
