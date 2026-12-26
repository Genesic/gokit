// Package logging builds the JSON slog logger shared by the sites and carries
// it in a context.
//
// Records below error go to stdout and error and above go to stderr, one JSON
// object per line, for journald. Each record has time, level, msg and source
// (the caller's directory and file, e.g. "user/login.go:42"); a logger made by
// Named adds "logger".
package logging

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// LevelFatal is the level of records written by Fatal.
const LevelFatal = slog.Level(12)

// New returns a logger that writes records at level and above to stdout and
// stderr. level is debug, info, warn (or warning), error or fatal, in any case.
func New(level string) (*slog.Logger, error) {
	lv, err := parseLevel(level)
	if err != nil {
		return nil, err
	}
	return NewWithWriters(lv, os.Stdout, os.Stderr), nil
}

// NewWithWriters is New with the level parsed and the two outputs given:
// records below slog.LevelError go to out, the others to errOut.
func NewWithWriters(level slog.Level, out, errOut io.Writer) *slog.Logger {
	opts := &slog.HandlerOptions{
		AddSource:   true,
		Level:       level,
		ReplaceAttr: replaceAttr,
	}
	return slog.New(&splitHandler{
		out: slog.NewJSONHandler(out, opts),
		err: slog.NewJSONHandler(errOut, opts),
	})
}

// parseLevel parses the level names New accepts.
func parseLevel(s string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return slog.LevelDebug, nil
	case "info", "":
		return slog.LevelInfo, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	case "fatal":
		return LevelFatal, nil
	}
	return 0, fmt.Errorf("logging: unknown level %q", s)
}

type contextKey struct{}

// WithContext returns a copy of ctx that carries logger.
func WithContext(ctx context.Context, logger *slog.Logger) context.Context {
	return context.WithValue(ctx, contextKey{}, logger)
}

// FromContext returns the logger ctx carries, or slog.Default() when it
// carries none. Programs should call slog.SetDefault with the logger from New
// at startup, so that the fallback writes the same format.
func FromContext(ctx context.Context) *slog.Logger {
	if logger, ok := ctx.Value(contextKey{}).(*slog.Logger); ok {
		return logger
	}
	return slog.Default()
}

// Fatal logs msg and args at LevelFatal and exits with status 1. The source is
// the caller of Fatal.
func Fatal(logger *slog.Logger, msg string, args ...any) {
	ctx := context.Background()
	if logger.Enabled(ctx, LevelFatal) {
		var pcs [1]uintptr
		runtime.Callers(2, pcs[:]) // skip runtime.Callers and Fatal
		r := slog.NewRecord(time.Now(), LevelFatal, msg, pcs[0])
		r.Add(args...)
		_ = logger.Handler().Handle(ctx, r)
	}
	exit(1)
}

// exit is a variable so the test can stop Fatal from exiting.
var exit = os.Exit

// Mask hides all of s but its last four bytes, for logging secrets such as
// API keys. Strings shorter than 16 bytes are hidden completely, so that the
// tail never shows a large part of a short secret.
func Mask(s string) string {
	if len(s) < 16 {
		return "***"
	}
	return "***" + s[len(s)-4:]
}

func replaceAttr(groups []string, a slog.Attr) slog.Attr {
	if len(groups) != 0 {
		return a
	}
	switch a.Key {
	case slog.LevelKey:
		if lv, ok := a.Value.Any().(slog.Level); ok && lv == LevelFatal {
			a.Value = slog.StringValue("FATAL")
		}
	case slog.SourceKey:
		if src, ok := a.Value.Any().(*slog.Source); ok {
			a.Value = slog.StringValue(filepath.Base(filepath.Dir(src.File)) + "/" +
				filepath.Base(src.File) + ":" + strconv.Itoa(src.Line))
		}
	}
	return a
}

// splitHandler sends records below error to out and the rest to err.
type splitHandler struct {
	out, err slog.Handler
}

func (h *splitHandler) Enabled(ctx context.Context, lv slog.Level) bool {
	return h.out.Enabled(ctx, lv) // both share the same options
}

func (h *splitHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Level >= slog.LevelError {
		return h.err.Handle(ctx, r)
	}
	return h.out.Handle(ctx, r)
}

func (h *splitHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &splitHandler{out: h.out.WithAttrs(attrs), err: h.err.WithAttrs(attrs)}
}

func (h *splitHandler) WithGroup(name string) slog.Handler {
	return &splitHandler{out: h.out.WithGroup(name), err: h.err.WithGroup(name)}
}
