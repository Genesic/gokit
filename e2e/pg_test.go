package e2e

import (
	"cmp"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Genesic/gokit/e2ekit"
)

// pgPassword is the made-up password of the test database.
const pgPassword = "e2e-pw"

// pgServer is one PostgreSQL container shared by the tests that need it,
// started on first use, so tests without a database need no Docker.
type pgServer struct {
	id, addr string
}

var pg struct {
	once sync.Once
	srv  *pgServer
	err  error
}

// postgres returns the shared server, starting it on first use. Without
// Docker the test fails.
func postgres(t *testing.T) *pgServer {
	t.Helper()
	pg.once.Do(func() { pg.srv, pg.err = startPostgres() })
	if pg.err != nil {
		t.Fatal(pg.err)
	}
	return pg.srv
}

// stopPostgres removes the container, if one was started. TestMain calls it.
func stopPostgres() {
	if pg.srv != nil {
		stopContainer(pg.srv.id)
	}
}

// startPostgres runs the image testkit's compose.yml pins (read here, not
// with testkit.ComposeImage: testkit is a module of its own, so its Docker
// dependencies stay out of gokit's go.mod), on a port Docker
// picks, with its data in memory. The container stops by itself after 15
// minutes, so one left by a killed test run does not stay; its label finds
// leftovers by hand: docker ps --filter label=gokit-e2e.
func startPostgres() (*pgServer, error) {
	compose, err := os.ReadFile("../testkit/testdata/compose.yml")
	if err != nil {
		return nil, err
	}
	m := regexp.MustCompile(`(?m)^\s*image:\s*(postgres:\S+)`).FindSubmatch(compose)
	if m == nil {
		return nil, fmt.Errorf("no postgres image in testkit/testdata/compose.yml")
	}
	out, err := exec.Command("docker", "run", "-d", "--rm", "--label", "gokit-e2e=pgdb",
		"-p", "127.0.0.1::5432", "--tmpfs", "/var/lib/postgresql/data", "-e", "POSTGRES_PASSWORD="+pgPassword,
		"--entrypoint", "timeout", string(m[1]), "900", "docker-entrypoint.sh", "postgres",
		"-c", "log_statement=all", "-c", "log_line_prefix=%a|").Output()
	if err != nil {
		return nil, fmt.Errorf("docker run: %w %s", err, stderrOf(err))
	}
	srv := &pgServer{id: strings.TrimSpace(string(out))}
	if out, err = exec.Command("docker", "port", srv.id, "5432").Output(); err != nil {
		stopContainer(srv.id)
		return nil, fmt.Errorf("docker port: %w %s", err, stderrOf(err))
	}
	srv.addr = strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0])
	// -h 127.0.0.1: the server the image runs while it initialises listens
	// on the unix socket only, so this waits for the real one. A TCP dial
	// would not do: Docker accepts on the port before Postgres listens.
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		if exec.Command("docker", "exec", srv.id, "pg_isready", "-q", "-h", "127.0.0.1").Run() == nil {
			return srv, nil
		}
		if time.Now().After(deadline) {
			stopContainer(srv.id)
			return nil, fmt.Errorf("postgres not ready after 60s")
		}
	}
}

func stopContainer(id string) { exec.Command("docker", "rm", "-fv", id).Run() }

func stderrOf(err error) string {
	if exit, ok := err.(*exec.ExitError); ok {
		return string(exit.Stderr)
	}
	return ""
}

// dsn is a URL for the server at addr (the server's own when empty), with
// password and application_name app, so a test can count its connections.
func (p *pgServer) dsn(addr, password, app string) string {
	return fmt.Sprintf("postgres://postgres:%s@%s/postgres?sslmode=disable&application_name=%s", password, cmp.Or(addr, p.addr), app)
}

// psql runs sql in the container and returns its output.
func (p *pgServer) psql(t *testing.T, sql string) string {
	t.Helper()
	r := e2ekit.Run(t, e2ekit.Cmd{Path: "docker", Args: []string{"exec", p.id, "psql", "-U", "postgres", "-Atc", sql}})
	if r.Code != 0 {
		t.Fatalf("psql %q: exit %d %s", sql, r.Code, r.Stderr)
	}
	return strings.TrimSpace(r.Stdout)
}

