package app

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// recorder notes the order in which parts return.
type recorder struct {
	mu    sync.Mutex
	order []int
}

func (r *recorder) add(i int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.order = append(r.order, i)
}

func (r *recorder) get() []int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]int(nil), r.order...)
}

// waiter returns when its ctx is cancelled, after delay.
func waiter(r *recorder, i int, delay time.Duration) Func {
	return func(ctx context.Context) error {
		<-ctx.Done()
		time.Sleep(delay)
		r.add(i)
		return nil
	}
}

func runT(t *testing.T, ctx context.Context, timeout time.Duration, fns ...Func) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- run(ctx, timeout, fns...) }()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return")
		return nil
	}
}

func TestStopsInOrderOnCancel(t *testing.T) {
	var r recorder
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// Part 0 is slow to stop; part 1 must not be stopped before it returns.
	err := runT(t, ctx, time.Second, waiter(&r, 0, 50*time.Millisecond), waiter(&r, 1, 0), waiter(&r, 2, 0))
	if err != nil {
		t.Fatalf("Run = %v, want nil", err)
	}
	if got := r.get(); !slices.Equal(got, []int{0, 1, 2}) {
		t.Fatalf("stop order = %v, want [0 1 2]", got)
	}
}

func TestStopsOnSignal(t *testing.T) {
	var r recorder
	kill := func(ctx context.Context) error {
		// Run listens for signals before starting any part.
		if err := syscall.Kill(syscall.Getpid(), syscall.SIGTERM); err != nil {
			return err
		}
		<-ctx.Done()
		return ctx.Err() // a clean stop too
	}
	if err := runT(t, context.Background(), time.Second, kill, waiter(&r, 1, 0)); err != nil {
		t.Fatalf("Run = %v, want nil", err)
	}
	if got := r.get(); len(got) != 1 {
		t.Fatalf("parts stopped = %v", got)
	}
}

func TestPartReturningNilEarlyIsAnError(t *testing.T) {
	var r recorder
	early := func(ctx context.Context) error { return nil }
	err := runT(t, context.Background(), time.Second, waiter(&r, 0, 0), early, waiter(&r, 2, 0))
	if err == nil || !strings.Contains(err.Error(), "part 1 stopped by itself") {
		t.Fatalf("Run = %v, want part 1 stopped by itself", err)
	}
	if got := r.get(); len(got) != 2 {
		t.Fatalf("other parts stopped = %v, want both", got)
	}
}

func TestPartErrorIsReturnedOnce(t *testing.T) {
	boom := errors.New("listen: address in use")
	var r recorder
	err := runT(t, context.Background(), time.Second,
		func(ctx context.Context) error { return boom },
		waiter(&r, 1, 0))
	if !errors.Is(err, boom) {
		t.Fatalf("Run = %v, want %v", err, boom)
	}
	if n := strings.Count(err.Error(), boom.Error()); n != 1 {
		t.Fatalf("error reported %d times: %v", n, err)
	}
}

func TestErrorWhileStoppingIsReturned(t *testing.T) {
	flush := errors.New("flush failed")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := runT(t, ctx, time.Second, func(ctx context.Context) error {
		<-ctx.Done()
		return flush
	})
	if !errors.Is(err, flush) {
		t.Fatalf("Run = %v, want %v", err, flush)
	}
}

func TestTimeout(t *testing.T) {
	stuck := make(chan struct{})
	defer close(stuck)
	var r recorder
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	err := runT(t, ctx, 20*time.Millisecond,
		func(ctx context.Context) error { <-stuck; return nil }, // ignores ctx
		waiter(&r, 1, 0))
	if err == nil || !strings.Contains(err.Error(), "part 0 still running") {
		t.Fatalf("Run = %v, want part 0 still running", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("Run took %s", d)
	}
}

type key struct{}

func TestPartsGetContextValues(t *testing.T) {
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), key{}, "v"))
	cancel()
	got := make(chan any, 1)
	err := runT(t, ctx, time.Second, func(ctx context.Context) error {
		got <- ctx.Value(key{})
		<-ctx.Done()
		return nil
	})
	if err != nil || <-got != "v" {
		t.Fatalf("Run = %v", err)
	}
}

func TestWithClose(t *testing.T) {
	var (
		mu          sync.Mutex
		events      []string
		runCtxAlive = true
	)
	note := func(e string) { mu.Lock(); events = append(events, e); mu.Unlock() }
	stop := make(chan struct{})
	part := WithClose(
		func(ctx context.Context) error {
			<-stop
			mu.Lock()
			runCtxAlive = ctx.Err() == nil
			mu.Unlock()
			note("run returned")
			return nil
		},
		func(ctx context.Context) error {
			note("close")
			close(stop)
			return nil
		})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := runT(t, ctx, time.Second, part); err != nil {
		t.Fatalf("Run = %v, want nil", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(events) != 2 || events[0] != "close" || events[1] != "run returned" {
		t.Fatalf("events = %v", events)
	}
	if !runCtxAlive {
		t.Error("run's context was cancelled; it must only be stopped by close")
	}
}

func TestWithCloseEarlyReturn(t *testing.T) {
	boom := errors.New("consumer died")
	part := WithClose(
		func(ctx context.Context) error { return boom },
		func(ctx context.Context) error { t.Error("close called"); return nil })
	if err := runT(t, context.Background(), time.Second, part); !errors.Is(err, boom) {
		t.Fatalf("Run = %v, want %v", err, boom)
	}
}
