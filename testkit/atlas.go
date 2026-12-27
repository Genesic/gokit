package testkit

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Atlas returns the Atlas binary: $E2E_ATLAS, or atlas on PATH. The test
// fails without one: a migration check that skips is no check.
func Atlas(t testing.TB) string {
	t.Helper()
	if bin := os.Getenv("E2E_ATLAS"); bin != "" {
		if _, err := os.Stat(bin); err != nil {
			t.Fatalf("testkit: E2E_ATLAS: %v", err)
		}
		// absolute: atlas runs in Migrations.Root, where a relative path
		// would mean another file
		abs, err := filepath.Abs(bin)
		if err != nil {
			t.Fatal(err)
		}
		return abs
	}
	bin, err := exec.LookPath("atlas")
	if err != nil {
		t.Fatal("testkit: no Atlas binary: set E2E_ATLAS or put atlas on PATH")
	}
	return bin
}

// Migrations is a site's Atlas setup: an env of its atlas.hcl with
// url = var.url and a migration dir, as production applies them.
type Migrations struct {
	Root string // the directory of atlas.hcl; "" is the current one
	Env  string
}

// atlasTimeout bounds one atlas run, so a hung one fails the test with its
// output instead of waiting for go test's timeout.
const atlasTimeout = 2 * time.Minute

func (m Migrations) atlas(t testing.TB, bin string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), atlasTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, append(args, "--env", m.Env)...)
	cmd.Dir = m.Root
	cmd.Env = append(os.Environ(), "ATLAS_NO_UPDATE_NOTIFIER=1")
	cmd.WaitDelay = time.Second // a child left holding the output does not hang it
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output() // stdout alone: notices on stderr are not a diff
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil // atlas ended well; only the output was cut off
	}
	if err != nil {
		return strings.TrimSpace(string(out) + "\n" + stderr.String()), err
	}
	return strings.TrimSpace(string(out)), nil
}

// Apply applies the pending migrations to dsn, as a deploy does, and returns
// how many it applied.
func (m Migrations) Apply(t testing.TB, dsn string) int {
	t.Helper()
	return m.apply(t, Atlas(t), dsn)
}

func (m Migrations) apply(t testing.TB, bin, dsn string) int {
	t.Helper()
	out, err := m.atlas(t, bin, "migrate", "apply", "--var", "url="+dsn, "--format", "{{ len .Applied }}")
	if err != nil {
		t.Fatalf("atlas migrate apply: %v\n%s", err, out)
	}
	n, err := strconv.Atoi(out)
	if err != nil {
		t.Fatalf("atlas migrate apply: %q", out)
	}
	return n
}

var checks atomic.Int64

// Check checks the migrations against pg, making empty databases on it:
//   - atlas.sum matches the files and every file replays cleanly;
//   - they apply to an empty database;
//   - they describe the schema in the SQL file models (relative to Root),
//     e.g. the output of a gorm loader: a model change without a migration
//     fails here, and so does a dependency upgrade that changes the DDL
//     generated from the models.
//
// Atlas works in schema public. Run with -count=1: go test cannot see the
// files Atlas reads.
func (m Migrations) Check(t testing.TB, pg *Postgres, models string) {
	t.Helper()
	bin := Atlas(t)
	n := checks.Add(1) // names of its own: Check may run twice in a test, or in parallel tests
	db := func(what string) string { return pg.NewDB(t, fmt.Sprintf("testkit_%s_%d", what, n)) }
	// url is set too, for an atlas.hcl whose var.url has no default
	dev := db("validate") + "&search_path=public"
	if out, err := m.atlas(t, bin, "migrate", "validate", "--var", "url="+dev, "--dev-url", dev); err != nil {
		t.Errorf("atlas migrate validate: %v\n%s", err, out)
	}
	m.apply(t, bin, db("apply"))
	dev = db("diff") + "&search_path=public"
	out, err := m.atlas(t, bin, "schema", "diff", "--var", "url="+dev, "--from", "env://migration.dir", "--to", "file://"+filepath.ToSlash(models),
		"--dev-url", dev, "--format", "{{ sql . }}")
	if err != nil {
		t.Errorf("atlas schema diff: %v\n%s", err, out)
	} else if out != "" {
		t.Errorf("%s and the migrations differ; if the change is meant, make a migration (atlas migrate diff) and commit it. From the migrations to %[1]s:\n%s", models, out)
	}
}
