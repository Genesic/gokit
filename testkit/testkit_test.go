package testkit_test

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Genesic/gokit/testkit"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// These tests start real containers: they need Docker, and Atlas for the
// migration checks.

var pg *testkit.Postgres

const compose = "testdata/compose.yml"

func TestMain(m *testing.M) {
	var err error
	if pg, err = testkit.StartPostgres(context.Background(), "postgres:17.12"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	pg.Close()
	os.Exit(code)
}

// fakeT records failures instead of failing the test, so a test can check
// that testkit fails one. Fatal ends the goroutine as testing does.
type fakeT struct {
	testing.TB
	mu       sync.Mutex
	failed   bool
	msgs     []string
	cleanups []func()
}

func (f *fakeT) Helper() {}
func (f *fakeT) Fatal(args ...any) {
	f.fail(fmt.Sprint(args...))
	runtime.Goexit()
}
func (f *fakeT) Fatalf(format string, args ...any) {
	f.fail(fmt.Sprintf(format, args...))
	runtime.Goexit()
}
func (f *fakeT) Errorf(format string, args ...any) { f.fail(fmt.Sprintf(format, args...)) }
func (f *fakeT) fail(msg string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failed = true
	f.msgs = append(f.msgs, msg)
}
func (f *fakeT) Cleanup(fn func()) { f.cleanups = append(f.cleanups, fn) }
func (f *fakeT) msg() string       { return strings.Join(f.msgs, "\n") }

// run calls fn with a fakeT in its own goroutine, then runs its cleanups.
func run(t *testing.T, fn func(f *fakeT)) *fakeT {
	t.Helper()
	f := &fakeT{TB: t}
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn(f)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Minute):
		t.Fatal("fn did not return")
	}
	for i := len(f.cleanups) - 1; i >= 0; i-- {
		f.cleanups[i]()
	}
	return f
}

// loopbackOnly checks that the port of hostport, or of a URL with one,
// answers on 127.0.0.1 and on no other address of this machine, when the
// tests reach it at a loopback address (a local Docker).
func loopbackOnly(t *testing.T, hostport string) {
	t.Helper()
	if u, err := url.Parse(hostport); err == nil && u.Host != "" {
		hostport = u.Host
	}
	host, port, err := net.SplitHostPort(hostport)
	if err != nil {
		t.Fatal(err)
	}
	if ip, err := netip.ParseAddr(host); host != "localhost" && (err != nil || !ip.IsLoopback()) {
		t.Logf("published at %s, not loopback: nothing to check", host)
		return
	}
	c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", port), 5*time.Second)
	if err != nil {
		t.Fatalf("127.0.0.1:%s: %v", port, err)
	}
	c.Close()
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	others := 0
	for _, a := range addrs {
		ip, ok := a.(*net.IPNet)
		if !ok || ip.IP.IsLoopback() || ip.IP.To4() == nil {
			continue
		}
		others++
		if c, err := net.DialTimeout("tcp", net.JoinHostPort(ip.IP.String(), port), 2*time.Second); err == nil {
			c.Close()
			t.Errorf("port %s answers on %s", port, ip.IP)
		}
	}
	if others == 0 {
		t.Log("no address but loopback to check from")
	}
}

