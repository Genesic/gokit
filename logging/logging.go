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

// New returns a separate logger with a fixed level; a program's own logger
// comes from Init and SetLevel. It writes records at level and above to stdout and
// stderr. level is a name parseLevel accepts.
func New(level string) (*slog.Logger, error) {
	lv, err := parseLevel(level)
	if err != nil {
		return nil, err
	}
	return NewWithWriters(lv, os.Stdout, os.Stderr), nil
}

// level is the level of the loggers Init makes, set by SetLevel.
var level slog.LevelVar

// Init makes the program's logger, at info until SetLevel, and makes it
// slog.Default. A program calls it first, so that an error reading its
// configuration (the level among it) is a JSON record on stderr too, then
// SetLevel once the configuration is read.
func Init() *slog.Logger {
	log := NewWithWriters(&level, os.Stdout, os.Stderr)
	slog.SetDefault(log)
	return log
}

// SetLevel sets the level of the loggers Init made, and of those derived from
// them; name is one parseLevel accepts. On an error the level stays as it was.
func SetLevel(name string) error {
	lv, err := parseLevel(name)
	if err != nil {
		return err
	}
	level.Set(lv)
	return nil
}

// NewWithWriters is New with the level given and the two outputs given:
// records below slog.LevelError go to out, the others to errOut. level is a
// slog.Level, or a *slog.LevelVar to change it later.
func NewWithWriters(level slog.Leveler, out, errOut io.Writer) *slog.Logger {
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

// parseLevel parses a level name: debug, info (or ""), warn (or warning),
// error or fatal, in any case.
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
// carries none; Init makes its logger slog.Default, so the fallback writes the
// same format.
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

// ContextHandler returns a slog.Handler that hands each record to the handler
// of FromContext(ctx), the context the record is logged with. It is for
// libraries that take one fixed *slog.Logger but log with the caller's context,
// such as gorm's slog logger: their records then carry the request ID.
func ContextHandler() slog.Handler { return contextHandler{} }

// contextHandler keeps WithAttrs and WithGroup calls and replays them on the
// context's handler for every record, so a ContextHandler made With
// attributes encodes them again each time: fine for gorm, which adds none.
type contextHandler struct {
	with []func(slog.Handler) slog.Handler
}

func (h contextHandler) handler(ctx context.Context) slog.Handler {
	hh := FromContext(ctx).Handler()
	for _, f := range h.with {
		hh = f(hh)
	}
	return hh
}

func (h contextHandler) Enabled(ctx context.Context, lv slog.Level) bool {
	return FromContext(ctx).Handler().Enabled(ctx, lv)
}

func (h contextHandler) Handle(ctx context.Context, r slog.Record) error {
	return h.handler(ctx).Handle(ctx, r)
}

func (h contextHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return h.add(func(hh slog.Handler) slog.Handler { return hh.WithAttrs(attrs) })
}

func (h contextHandler) WithGroup(name string) slog.Handler {
	return h.add(func(hh slog.Handler) slog.Handler { return hh.WithGroup(name) })
}

func (h contextHandler) add(f func(slog.Handler) slog.Handler) contextHandler {
	return contextHandler{with: append(h.with[:len(h.with):len(h.with)], f)}
}
