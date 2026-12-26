package logging

import (
	"context"
	"log/slog"
)

// NameKey is the key of the name Named gives a logger.
const NameKey = "logger"

// Named returns a logger whose records carry name under "logger". Naming a
// named logger joins the names with a dot ("runners.http"), as zap's Named
// does, instead of repeating the key. After WithGroup the name is written
// inside the group.
func Named(logger *slog.Logger, name string) *slog.Logger {
	if h, ok := logger.Handler().(*namedHandler); ok {
		return slog.New(&namedHandler{inner: h.inner, name: h.name + "." + name})
	}
	return slog.New(&namedHandler{inner: logger.Handler(), name: name})
}

type namedHandler struct {
	inner slog.Handler
	name  string
}

func (h *namedHandler) Enabled(ctx context.Context, lv slog.Level) bool {
	return h.inner.Enabled(ctx, lv)
}

func (h *namedHandler) Handle(ctx context.Context, r slog.Record) error {
	r = r.Clone()
	r.AddAttrs(slog.String(NameKey, h.name))
	return h.inner.Handle(ctx, r)
}

func (h *namedHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &namedHandler{inner: h.inner.WithAttrs(attrs), name: h.name}
}

func (h *namedHandler) WithGroup(name string) slog.Handler {
	return &namedHandler{inner: h.inner.WithGroup(name), name: h.name}
}