func open(t *testing.T, dsn string) *sql.DB {
	t.Helper()
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestPostgres(t *testing.T) {
	t.Parallel()
	var v string
	if err := open(t, pg.DSN).QueryRow("SHOW server_version").Scan(&v); err != nil || !strings.HasPrefix(v, "17.12") {
		t.Errorf("version %q, %v", v, err)
	}
	loopbackOnly(t, pg.DSN)
}

// NewPostgres removes its container when the test ends.
func TestNewPostgresRemoved(t *testing.T) {
	t.Parallel()
	var dsn string
	f := run(t, func(f *fakeT) { dsn = testkit.NewPostgres(f, testkit.ComposeImage(t, compose, "postgres")).DSN })
	if f.failed {
		t.Fatal(f.msgs)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := open(t, dsn).PingContext(ctx); err == nil {
		t.Error("still answering after the test ended")
	}
}

// Each NewDB is a separate empty database, dropped when the test ends.
func TestNewDB(t *testing.T) {
	t.Parallel()
	admin := open(t, pg.DSN)
	exists := func(name string) bool {
		var n int
		admin.QueryRow("SELECT count(*) FROM pg_database WHERE datname = $1", name).Scan(&n)
		return n == 1
	}
	f := run(t, func(f *fakeT) {
		a, b := open(t, pg.NewDB(f, "kit_a")), open(t, pg.NewDB(f, "kit_b"))
		if _, err := a.Exec("CREATE TABLE only_a (id int)"); err != nil {
			t.Error(err)
		}
		if _, err := b.Exec("SELECT 1 FROM only_a"); err == nil {
			t.Error("kit_b sees kit_a's table")
		}
		a.Close()
		b.Close()
		if !exists("kit_a") {
			t.Error("kit_a not created")
		}
	})
	if f.failed || exists("kit_a") || exists("kit_b") {
		t.Errorf("msgs %q, kit_a left %v", f.msgs, exists("kit_a"))
	}
	for _, name := range []string{"Upper", "a-b", "test", "x; DROP DATABASE test"} {
		if f := run(t, func(f *fakeT) { pg.NewDB(f, name) }); !strings.Contains(f.msg(), "want a new lowercase name") {
			t.Errorf("%q: %q", name, f.msgs)
		}
	}
}

func TestValkey(t *testing.T) {
	t.Parallel()
	v := testkit.NewValkey(t, testkit.ComposeImage(t, compose, "valkey"))
	c, err := net.DialTimeout("tcp", v.Addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprint(c, "PING\r\n")
	if line, err := bufio.NewReader(c).ReadString('\n'); line != "+PONG\r\n" {
		t.Errorf("%q %v", line, err)
	}
	loopbackOnly(t, v.Addr)
}

func TestComposeImage(t *testing.T) {
	if got := testkit.ComposeImage(t, compose, "postgres"); got != "postgres:17.12" {
		t.Errorf("%q", got)
	}
	for svc, want := range map[string]string{"app": `no image for service "app"`, "nosuch": `no image for service "nosuch"`} {
		if f := run(t, func(f *fakeT) { testkit.ComposeImage(f, compose, svc) }); !strings.Contains(f.msg(), want) {
			t.Errorf("%s: %q", svc, f.msgs)
		}
	}
	if got, err := testkit.ReadComposeImage(compose, "postgres"); got != "postgres:17.12" || err != nil {
		t.Errorf("ReadComposeImage: %q, %v", got, err)
	}
	for svc, want := range map[string]string{"app": `no image for service "app"`, "nosuch": `no image for service "nosuch"`} {
		if got, err := testkit.ReadComposeImage(compose, svc); got != "" || err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("ReadComposeImage %s: %q, %v", svc, got, err)
		}
	}
	if _, err := testkit.ReadComposeImage("testdata/nosuch.yml", "postgres"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("ReadComposeImage of a missing file: %v", err)
	}
}

// Without Atlas the test fails, not skips.
func TestAtlasMissing(t *testing.T) {
	t.Setenv("E2E_ATLAS", "")
	t.Setenv("PATH", t.TempDir())
	if f := run(t, func(f *fakeT) { testkit.Atlas(f) }); !strings.Contains(f.msg(), "no Atlas binary") {
		t.Errorf("%q", f.msgs)
	}
	if _, err := site.ApplyTo("postgres://unused"); err == nil || !strings.Contains(err.Error(), "no Atlas binary") {
		t.Errorf("ApplyTo = %v", err)
	}
	t.Setenv("E2E_ATLAS", filepath.Join(t.TempDir(), "atlas"))
	if f := run(t, func(f *fakeT) { testkit.Atlas(f) }); !strings.Contains(f.msg(), "E2E_ATLAS") {
		t.Errorf("%q", f.msgs)
	}
	if _, err := site.ApplyTo("postgres://unused"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("ApplyTo with a missing E2E_ATLAS = %v", err)
	}
}

func TestAtlasFromEnv(t *testing.T) {
	bin, err := exec.LookPath("atlas")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("E2E_ATLAS", bin)
	t.Setenv("PATH", t.TempDir())
	if got := testkit.Atlas(t); got != bin {
		t.Errorf("%q", got)
	}
}

var site = testkit.Migrations{Root: "testdata", Env: "test"}

// ApplyTo, for TestMain, returns a failed apply as an error.
func TestApplyToFails(t *testing.T) {
	t.Parallel()
	if n, err := site.ApplyTo("postgres://postgres@127.0.0.1:1/none?sslmode=disable"); err == nil || !strings.Contains(err.Error(), "atlas migrate apply") {
		t.Errorf("apply where no database listens: %d %v", n, err)
	}
}

func TestApply(t *testing.T) {
	t.Parallel()
	dsn := pg.NewDB(t, "kit_apply")
	if n := site.Apply(t, dsn); n != 2 {
		t.Errorf("first apply: %d", n)
	}
	if n, err := site.ApplyTo(dsn); n != 0 || err != nil { // ApplyTo, for TestMain, too
		t.Errorf("second apply: %d %v", n, err)
	}
	var col string
	if err := open(t, dsn).QueryRow("SELECT column_name FROM information_schema.columns WHERE table_name = 'items' AND column_name = 'note'").Scan(&col); err != nil {
		t.Error(err)
	}
}

// Check passes on good migrations, twice in one test too (an atlas.hcl
// whose var.url has no default).
func TestCheck(t *testing.T) {
	t.Parallel()
	abs, _ := filepath.Abs("testdata/models.sql") // models outside Root
	f := run(t, func(f *fakeT) {
		site.Check(f, pg, "models.sql")
		site.Check(f, pg, abs) // again in one run: database names differ
	})
	if f.failed {
		t.Error(f.msg())
	}
}

// copySite copies testdata to a new directory, with edits (path to content;
// "" removes the file), and returns Migrations for it.
func copySite(t *testing.T, edits map[string]string, rehash bool) testkit.Migrations {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS("testdata")); err != nil {
		t.Fatal(err)
	}
	for p, body := range edits {
		if err := os.WriteFile(filepath.Join(dir, p), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if rehash {
		cmd := exec.Command(testkit.Atlas(t), "migrate", "hash", "--dir", "file://migrations")
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}
	return testkit.Migrations{Root: dir, Env: "test"}
}

// A model change without a migration fails.
func TestCheckDrift(t *testing.T) {
	t.Parallel()
	m := copySite(t, map[string]string{"models.sql": `CREATE TABLE "items" ("id" bigserial NOT NULL, "name" text NOT NULL, "note" text NULL, "extra" integer NULL, PRIMARY KEY ("id"));`}, false)
	f := run(t, func(f *fakeT) { m.Check(f, pg, "models.sql") })
	if !strings.Contains(f.msg(), "models.sql and the migrations differ") || !strings.Contains(f.msg(), `ADD COLUMN "extra" integer`) {
		t.Errorf("%q", f.msgs)
	}
}

// The migrations checked are the env's: a dir only the env names is used.
func TestCheckEnvDir(t *testing.T) {
	t.Parallel()
	hcl, err := os.ReadFile("testdata/atlas.hcl")
	if err != nil {
		t.Fatal(err)
	}
	m := copySite(t, map[string]string{"atlas.hcl": strings.Replace(string(hcl), `"file://migrations"`, `"file://db/migrations"`, 1)}, false)
	os.Mkdir(filepath.Join(m.Root, "db"), 0o755)
	if err := os.Rename(filepath.Join(m.Root, "migrations"), filepath.Join(m.Root, "db", "migrations")); err != nil {
		t.Fatal(err)
	}
	os.Mkdir(filepath.Join(m.Root, "migrations"), 0o755) // an empty decoy where the default would look
	if f := run(t, func(f *fakeT) { m.Check(f, pg, "models.sql") }); f.failed {
		t.Error(f.msg())
	}
}

// A migration edited after atlas.sum was made fails.
func TestCheckSum(t *testing.T) {
	t.Parallel()
	m := copySite(t, map[string]string{"migrations/20260102000000_note.sql": `ALTER TABLE "items" ADD COLUMN "note" varchar(10) NULL;`}, false)
	if f := run(t, func(f *fakeT) { m.Check(f, pg, "models.sql") }); !strings.Contains(f.msg(), "migrate validate") || !strings.Contains(f.msg(), "checksum") {
		t.Errorf("%q", f.msgs)
	}
}

// A migration that does not run fails, even with a matching atlas.sum.
func TestCheckBadSQL(t *testing.T) {
	t.Parallel()
	m := copySite(t, map[string]string{"migrations/20260103000000_bad.sql": `ALTER TABLE "nosuch" ADD COLUMN "x" text;`}, true)
	if f := run(t, func(f *fakeT) { m.Check(f, pg, "models.sql") }); !strings.Contains(f.msg(), "migrate validate") {
		t.Errorf("%q", f.msgs)
	}
}

// The migrations must apply with the env production uses, not only with
// flags: an env that does not take var.url fails.
func TestCheckApplyEnv(t *testing.T) {
	t.Parallel()
	hcl, err := os.ReadFile("testdata/atlas.hcl")
	if err != nil {
		t.Fatal(err)
	}
	bad := strings.Replace(string(hcl), "url = var.url", `url = "postgres://nobody@127.0.0.1:1/none?sslmode=disable"`, 1)
	m := copySite(t, map[string]string{"atlas.hcl": bad}, false)
	if f := run(t, func(f *fakeT) { m.Check(f, pg, "models.sql") }); !strings.Contains(f.msg(), "migrate apply") {
		t.Errorf("%q", f.msgs)
	}
}

// An atlas that leaves a child holding its output does not hang the test.
func TestAtlasChildKeepsOutput(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "atlas")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nsleep 15 &\necho 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("E2E_ATLAS", bin)
	start := time.Now()
	if n := site.Apply(t, "postgres://unused"); n != 0 || time.Since(start) > 10*time.Second {
		t.Errorf("%d after %s", n, time.Since(start))
	}
}

// A relative E2E_ATLAS means the file seen from the test, not from Root.
func TestAtlasRelative(t *testing.T) {
	dir, err := os.MkdirTemp(".", "atlas-rel")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	bin := filepath.Join(dir, "atlas") // relative to the package directory
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("E2E_ATLAS", bin)
	if n := site.Apply(t, "postgres://unused"); n != 0 { // Root is testdata
		t.Errorf("%d", n)
	}
}

// MongoDB from a compose file, as re-news runs it; each NewDB is a separate
// database, dropped when the test ends.
func TestMongo(t *testing.T) {
	t.Parallel()
	m := testkit.NewMongo(t, testkit.ComposeImage(t, compose, "mongo"))
	loopbackOnly(t, m.DSN)
	ctx := context.Background()
	admin := connect(t, m.DSN)
	var info bson.M
	if err := admin.Database("admin").RunCommand(ctx, bson.D{{Key: "buildInfo", Value: 1}}).Decode(&info); err != nil || info["version"] != "4.4.10" {
		t.Errorf("version %v, %v", info["version"], err)
	}
	exists := func(name string) bool {
		names, err := admin.ListDatabaseNames(ctx, bson.D{{Key: "name", Value: name}})
		if err != nil {
			t.Fatal(err)
		}
		return len(names) == 1
	}
	var dsnA string
	f := run(t, func(f *fakeT) {
		dsnA = m.NewDB(f, "kit_a")
		a, b := connect(t, dsnA), connect(t, m.NewDB(f, "kit_b"))
		if _, err := a.Database("kit_a").Collection("items").InsertOne(ctx, bson.D{{Key: "x", Value: 1}}); err != nil {
			t.Error(err)
		}
		if n, err := b.Database("kit_b").Collection("items").CountDocuments(ctx, bson.D{}); err != nil || n != 0 {
			t.Errorf("kit_b sees %d items, %v", n, err)
		}
		if !exists("kit_a") {
			t.Error("kit_a not created")
		}
		m.NewDB(f, "kit_b") // twice, still empty
	})
	if !strings.Contains(f.msg(), `NewDB("kit_b"): want a new lowercase name; it is in use`) || exists("kit_a") || exists("kit_b") {
		t.Errorf("msgs %q, kit_a left %v, kit_b left %v", f.msgs, exists("kit_a"), exists("kit_b"))
	}
	if !strings.HasSuffix(dsnA, "/kit_a") {
		t.Errorf("dsn %s", dsnA)
	}
	for _, name := range []string{"Upper", "a.b", "a/b"} {
		if f := run(t, func(f *fakeT) { m.NewDB(f, name) }); !strings.Contains(f.msg(), "want a new lowercase name") {
			t.Errorf("%q: %q", name, f.msgs)
		}
	}
	// system databases are refused by name, whether they exist yet or not
	for _, name := range []string{"admin", "local", "config"} {
		if f := run(t, func(f *fakeT) { m.NewDB(f, name) }); !strings.Contains(f.msg(), "not a MongoDB system database") {
			t.Errorf("%q: %q", name, f.msgs)
		}
	}
	// a database that exists outside NewDB is not handed out
	if _, err := admin.Database("kit_other").Collection("c").InsertOne(ctx, bson.D{}); err != nil {
		t.Fatal(err)
	}
	if f := run(t, func(f *fakeT) { m.NewDB(f, "kit_other") }); !strings.Contains(f.msg(), "in use") {
		t.Errorf("%q", f.msgs)
	}
	if !exists("kit_other") {
		t.Error("NewDB dropped a database it did not give out")
	}
}

func connect(t *testing.T, dsn string) *mongo.Client {
	t.Helper()
	c, err := mongo.Connect(options.Client().ApplyURI(dsn))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Disconnect(context.Background()) })
	return c
}

// NewMongo removes its container when the test ends.
func TestNewMongoRemoved(t *testing.T) {
	t.Parallel()
	var dsn string
	f := run(t, func(f *fakeT) { dsn = testkit.NewMongo(f, testkit.ComposeImage(t, compose, "mongo")).DSN })
	if f.failed {
		t.Fatal(f.msgs)
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	// a plain dial: the driver would retry until its selection timeout
	if c, err := net.DialTimeout("tcp", u.Host, 3*time.Second); err == nil {
		c.Close()
		t.Error("still answering after the test ended")
	}
}
