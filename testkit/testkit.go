// Package testkit starts throwaway PostgreSQL, MongoDB and Valkey in Docker
// (with testcontainers) for a site's tests, and checks its Atlas migrations.
//
// Images are given by the site, the same as production's; ComposeImage reads
// one from a docker-compose file so the two cannot drift:
//
//	pg := testkit.NewPostgres(t, testkit.ComposeImage(t, "../infra/docker-compose.yaml", "postgres"))
//	testkit.Migrations{Root: "..", Env: "whocall"}.Apply(t, pg.DSN)
//
// Run with -count=1: go test cannot see what Docker and Atlas read.
//
// Containers are removed when the test (or, with StartPostgres in TestMain,
// the package) ends, and by testcontainers' reaper if the test process dies.
// It is a module of its own so its Docker dependencies stay out of gokit.
package testkit

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib" // database/sql driver "pgx"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
	"go.yaml.in/yaml/v3"
)

const startTimeout = 2 * time.Minute

// Postgres is a running PostgreSQL.
type Postgres struct {
	// DSN is a URL of database "test" as a superuser.
	DSN string
	c   *tcpostgres.PostgresContainer
	db  *sql.DB // for NewDB
}

// StartPostgres starts PostgreSQL from image; Close removes it. For TestMain;
// tests use NewPostgres.
func StartPostgres(ctx context.Context, image string) (*Postgres, error) {
	ctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	c, err := tcpostgres.Run(ctx, image,
		tcpostgres.WithDatabase("test"), tcpostgres.WithUsername("test"), tcpostgres.WithPassword("test"),
		tcpostgres.BasicWaitStrategies())
	if err != nil {
		testcontainers.TerminateContainer(c) // nil-safe; one that started but never got ready
		return nil, fmt.Errorf("testkit: start %s: %w", image, err)
	}
	p := &Postgres{c: c}
	if p.DSN, err = c.ConnectionString(ctx, "sslmode=disable"); err == nil {
		if p.db, err = sql.Open("pgx", p.DSN); err == nil {
			err = p.db.PingContext(ctx)
		}
	}
	if err != nil {
		p.Close()
		return nil, fmt.Errorf("testkit: %s: %w", image, err)
	}
	return p, nil
}

// NewPostgres starts PostgreSQL from image for the test; the test fails if it
// cannot.
func NewPostgres(t testing.TB, image string) *Postgres {
	t.Helper()
	p, err := StartPostgres(context.Background(), image)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := p.Close(); err != nil {
			t.Error(err)
		}
	})
	return p
}

// Close removes the container.
func (p *Postgres) Close() error {
	if p.db != nil {
		p.db.Close()
	}
	return testcontainers.TerminateContainer(p.c)
}

var dbName = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

// NewDB creates an empty database name, dropped when the test ends, and
// returns its URL: a fresh schema for one test, or a dev database for Atlas.
func (p *Postgres) NewDB(t testing.TB, name string) string {
	t.Helper()
	if !dbName.MatchString(name) || name == "test" {
		t.Fatalf("testkit: NewDB(%q): want a new lowercase name", name)
	}
	if _, err := p.db.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatalf("testkit: create database %s: %v", name, err)
	}
	t.Cleanup(func() { p.db.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)") })
	return dbURL(t, p.DSN, name)
}

// dbURL is dsn with database name as its path.
func dbURL(t testing.TB, dsn, name string) string {
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	return u.String()
}

// Valkey is a running Valkey (or Redis).
type Valkey struct {
	Addr string // host:port
	c    testcontainers.Container
}

// StartValkey starts Valkey (or Redis) from image; Close removes it. For
// TestMain; tests use NewValkey.
func StartValkey(ctx context.Context, image string) (*Valkey, error) {
	ctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        image,
			ExposedPorts: []string{"6379/tcp"},
			WaitingFor:   wait.ForLog("Ready to accept connections"),
		},
		Started: true,
	})
	if err != nil {
		testcontainers.TerminateContainer(c) // nil-safe
		return nil, fmt.Errorf("testkit: start %s: %w", image, err)
	}
	addr, err := c.PortEndpoint(ctx, "6379/tcp", "")
	if err != nil {
		testcontainers.TerminateContainer(c)
		return nil, fmt.Errorf("testkit: %s: %w", image, err)
	}
	return &Valkey{Addr: addr, c: c}, nil
}

// NewValkey starts Valkey (or Redis) from image for the test; the test fails
// if it cannot.
func NewValkey(t testing.TB, image string) *Valkey {
	t.Helper()
	v, err := StartValkey(context.Background(), image)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := v.Close(); err != nil {
			t.Error(err)
		}
	})
	return v
}

// Close removes the container.
func (v *Valkey) Close() error { return testcontainers.TerminateContainer(v.c) }

// ComposeImage returns the image of service in a docker-compose file, so a
// test runs what production runs. It fails t if there is none.
func ComposeImage(t testing.TB, file, service string) string {
	t.Helper()
	image, err := ReadComposeImage(file, service)
	if err != nil {
		t.Fatal(err)
	}
	return image
}

// ReadComposeImage is ComposeImage for TestMain, where there is no t (as
// for StartPostgres).
func ReadComposeImage(file, service string) (string, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	var compose struct {
		Services map[string]struct {
			Image string `yaml:"image"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(b, &compose); err != nil {
		return "", fmt.Errorf("testkit: %s: %w", file, err)
	}
	image := compose.Services[service].Image
	if image == "" {
		return "", fmt.Errorf("testkit: %s: no image for service %q", file, service)
	}
	return image, nil
}
