// Package pgdb opens a PostgreSQL pool for gorm with safe defaults: every
// connection attempt has a time limit, a failed start never prints the
// password, and gorm logs through the request's slog logger.
package pgdb

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/Genesic/gokit/logging"
)

// Defaults for the zero fields of Config.
const (
	DefaultMaxOpenConns   = 10
	DefaultConnectTimeout = 10 * time.Second
	DefaultSlowThreshold  = 200 * time.Millisecond
	DefaultMaxIdleTime    = 5 * time.Minute
)

// Config is read from the environment, usually with a prefix:
//
//	DB pgdb.Config `envPrefix:"DB_"` // DB_DSN, DB_MAX_OPEN_CONNS...
//
// Zero fields take the defaults above; Open rejects negative ones.
type Config struct {
	// DSN is a PostgreSQL URL (postgres://user:password@host:5432/db) or
	// key=value string. A password with characters other than letters,
	// digits and - . _ ~ must be percent-encoded in a URL.
	DSN string `env:"DSN,required,notEmpty"`
	// MaxOpenConns is the pool size; that many idle connections are kept.
	MaxOpenConns int `env:"MAX_OPEN_CONNS"`
	// MaxIdleTime closes a connection idle for longer, before a firewall
	// drops it silently (GCP's does after 10 minutes idle).
	MaxIdleTime time.Duration `env:"MAX_IDLE_TIME"`
	// ConnectTimeout limits every connection attempt (the check in Open and
	// every reconnect later) and the check of a pooled connection before it
	// is reused. It replaces any connect_timeout in DSN.
	ConnectTimeout time.Duration `env:"CONNECT_TIMEOUT"`
	// SlowThreshold: slower queries are logged as warnings.
	SlowThreshold time.Duration `env:"SLOW_THRESHOLD"`
	// LogQueries logs every query at info, not only slow and failed ones.
	LogQueries bool `env:"LOG_QUERIES"`
	// SimpleProtocol sends queries without server-side prepared statements,
	// for queries whose text changes every time (e.g. batched updates), which
	// would otherwise leave one prepared statement per text on the server.
	SimpleProtocol bool `env:"SIMPLE_PROTOCOL"`
}

// Open connects to the database and returns gorm on a pool of
// cfg.MaxOpenConns connections. It fails if the database does not answer
// within cfg.ConnectTimeout, saying only why (SQLSTATE, host lookup failed,
// connection refused, timed out), because pgx's errors can quote part of a
// mistyped password as the host. Once Open has connected, the DSN is known to
// parse as intended, so later connection errors in gorm's logs are safe.
//
// gorm logs failed queries as errors and slow ones as warnings, with the
// logger of the query's context (logging.FromContext, so a request's queries
// carry its request ID: use db.WithContext(r.Context())). Logged SQL has
// placeholders, not the values. Record-not-found is not logged: it is a
// normal result. gorm does not wrap single writes in a transaction.
func Open(ctx context.Context, cfg Config) (*gorm.DB, error) {
	if strings.TrimSpace(cfg.DSN) == "" {
		// pgx would connect with its defaults: PGHOST, a local server, the
		// OS user.
		return nil, errors.New("pgdb: DSN is empty")
	}
	if err := negative(cfg); err != nil {
		return nil, err
	}
	pc, err := pgx.ParseConfig(cfg.DSN)
	if err != nil {
		// Not pgx's error: it masks only the password's first word and
		// quotes the rest of a key=value string.
		return nil, errors.New("pgdb: DSN does not parse: want postgres://user:password@host:port/db with special characters percent-encoded, or key=value with the password quoted")
	}
	timeout := cmp.Or(cfg.ConnectTimeout, DefaultConnectTimeout)
	pc.ConnectTimeout = timeout
	if cfg.SimpleProtocol {
		pc.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	}
	sqlDB := stdlib.OpenDB(*pc, stdlib.OptionShouldPing(pingWithin(timeout)))
	n := cmp.Or(cfg.MaxOpenConns, DefaultMaxOpenConns)
	sqlDB.SetMaxOpenConns(n)
	sqlDB.SetMaxIdleConns(n)
	sqlDB.SetConnMaxIdleTime(cmp.Or(cfg.MaxIdleTime, DefaultMaxIdleTime))

	// ConnectTimeout counts per attempt, and pgx makes several (each address
	// of the host, TLS then plain), so the check gets a limit of its own.
	pingCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := sqlDB.PingContext(pingCtx); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("pgdb: connect: %s", reason(err, timeout))
	}

	level := logger.Warn
	if cfg.LogQueries {
		level = logger.Info
	}
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{
		SkipDefaultTransaction: true,
		DisableAutomaticPing:   true, // pinged above, with a time limit
		Logger: logger.NewSlogLogger(slog.New(logging.ContextHandler()), logger.Config{
			SlowThreshold:             cmp.Or(cfg.SlowThreshold, DefaultSlowThreshold),
			LogLevel:                  level,
			IgnoreRecordNotFoundError: true,
			ParameterizedQueries:      true,
		}),
	})
	if err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("pgdb: %w", err)
	}
	return db, nil
}

// negative reports the first field below zero. cmp.Or replaces only zero,
// and database/sql takes a negative pool size or idle time as no limit.
func negative(cfg Config) error {
	for _, f := range []struct {
		name string
		v    int64
	}{
		{"MaxOpenConns", int64(cfg.MaxOpenConns)},
		{"MaxIdleTime", int64(cfg.MaxIdleTime)},
		{"ConnectTimeout", int64(cfg.ConnectTimeout)},
		{"SlowThreshold", int64(cfg.SlowThreshold)},
	} {
		if f.v < 0 {
			return fmt.Errorf("pgdb: %s is negative", f.name)
		}
	}
	return nil
}

// pingWithin is pgx's check of a pooled connection before reuse (after 1s
// idle), with a time limit: pgx's own uses the query's context, so a
// connection a firewall dropped silently would hang a query without a
// deadline. A ping that fails closes the connection; the true then makes pgx
// ping again, fail at once and have database/sql take another connection.
func pingWithin(timeout time.Duration) func(context.Context, stdlib.ShouldPingParams) bool {
	return func(ctx context.Context, p stdlib.ShouldPingParams) bool {
		if p.IdleDuration <= time.Second {
			return false
		}
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return p.Conn.Ping(ctx) != nil
	}
}

// reason says why a connection failed without quoting the connection's
// settings.
func reason(err error, timeout time.Duration) string {
	var pgErr *pgconn.PgError
	var dnsErr *net.DNSError
	var netErr net.Error
	switch {
	case errors.As(err, &pgErr):
		return "server said SQLSTATE " + pgErr.Code
	case errors.As(err, &dnsErr):
		return "host lookup failed"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection refused"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return fmt.Sprintf("no answer within %s", timeout)
	default:
		return "connection failed"
	}
}
