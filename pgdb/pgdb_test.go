package pgdb

import (
	"context"
	"testing"
)

// A Config with no DSN, or only blanks, fails at once, instead of pgx
// connecting with its defaults (envconfig's notEmpty covers the environment;
// the e2e tests check that).
func TestOpenEmptyDSN(t *testing.T) {
	t.Setenv("PGHOST", "127.0.0.1")
	for _, dsn := range []string{"", " \t"} {
		if _, err := Open(context.Background(), Config{DSN: dsn}); err == nil || err.Error() != "pgdb: DSN is empty" {
			t.Errorf("DSN %q: err = %v", dsn, err)
		}
	}
}