// statements are the statements the server logged for application_name app
// (log_statement=all, log_line_prefix "%a|").
func (p *pgServer) statements(t *testing.T, app string) []string {
	t.Helper()
	r := e2ekit.Run(t, e2ekit.Cmd{Path: "docker", Args: []string{"logs", p.id}})
	if r.Code != 0 {
		t.Fatalf("docker logs: exit %d %s", r.Code, r.Stderr)
	}
	var stmts []string
	for line := range strings.Lines(r.Stderr) { // postgres logs to stderr
		rest, ok := strings.CutPrefix(line, app+"|LOG:  ")
		if !ok {
			continue
		}
		if st, ok := strings.CutPrefix(rest, "statement: "); ok {
			stmts = append(stmts, strings.TrimSpace(st))
		} else if _, st, ok := strings.Cut(rest, ": "); ok && strings.HasPrefix(rest, "execute ") {
			stmts = append(stmts, strings.TrimSpace(st))
		}
	}
	return stmts
}

// conns is the number of connections with application_name app.
func (p *pgServer) conns(t *testing.T, app string) string {
	t.Helper()
	return p.psql(t, fmt.Sprintf("SELECT count(*) FROM pg_stat_activity WHERE application_name = '%s'", app))
}

// proxy forwards TCP connections to target until blackhole or freeze is
// called; then it accepts new connections without ever answering, like a
// database host that went away. blackhole cuts the connections it forwards;
// freeze keeps them open and drops their data, like a firewall that forgot
// them.
type proxy struct {
	addr   string
	target string
	mu     sync.Mutex
	dead   bool // no new connections forwarded, no data passed
	conns  []net.Conn
}

func newProxy(t *testing.T, target string) *proxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &proxy{addr: ln.Addr().String(), target: target}
	t.Cleanup(func() {
		ln.Close()
		p.blackhole()
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go p.serve(c)
		}
	}()
	return p
}

func (p *proxy) serve(c net.Conn) {
	p.mu.Lock()
	p.conns = append(p.conns, c)
	dead := p.dead
	p.mu.Unlock()
	if dead {
		io.Copy(io.Discard, c) // until the client gives up
		c.Close()
		return
	}
	up, err := net.Dial("tcp", p.target)
	if err != nil {
		c.Close()
		return
	}
	p.mu.Lock()
	p.conns = append(p.conns, up)
	p.mu.Unlock()
	go func() { p.pipe(up, c); up.Close() }()
	p.pipe(c, up)
	c.Close()
}

// pipe copies src to dst until src ends, dropping the data once dead.
func (p *proxy) pipe(dst, src net.Conn) {
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if err != nil {
			return
		}
		p.mu.Lock()
		dead := p.dead
		p.mu.Unlock()
		if !dead {
			if _, err := dst.Write(buf[:n]); err != nil {
				return
			}
		}
	}
}

// freeze stops passing data; the connections stay open.
func (p *proxy) freeze() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.dead = true
}

// blackhole cuts the connections; new ones get no answer.
func (p *proxy) blackhole() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.dead = true
	for _, c := range p.conns {
		c.Close()
	}
	p.conns = nil
}

// isSQLOf matches gorm's "SQL executed" records of the request.
func isSQLOf(requestID string) func(record) bool {
	return func(r record) bool { return r.Str("msg") == "SQL executed" && r.Str("request_id") == requestID }
}

// sqlRecord is the first "SQL executed" record of the request, or nil.
func sqlRecord(rs []record, requestID string) record {
	if i := slices.IndexFunc(rs, isSQLOf(requestID)); i >= 0 {
		return rs[i]
	}
	return nil
}

// traceSQL is the SQL gorm logged in r.
func traceSQL(r record) string {
	trace, _ := r["trace"].(map[string]any)
	s, _ := trace["sql"].(string)
	return s
}

