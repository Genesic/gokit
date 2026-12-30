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
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib" // database/sql driver "pgx"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
	"go.yaml.in/yaml/v3"
)

const startTimeout = 2 * time.Minute

// loopback publishes every port the container exposes on 127.0.0.1 only.
// Docker's default is every interface, which would put a database with a
// known password (test/test) on the network while the tests run. It does so
// only for a Docker reached over a local socket; elsewhere (DOCKER_HOST
// over tcp, tests in a container, TESTCONTAINERS_HOST_OVERRIDE) the tests may
// reach the ports at another address, and it leaves the default.
func loopback(ctx context.Context) testcontainers.CustomizeRequestOption {
	return func(req *testcontainers.GenericContainerRequest) error {
		if len(req.ExposedPorts) == 0 {
			// testcontainers would publish the image's ports on every interface
			return errors.New("testkit: a container with no ExposedPorts")
		}
		if _, err := exposed(req.ExposedPorts); err != nil {
			return err
		}
		if local, err := localDocker(ctx); err != nil || !local {
			return err
		}
		prev := req.HostConfigModifier
		req.HostConfigModifier = func(hc *container.HostConfig) {
			// read at create time: options after this one may still change req
			if prev != nil {
				prev(hc)
			} else {
				// what testcontainers applies itself when no modifier is set
				r := req.ContainerRequest
				hc.AutoRemove, hc.CapAdd, hc.CapDrop, hc.Binds = r.AutoRemove, r.CapAdd, r.CapDrop, r.Binds
				hc.ExtraHosts, hc.NetworkMode, hc.Resources = r.ExtraHosts, r.NetworkMode, r.Resources
				hc.Privileged, hc.ShmSize = r.Privileged, r.ShmSize
			}
			ports, _ := exposed(req.ExposedPorts) // a bad one fails the create
			if hc.PortBindings == nil {
				hc.PortBindings = network.PortMap{}
			}
			for _, p := range ports {
				hc.PortBindings[p] = []network.PortBinding{{HostIP: netip.MustParseAddr("127.0.0.1")}}
			}
		}
		return nil
	}
}

func exposed(specs []string) ([]network.Port, error) {
	var ports []network.Port
	for _, spec := range specs {
		pr, err := network.ParsePortRange(spec)
		if err != nil {
			return nil, fmt.Errorf("testkit: exposed port %q: %w", spec, err)
		}
		ports = slices.AppendSeq(ports, pr.All())
	}
	return ports, nil
}

// localDocker reports whether testcontainers talks to Docker over a local
// socket and reaches its published ports at localhost; a variable for the
// tests.
var localDocker = func(ctx context.Context) (bool, error) {
	if _, ok := os.LookupEnv("TESTCONTAINERS_HOST_OVERRIDE"); ok {
		return false, nil
	}
	p, err := testcontainers.NewDockerProvider()
	if err != nil {
		return false, fmt.Errorf("testkit: %w", err)
	}
	defer p.Close()
	u, err := url.Parse(p.Client().DaemonHost())
	if err != nil {
		return false, fmt.Errorf("testkit: %w", err)
	}
	if u.Scheme != "unix" && u.Scheme != "npipe" {
		return false, nil
	}
	host, err := p.DaemonHost(ctx) // the gateway when the tests run in a container
	if err != nil {
		return false, fmt.Errorf("testkit: %w", err)
	}
	return host == "localhost", nil
}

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
		tcpostgres.BasicWaitStrategies(),
		loopback(ctx))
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
	req := testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        image,
			ExposedPorts: []string{"6379/tcp"},
			WaitingFor:   wait.ForLog("Ready to accept connections"),
		},
		Started: true,
	}
	if err := loopback(ctx)(&req); err != nil {
		return nil, err
	}
	c, err := testcontainers.GenericContainer(ctx, req)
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
