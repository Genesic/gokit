// Package app runs a program's long-running parts (HTTP servers, workers,
// watchers) together and stops them together.
package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Genesic/gokit/logging"
)

// DefaultShutdownTimeout is how long Run waits for all parts to stop. It is
// longer than httpserver.ShutdownTimeout, so a server draining its
// requests finishes first.
const DefaultShutdownTimeout = 30 * time.Second

// Func is one long-running part. It must return soon after ctx is cancelled;
// returning nil then is a clean stop (so is returning ctx.Err()). Returning
// earlier, even nil, means the part stopped by itself and makes Run stop the
// program with an error.
type Func func(ctx context.Context) error

// Run starts every fn at once, each with its own context carrying
// ctx's values. It stops them on SIGINT or SIGTERM, when ctx is cancelled, or
// when any fn returns. Parts are stopped one at a time in the order given
// (the first listed is stopped first): Run cancels a part's context and waits
// for it to return before stopping the next, so e.g. an HTTP server can stop
// taking requests before the worker that flushes their counts.
//
// It returns nil after a stop by signal or ctx in which every part returned
// cleanly. Otherwise it returns every error, joined: a part's error, a part
// that returned before being stopped, or parts still running after
// DefaultShutdownTimeout (Run then returns without waiting for them).
func Run(ctx context.Context, fns ...Func) error {
	return run(ctx, DefaultShutdownTimeout, fns...)
}

func run(ctx context.Context, timeout time.Duration, fns ...Func) error {
	log := logging.FromContext(ctx)
	sigCtx, stopSignals := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stopSignals()

	type part struct {
		cancel context.CancelFunc
		done   chan struct{}
		err    error
	}
	parts := make([]*part, len(fns))
	exited := make(chan int, len(fns))
	// Only Run stops a part. cancelAll releases parts still running when Run
	// gives up on them.
	base, cancelAll := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelAll()
	for i, fn := range fns {
		pctx, cancel := context.WithCancel(base)
		p := &part{cancel: cancel, done: make(chan struct{})}
		parts[i] = p
		go func() {
			defer close(p.done)
			p.err = fn(pctx)
			exited <- i
		}()
	}

	var errs []error
	early := -1 // the part whose return started the stop
	select {
	case <-sigCtx.Done():
		log.Info("app stopping", "reason", context.Cause(sigCtx).Error())
	case i := <-exited:
		early = i
		err := parts[i].err
		if err == nil {
			err = errors.New("returned nil before shutdown")
		}
		err = fmt.Errorf("app: part %d stopped by itself: %w", i, err)
		log.Error("app stopping", "err", err)
		errs = append(errs, err)
	}
	// A second SIGINT or SIGTERM now kills the process at once, for a part that
	// does not stop.
	stopSignals()

	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for i, p := range parts {
		p.cancel()
		select {
		case <-p.done:
		case <-deadline.C:
			return errors.Join(append(errs, fmt.Errorf("app: part %d still running after %s", i, timeout))...)
		}
		if i != early && p.err != nil && !errors.Is(p.err, context.Canceled) {
			errs = append(errs, fmt.Errorf("app: part %d: %w", i, p.err))
		}
	}
	return errors.Join(errs...)
}

// WithClose adapts a part that is stopped by calling close instead of by
// cancelling its context, such as a worker with Process and Close. run gets a
// context that is never cancelled; when Run stops the part, close is called and
// the part ends once run returns. An early return of run stops the program, as
// for any Func.
func WithClose(run func(ctx context.Context) error, close func(ctx context.Context) error) Func {
	return func(ctx context.Context) error {
		errCh := make(chan error, 1)
		go func() { errCh <- run(context.WithoutCancel(ctx)) }()
		select {
		case err := <-errCh:
			return err
		case <-ctx.Done():
		}
		closeErr := close(context.WithoutCancel(ctx))
		return errors.Join(<-errCh, closeErr)
	}
}