// A slow query is a warning with the request's ID and the SQL with
// placeholders, not values; a failed one is an error with the request's ID;
// record-not-found and fast queries are not logged.
func TestPGQueryLogs(t *testing.T) {
	t.Parallel()
	db := postgres(t)
	s := start(t, false, "DB_DSN="+db.dsn("", pgPassword, "logs"), "DB_SLOW_THRESHOLD=100ms")

	resp, body := s.do(t, "/pg/ping")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/pg/ping = %d %s", resp.StatusCode, body)
	}
	pingID := resp.Header.Get("X-Request-Id")
	if resp, body = s.do(t, "/pg/missing"); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("/pg/missing = %d %s", resp.StatusCode, body)
	}
	missingID := resp.Header.Get("X-Request-Id")

	// 150ms: slow for DB_SLOW_THRESHOLD, not for the default 200ms.
	resp, body = s.do(t, "/pg/sleep?ms=150")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/pg/sleep = %d %s", resp.StatusCode, body)
	}
	id := resp.Header.Get("X-Request-Id")
	slow := s.out.WaitRecord(t, "slow query of "+id, 5*time.Second, isSQLOf(id))
	if sql := traceSQL(slow); slow.Str("level") != "WARN" || !strings.Contains(sql, "pg_sleep($1") || strings.Contains(sql, "0.15") {
		t.Errorf("slow query record = %v", slow)
	}

	resp, _ = s.do(t, "/pg/bad")
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("/pg/bad = %d", resp.StatusCode)
	}
	id = resp.Header.Get("X-Request-Id")
	bad := s.errOut.WaitRecord(t, "failed query of "+id, 5*time.Second, isSQLOf(id))
	if !strings.Contains(traceSQL(bad), "no_such_table") || bad.Str("level") != "ERROR" {
		t.Errorf("failed query record = %v", bad)
	}

	all := append(s.out.Records(), s.errOut.Records()...)
	for name, id := range map[string]string{"ping": pingID, "missing": missingID} {
		if r := sqlRecord(all, id); r != nil {
			t.Errorf("%s logged: %v", name, r)
		}
	}
}

// DB_LOG_QUERIES logs every query at info.
func TestPGLogQueries(t *testing.T) {
	t.Parallel()
	db := postgres(t)
	s := start(t, false, "DB_DSN="+db.dsn("", pgPassword, "logqueries"), "DB_LOG_QUERIES=true")
	resp, _ := s.do(t, "/pg/ping")
	id := resp.Header.Get("X-Request-Id")
	r := s.out.WaitRecord(t, "query of "+id, 5*time.Second, isSQLOf(id))
	if r.Str("level") != "INFO" || traceSQL(r) != "SELECT 1" {
		t.Errorf("record = %v", r)
	}
}

