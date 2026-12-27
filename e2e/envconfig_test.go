package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

// envDir makes a working directory holding the given files.
func envDir(t *testing.T, files map[string]string) string {
	t.Helper()
	m := fstest.MapFS{}
	for name, content := range files {
		m[name] = &fstest.MapFile{Data: []byte(content)}
	}
	dir := t.TempDir()
	if err := os.CopyFS(dir, m); err != nil {
		t.Fatal(err)
	}
	return dir
}

// .env wins over .env_local, which fills what .env leaves out; a variable
// already set wins over both.
func TestEnvFiles(t *testing.T) {
	dir := envDir(t, map[string]string{
		".env":       "SITE_NAME=from-env\n",
		".env_local": "SITE_NAME=from-local\nGREETING=from-local\n",
	})
	if got := startIn(t, dir, false).get(t, "/config"); got != "from-env\nfrom-local" {
		t.Errorf("/config = %q", got)
	}
	if got := startIn(t, dir, false, "SITE_NAME=from-process").get(t, "/config"); got != "from-process\nfrom-local" {
		t.Errorf("/config with SITE_NAME set = %q", got)
	}
}

// Missing files are skipped.
func TestEnvFilesMissing(t *testing.T) {
	dir := envDir(t, map[string]string{".env_local": "GREETING=hi\n"})
	if got := startIn(t, dir, false).get(t, "/config"); got != "\nhi" {
		t.Errorf("/config = %q", got)
	}
}

// ENV_PATH replaces the files.
func TestEnvPath(t *testing.T) {
	dir := envDir(t, map[string]string{
		".env":      "SITE_NAME=from-env\nGREETING=from-env\n",
		"other.env": "SITE_NAME=from-env-path\n",
	})
	s := startIn(t, dir, false, "ENV_PATH="+filepath.Join(dir, "other.env"))
	if got := s.get(t, "/config"); got != "from-env-path\n" {
		t.Errorf("/config = %q", got)
	}
}

// configFails starts the site, expects it to stop with a "config" record, and
// returns its err.
func configFails(t *testing.T, dir string, env ...string) string {
	t.Helper()
	_, f := startFails(t, dir, "config", env...)
	return f.Str("err")
}

// startFails runs the site, expecting it to exit 1 at startup after a FATAL
// record msg on stderr, and returns the site and that record.
func startFails(t *testing.T, dir, msg string, env ...string) (*site, record) {
	t.Helper()
	return startFailsWithin(t, dir, msg, 5*time.Second, env...)
}

// startFailsWithin is startFails with the time the site gets to stop.
func startFailsWithin(t *testing.T, dir, msg string, within time.Duration, env ...string) (*site, record) {
	t.Helper()
	s := startIn(t, dir, true, env...)
	if st := s.exit(t, within); st.ExitCode() != 1 {
		t.Fatalf("exit code = %d, want 1", st.ExitCode())
	}
	f := s.errOut.wait(t, msg)
	if f.Str("level") != "FATAL" {
		t.Errorf("record = %v", f)
	}
	return s, f
}

func TestEnvPathMissing(t *testing.T) {
	err := configFails(t, "", "ENV_PATH=/nonexistent/site.env")
	if !strings.Contains(err, "/nonexistent/site.env") {
		t.Errorf("err = %q", err)
	}
}

// A file that exists but cannot be read stops the site rather than being
// skipped.
func TestEnvFileUnreadable(t *testing.T) {
	dir := envDir(t, map[string]string{".env_local": "GREETING=hi\n"})
	if err := os.Mkdir(filepath.Join(dir, ".env"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := configFails(t, dir); !strings.Contains(err, ".env") {
		t.Errorf("err = %q", err)
	}
}

// A syntax error names the file but not the line, which may hold a password.
func TestEnvSyntaxErrorHidesLine(t *testing.T) {
	dir := envDir(t, map[string]string{".env": "SITE_NAME=x\nPASSWORD hunter2secret\n"})
	err := configFails(t, dir)
	if !strings.Contains(err, ".env") || !strings.Contains(err, "syntax error") || strings.Contains(err, "hunter2") {
		t.Errorf("err = %q", err)
	}
}

// A value that does not parse is named by field, not quoted.
func TestEnvParseErrorHidesValue(t *testing.T) {
	err := configFails(t, "", "WORKER_FAIL_MS=hunter2secret")
	if !strings.Contains(err, "WorkerFailMS") || strings.Contains(err, "hunter2") {
		t.Errorf("err = %q", err)
	}
}

// A "$" in a value is kept, quoted or not: a password like pa$S1word must not
// become "paword".
func TestEnvDollarNotExpanded(t *testing.T) {
	dir := envDir(t, map[string]string{".env": "SITE_NAME=pa$S1word\nGREETING=\"x${SITE_NAME}y\"\n"})
	if got := startIn(t, dir, false).get(t, "/config"); got != "pa$S1word\nx${SITE_NAME}y" {
		t.Errorf("/config = %q", got)
	}
}

// A file named by a ",file" variable that cannot be read is reported by
// variable, not by its path.
func TestEnvFileOptionHidesPath(t *testing.T) {
	err := configFails(t, "", "SECRET_FILE=/nonexistent/hunter2secret")
	if !strings.Contains(err, "SECRET_FILE") || strings.Contains(err, "hunter2") {
		t.Errorf("err = %q", err)
	}
}
