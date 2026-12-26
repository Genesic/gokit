package envconfig

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type cfg struct {
	Name  string `env:"EC_NAME"`
	Port  int    `env:"EC_PORT" envDefault:"8080"`
	Token string `env:"EC_TOKEN,required"`
}

// clean unsets the variables for this test and restores them after it: Load
// leaves the files' variables set in the process.
func clean(t *testing.T) {
	for _, k := range []string{"ENV_PATH", "EC_NAME", "EC_PORT", "EC_TOKEN"} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
}

func write(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadOrder(t *testing.T) {
	clean(t)
	t.Setenv("EC_TOKEN", "set")
	dir := t.TempDir()
	a := write(t, dir, "a", "EC_NAME=a\nEC_TOKEN=a\n")
	b := write(t, dir, "b", "EC_NAME=b\nEC_PORT=9\n")
	var c cfg
	if err := Load(&c, filepath.Join(dir, "missing"), a, b); err != nil {
		t.Fatal(err)
	}
	if c != (cfg{Name: "a", Port: 9, Token: "set"}) {
		t.Errorf("cfg = %+v", c)
	}
}

func TestLoadDefaultFile(t *testing.T) {
	clean(t)
	t.Chdir(t.TempDir())
	write(t, ".", ".env", "EC_TOKEN=from-dotenv\n")
	var c cfg
	if err := Load(&c); err != nil || c.Token != "from-dotenv" {
		t.Errorf("cfg = %+v, err = %v", c, err)
	}
}

func TestLoadEnvPath(t *testing.T) {
	clean(t)
	dir := t.TempDir()
	t.Setenv("ENV_PATH", write(t, dir, "p", "EC_TOKEN=p\n"))
	var c cfg
	if err := Load(&c, write(t, dir, "f", "EC_NAME=f\n")); err != nil || c.Token != "p" || c.Name != "" {
		t.Errorf("cfg = %+v, err = %v", c, err)
	}
	t.Setenv("ENV_PATH", filepath.Join(dir, "missing"))
	if err := Load(&c); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Errorf("missing ENV_PATH: err = %v", err)
	}
}

func TestErrorsHideSecrets(t *testing.T) {
	clean(t)
	dir := t.TempDir()
	var c cfg
	err := Load(&c, write(t, dir, "bad", "EC_TOKEN hunter2\n"))
	if err == nil || !strings.Contains(err.Error(), "syntax error") || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("syntax: err = %v", err)
	}
	t.Setenv("EC_PORT", "hunter2")
	err = Load(&c, filepath.Join(dir, "missing"))
	if err == nil || strings.Contains(err.Error(), "hunter2") || !strings.Contains(err.Error(), "Port") || !strings.Contains(err.Error(), "EC_TOKEN") {
		t.Errorf("parse: err = %v", err)
	}
}

func TestSafe(t *testing.T) {
	if got := safe(errors.New("hunter2")).Error(); strings.Contains(got, "hunter2") {
		t.Errorf("unknown error kept: %q", got)
	}
}

func TestFileOptionHidesPath(t *testing.T) {
	clean(t)
	t.Setenv("EC_SECRET_FILE", "/run/secrets/hunter2")
	var c struct {
		Secret string `env:"EC_SECRET_FILE,file"`
	}
	err := Load(&c, filepath.Join(t.TempDir(), "missing"))
	if err == nil || strings.Contains(err.Error(), "hunter2") || !strings.Contains(err.Error(), "EC_SECRET_FILE") {
		t.Errorf("err = %v", err)
	}
}