// A failed start says why, and never prints the password, not even the part
// of a mistyped one (an unencoded @) that pgx would read as the host.
func TestPGConnectErrors(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := ln.Addr().String()
	ln.Close()
	cases := map[string]struct{ dsn, want string }{
		"@ in password":     {"postgres://postgres:Secret@LEAKED-e2e@127.0.0.1:5432/postgres", "host lookup failed"},
		"no such host":      {"postgres://postgres:LEAKED-e2e@nohost.invalid:5432/postgres", "host lookup failed"},
		"closed port":       {"postgres://postgres:LEAKED-e2e@" + closed + "/postgres?sslmode=disable", "connection refused"},
		"bad port":          {"postgres://postgres:LEAKED-e2e@127.0.0.1:abc/postgres", "does not parse"},
		"blank DSN":         {"  ", "DSN is empty"},
		"space in password": {"host=127.0.0.1 user=postgres password=Secret LEAKED-e2e", "does not parse"},
		// Mistyped DSNs that put the password where pgx's own error would
		// show it (user, host, database, option): Open must print none of it.
		"missing @":                    {"postgres://postgres:LEAKED-e2e127.0.0.1:5432/postgres", "does not parse"},
		"missing :":                    {"postgres://postgresLEAKED-e2e@" + closed + "/postgres?sslmode=disable", "connection refused"},
		"missing : and @":              {"postgres://postgresLEAKED-e2e.invalid/postgres", "host lookup failed"},
		"user and password swapped":    {"postgres://LEAKED-e2e:postgres@" + closed + "/postgres?sslmode=disable", "connection refused"},
		"password as host":             {"postgres://postgres:127.0.0.1@LEAKED-e2e.invalid:5432/postgres", "host lookup failed"},
		"password as database":         {"postgres://postgres:postgres@" + closed + "/LEAKED-e2e?sslmode=disable", "connection refused"},
		"password as option":           {"postgres://postgres:postgres@" + closed + "/postgres?sslmode=disable&TimeZone=LEAKED-e2e", "connection refused"},
		"slash in password":            {"postgres://postgres:LEAKED/e2e@127.0.0.1:5432/postgres", "does not parse"},
		"digits and slash in password": {"postgres://postgres:1/LEAKED-e2e@" + closed + "/postgres?sslmode=disable", "host lookup failed"}, // host "postgres", port 1
		"@ and slash in password":      {"postgres://postgres:p@" + closed + "/LEAKED-e2e@" + closed + "/postgres?sslmode=disable", "connection refused"},
		"% in password":                {"postgres://postgres:LEAKED%zz@127.0.0.1:5432/postgres", "does not parse"},
		"MySQL style":                  {"postgres:LEAKED-e2e@tcp(127.0.0.1:3306)/postgres", "does not parse"},
		"keyword without value":        {"host=127.0.0.1 password=LEAKED-e2e port", "does not parse"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, f := startFails(t, "", "db", "DB_DSN="+c.dsn)
			if !strings.Contains(f.Str("err"), c.want) {
				t.Errorf("err = %q, want %q", f.Str("err"), c.want)
			}
			if out := strings.Join(append(s.proc.Stdout.All(), s.proc.Stderr.All()...), "\n"); strings.Contains(out, "LEAKED") {
				t.Errorf("password printed:\n%s", out)
			}
		})
	}
	t.Run("empty DSN", func(t *testing.T) {
		t.Parallel()
		if _, f := startFails(t, "", "db config", "DB_DSN="); !strings.Contains(f.Str("err"), "DB_DSN") {
			t.Errorf("err = %q", f.Str("err"))
		}
	})
	t.Run("wrong password", func(t *testing.T) {
		t.Parallel()
		db := postgres(t)
		_, f := startFails(t, "", "db", "DB_DSN="+db.dsn("", "wrong", "wrongpw"))
		if !strings.Contains(f.Str("err"), "SQLSTATE 28P01") {
			t.Errorf("err = %q", f.Str("err"))
		}
	})
}

// A negative DB_* setting stops the start: database/sql would take a negative
// pool size or idle time as no limit.
func TestPGNegativeConfig(t *testing.T) {
	t.Parallel()
	// Open checks the settings before it connects: port 1 is never dialled.
	dsn := "DB_DSN=postgres://postgres:pw@127.0.0.1:1/postgres?sslmode=disable"
	for env, field := range map[string]string{
		"DB_MAX_OPEN_CONNS=-1":   "MaxOpenConns",
		"DB_MAX_IDLE_TIME=-1s":   "MaxIdleTime",
		"DB_CONNECT_TIMEOUT=-1s": "ConnectTimeout",
		"DB_SLOW_THRESHOLD=-1s":  "SlowThreshold",
	} {
		t.Run(field, func(t *testing.T) {
			t.Parallel()
			if _, f := startFails(t, "", "db", dsn, env); f.Str("err") != "pgdb: "+field+" is negative" {
				t.Errorf("err = %q", f.Str("err"))
			}
		})
	}
}

// silentLocalhost listens on 127.0.0.1 and ::1 on one port, accepting
// connections and never answering, like a database that hangs. It returns
// the port: "localhost" makes pgx try both addresses, TLS and plain on each.
func silentLocalhost(t *testing.T) string {
	t.Helper()
	ln4, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(ln4.Addr().String())
	ln6, err := net.Listen("tcp", "[::1]:"+port)
	if err != nil {
		ln4.Close()
		t.Fatal(err)
	}
	for _, ln := range []net.Listener{ln4, ln6} {
		t.Cleanup(func() { ln.Close() })
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				t.Cleanup(func() { c.Close() })
				go io.Copy(io.Discard, c)
			}
		}()
	}
	return port
}

