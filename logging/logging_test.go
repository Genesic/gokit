package logging

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
)

func newTest(t *testing.T, level slog.Level) (*slog.Logger, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	var out, errOut bytes.Buffer
	return NewWithWriters(level, &out, &errOut), &out, &errOut
}

// lines decodes each JSON line in b.
func lines(t *testing.T, b *bytes.Buffer) []map[string]any {
	t.Helper()
	var recs []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(b.String()), "\n") {
		if l == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("not JSON: %q: %v", l, err)
		}
		recs = append(recs, m)
	}
	return recs
}

func TestSplitByLevel(t *testing.T) {
	log, out, errOut := newTest(t, slog.LevelDebug)
	log.Debug("d")
	log.Info("i", "k", 1)
	log.Warn("w")
	log.Error("e", "err", "boom")

	o := lines(t, out)
	if len(o) != 3 || o[0]["msg"] != "d" || o[1]["msg"] != "i" || o[2]["msg"] != "w" {
		t.Fatalf("stdout = %v", o)
	}
	if o[1]["k"] != float64(1) {
		t.Errorf("attr k = %v", o[1]["k"])
	}
	e := lines(t, errOut)
	if len(e) != 1 || e[0]["msg"] != "e" || e[0]["level"] != "ERROR" || e[0]["err"] != "boom" {
		t.Fatalf("stderr = %v", e)
	}
}

func TestLevelFilter(t *testing.T) {
	log, out, _ := newTest(t, slog.LevelWarn)
	log.Info("hidden")
	log.Warn("shown")
	if o := lines(t, out); len(o) != 1 || o[0]["msg"] != "shown" {
		t.Fatalf("stdout = %v", o)
	}
}

func TestSourceIsShort(t *testing.T) {
	log, out, _ := newTest(t, slog.LevelInfo)
	log.Info("x")
	src, _ := lines(t, out)[0]["source"].(string)
	if !strings.HasPrefix(src, "logging/logging_test.go:") {
		t.Fatalf("source = %q", src)
	}
}

func TestWithKeepsSplit(t *testing.T) {
	log, out, errOut := newTest(t, slog.LevelInfo)
	log = log.With("req", "abc")
	log.Info("i")
	log.Error("e")
	if lines(t, out)[0]["req"] != "abc" || lines(t, errOut)[0]["req"] != "abc" {
		t.Fatalf("out=%s err=%s", out, errOut)
	}
}

func TestNamed(t *testing.T) {
	log, out, errOut := newTest(t, slog.LevelInfo)
	n := Named(Named(log, "runners").With("k", "v"), "http")
	n.Info("i")
	n.Error("e")

	o := lines(t, out)[0]
	if o[NameKey] != "runners.http" || o["k"] != "v" {
		t.Fatalf("stdout = %v", o)
	}
	if strings.Count(out.String(), `"logger"`) != 1 {
		t.Errorf("logger key repeated: %s", out)
	}
	if lines(t, errOut)[0][NameKey] != "runners.http" {
		t.Errorf("stderr = %s", errOut)
	}
	if src, _ := o["source"].(string); !strings.HasPrefix(src, "logging/logging_test.go:") {
		t.Errorf("source = %q", src)
	}
}

func TestFatal(t *testing.T) {
	code := -1
	saved := exit
	t.Cleanup(func() { exit = saved })
	exit = func(c int) { code = c }

	log, _, errOut := newTest(t, slog.LevelInfo)
	Fatal(log, "dead", "why", "x")
	if code != 1 {
		t.Fatalf("exit code = %d", code)
	}
	e := lines(t, errOut)
	if len(e) != 1 || e[0]["level"] != "FATAL" || e[0]["msg"] != "dead" || e[0]["why"] != "x" {
		t.Fatalf("stderr = %v", e)
	}
	if src, _ := e[0]["source"].(string); !strings.HasPrefix(src, "logging/logging_test.go:") {
		t.Errorf("source = %q, want the caller of Fatal", src)
	}
}

func TestContext(t *testing.T) {
	if FromContext(context.Background()) != slog.Default() {
		t.Error("empty context should give slog.Default()")
	}
	log, _, _ := newTest(t, slog.LevelInfo)
	if FromContext(WithContext(context.Background(), log)) != log {
		t.Error("logger not carried")
	}
}

func TestParseLevel(t *testing.T) {
	for in, want := range map[string]slog.Level{
		"debug": slog.LevelDebug, "INFO": slog.LevelInfo, "": slog.LevelInfo,
		"warn": slog.LevelWarn, "Warning": slog.LevelWarn, "error": slog.LevelError, "fatal": LevelFatal,
	} {
		if got, err := parseLevel(in); err != nil || got != want {
			t.Errorf("parseLevel(%q) = %v, %v", in, got, err)
		}
	}
	if _, err := parseLevel("loud"); err == nil {
		t.Error("parseLevel(loud) should fail")
	}
	if _, err := New("loud"); err == nil {
		t.Error("New(loud) should fail")
	}
}

func TestMask(t *testing.T) {
	if Mask("abcdefghijklmno") != "***" || Mask("abcdefghijklmnop") != "***mnop" {
		t.Fatal(Mask("abcdefghijklmno"), Mask("abcdefghijklmnop"))
	}
}

// Init's logger is slog.Default, at info until SetLevel; a bad name keeps the
// level.
func TestInitSetLevel(t *testing.T) {
	defer slog.SetDefault(slog.Default())
	defer SetLevel("info")
	log := Init()
	ctx := context.Background()
	if slog.Default() != log || !log.Enabled(ctx, slog.LevelInfo) || log.Enabled(ctx, slog.LevelDebug) {
		t.Fatal("not the default at info")
	}
	derived := Named(log, "x")
	if err := SetLevel("warn"); err != nil || derived.Enabled(ctx, slog.LevelInfo) || !derived.Enabled(ctx, slog.LevelWarn) {
		t.Errorf("after SetLevel(warn): %v", err)
	}
	if err := SetLevel("loud"); err == nil || !log.Enabled(ctx, slog.LevelWarn) || log.Enabled(ctx, slog.LevelInfo) {
		t.Errorf("after SetLevel(loud): %v", err)
	}
}

// ContextHandler writes with the context's logger, keeping attributes and
// groups added to it, and its level.
func TestContextHandler(t *testing.T) {
	var buf bytes.Buffer
	ctxLog := slog.New(slog.NewJSONHandler(&buf, nil)).With("request_id", "r1")
	ctx := WithContext(context.Background(), ctxLog)
	l := slog.New(ContextHandler()).With("a", 1).WithGroup("g")
	l.InfoContext(ctx, "hi", "b", 2)
	var got map[string]any
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatalf("%v: %s", err, buf.String())
	}
	g, _ := got["g"].(map[string]any)
	if got["request_id"] != "r1" || got["a"] != float64(1) || g["b"] != float64(2) {
		t.Errorf("record = %s", buf.String())
	}
	if l.Handler().Enabled(WithContext(ctx, slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelError}))), slog.LevelInfo) {
		t.Error("Enabled ignores the context's level")
	}
}