// fatalWithin starts the site, expects a FATAL "db" record and exit 1 within
// [min, max] of the start, and returns the record's err.
func fatalWithin(t *testing.T, min, max time.Duration, env ...string) string {
	t.Helper()
	begin := time.Now()
	_, f := startFailsWithin(t, "", "db", max+5*time.Second, env...)
	if took := time.Since(begin); took < min || took > max {
		t.Errorf("stopped after %s, want %s to %s", took, min, max)
	}
	return f.Str("err")
}

// A database that accepts but never answers stops the start within
// DB_CONNECT_TIMEOUT, though pgx makes four attempts of that limit each here.
func TestPGConnectTimeout(t *testing.T) {
	t.Parallel()
	port := silentLocalhost(t)
	err := fatalWithin(t, 900*time.Millisecond, 1800*time.Millisecond,
		"DB_DSN=postgres://postgres:pw@localhost:"+port+"/postgres", "DB_CONNECT_TIMEOUT=1s")
	if !strings.Contains(err, "no answer within 1s") {
		t.Errorf("err = %q", err)
	}
}

// The default limit is 10s.
func TestPGConnectTimeoutDefault(t *testing.T) {
	t.Parallel()
	port := silentLocalhost(t)
	err := fatalWithin(t, 9500*time.Millisecond, 12*time.Second,
		"DB_DSN=postgres://postgres:pw@127.0.0.1:"+port+"/postgres?sslmode=disable")
	if !strings.Contains(err, "no answer within 10s") {
		t.Errorf("err = %q", err)
	}
}

// When the database goes away later, a query that needs a new connection
// fails within DB_CONNECT_TIMEOUT instead of hanging.
func TestPGReconnectTimeout(t *testing.T) {
	t.Parallel()
	db := postgres(t)
	p := newProxy(t, db.addr)
	s := start(t, false, "DB_DSN="+db.dsn(p.addr, pgPassword, "reconnect"), "DB_CONNECT_TIMEOUT=1s")
	if body := s.get(t, "/pg/ping"); body != "ok" {
		t.Fatalf("/pg/ping = %q", body)
	}
	p.blackhole()
	client := &http.Client{Timeout: 5 * time.Second}
	// The first query may fail at once on the cut connection; the next ones
	// must connect anew.
	for i := range 3 {
		begin := time.Now()
		resp, err := client.Get("http://" + s.addr + "/pg/ping")
		if err != nil {
			t.Fatalf("ping %d: %v", i, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable || time.Since(begin) > 3*time.Second {
			t.Errorf("ping %d = %d after %s", i, resp.StatusCode, time.Since(begin))
		}
	}
}

// The pool holds at most DB_MAX_OPEN_CONNS connections (default 10), and
// keeps that many open when idle.
func TestPGPoolSize(t *testing.T) {
	t.Parallel()
	db := postgres(t)
	for _, c := range []struct {
		env      string
		app      string
		requests int
		want     string
	}{
		{"DB_MAX_OPEN_CONNS=2", "pool2", 6, "2"},
		{"", "pool10", 12, "10"},
	} {
		t.Run(c.app, func(t *testing.T) {
			t.Parallel()
			s := start(t, false, "DB_DSN="+db.dsn("", pgPassword, c.app), c.env)
			var wg sync.WaitGroup
			for range c.requests {
				wg.Go(func() { s.get(t, "/pg/sleep?ms=1500") })
			}
			time.Sleep(700 * time.Millisecond)
			if n := db.conns(t, c.app); n != c.want {
				t.Errorf("busy: %s connections, want %s", n, c.want)
			}
			wg.Wait()
			if n := db.conns(t, c.app); n != c.want {
				t.Errorf("idle: %s connections, want %s", n, c.want)
			}
		})
	}
}

// Queries leave prepared statements on the connection (the parameterized
// one and the count itself), unless DB_SIMPLE_PROTOCOL is set.
func TestPGSimpleProtocol(t *testing.T) {
	t.Parallel()
	db := postgres(t)
	for env, simple := range map[string]bool{"": false, "DB_SIMPLE_PROTOCOL=true": true} {
		t.Run(cmp.Or(env, "default"), func(t *testing.T) {
			t.Parallel()
			s := start(t, false, "DB_DSN="+db.dsn("", pgPassword, "prepared"), "DB_MAX_OPEN_CONNS=1", env)
			if n := s.get(t, "/pg/prepared"); (n == "0") != simple {
				t.Errorf("prepared statements = %s", n)
			}
		})
	}
}

// Slower than 200ms is slow by default.
func TestPGSlowDefault(t *testing.T) {
	t.Parallel()
	db := postgres(t)
	s := start(t, false, "DB_DSN="+db.dsn("", pgPassword, "slowdefault"))
	resp, _ := s.do(t, "/pg/sleep?ms=150")
	fast := resp.Header.Get("X-Request-Id")
	resp, _ = s.do(t, "/pg/sleep?ms=300")
	id := resp.Header.Get("X-Request-Id")
	s.out.WaitRecord(t, "slow query of "+id, 5*time.Second, isSQLOf(id))
	if r := sqlRecord(s.out.Records(), fast); r != nil {
		t.Errorf("150ms query logged: %v", r)
	}
}

// Open checks the connection once (pgx's "-- ping"; gorm does not ping
// again), and gorm writes a row without BEGIN and COMMIT around it.
func TestPGStatements(t *testing.T) {
	t.Parallel()
	db := postgres(t)
	s := start(t, false, "DB_DSN="+db.dsn("", pgPassword, "statements"))
	// Before any request: database/sql pings again when it reuses a
	// connection (pgx's ResetSession).
	if stmts := db.statements(t, "statements"); !slices.Equal(stmts, []string{"-- ping"}) {
		t.Errorf("statements at start = %q", stmts)
	}
	s.get(t, "/pg/create")
	stmts := db.statements(t, "statements")
	if slices.ContainsFunc(stmts, func(st string) bool { return strings.EqualFold(st, "begin") }) ||
		!slices.ContainsFunc(stmts, func(st string) bool { return strings.HasPrefix(st, "INSERT") }) {
		t.Errorf("statements = %q", stmts)
	}
}

// A pooled connection that went silent (a firewall forgot it) fails its check
// within DB_CONNECT_TIMEOUT, and the query with it, instead of hanging.
func TestPGSilentConnection(t *testing.T) {
	t.Parallel()
	db := postgres(t)
	p := newProxy(t, db.addr)
	s := start(t, false, "DB_DSN="+db.dsn(p.addr, pgPassword, "silent"), "DB_CONNECT_TIMEOUT=1s")
	if body := s.get(t, "/pg/ping"); body != "ok" {
		t.Fatalf("/pg/ping = %q", body)
	}
	time.Sleep(1100 * time.Millisecond) // idle long enough to be checked before reuse
	p.freeze()
	client := &http.Client{Timeout: 6 * time.Second}
	begin := time.Now()
	resp, err := client.Get("http://" + s.addr + "/pg/ping")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || time.Since(begin) > 4*time.Second {
		t.Errorf("/pg/ping = %d after %s", resp.StatusCode, time.Since(begin))
	}
}

// A connection idle for longer than DB_MAX_IDLE_TIME is closed.
func TestPGMaxIdleTime(t *testing.T) {
	t.Parallel()
	db := postgres(t)
	s := start(t, false, "DB_DSN="+db.dsn("", pgPassword, "idletime"), "DB_MAX_IDLE_TIME=1s")
	s.get(t, "/pg/ping")
	if n := db.conns(t, "idletime"); n != "1" {
		t.Fatalf("after a query: %s connections", n)
	}
	deadline := time.Now().Add(5 * time.Second)
	for db.conns(t, "idletime") != "0" {
		if time.Now().After(deadline) {
			t.Fatal("idle connection still open after 5s")
		}
		time.Sleep(200 * time.Millisecond)
	}
}
