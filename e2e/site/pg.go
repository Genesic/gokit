package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"

	"gorm.io/gorm"

	"github.com/Genesic/gokit/envconfig"
	"github.com/Genesic/gokit/logging"
	"github.com/Genesic/gokit/pgdb"
)

// openDB opens DB_* with pgdb when DB_DSN is set, even to ""; a failure
// stops the site. Without DB_DSN the /pg routes are not served.
func openDB(ctx context.Context, log *slog.Logger) *gorm.DB {
	if _, ok := os.LookupEnv("DB_DSN"); !ok {
		return nil
	}
	var cfg struct {
		DB pgdb.Config `envPrefix:"DB_"`
	}
	if err := envconfig.Load(&cfg); err != nil {
		logging.Fatal(log, "db config", "err", err)
	}
	db, err := pgdb.Open(ctx, cfg.DB)
	if err != nil {
		logging.Fatal(log, "db", "err", err)
	}
	log.Info("db connected")
	return db
}

// withDB serves the /pg routes with db in front of next:
//
//	GET /pg/ping         SELECT 1: ok, or 503
//	GET /pg/sleep?ms=    SELECT pg_sleep(ms/1000): ok, or 503
//	GET /pg/missing      First on a row that does not exist: 404
//	GET /pg/bad          a query on a table that does not exist: 500
//	GET /pg/create       Create of a row in a temporary table: ok
//	GET /pg/prepared     a query with a parameter, then the number of prepared statements of the connection
func withDB(next http.Handler, db *gorm.DB) http.Handler {
	if db == nil {
		return next
	}
	mux := http.NewServeMux()
	mux.Handle("/", next)
	mux.HandleFunc("GET /pg/ping", func(w http.ResponseWriter, r *http.Request) {
		if err := db.WithContext(r.Context()).Exec("SELECT 1").Error; err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		fmt.Fprint(w, "ok")
	})
	mux.HandleFunc("GET /pg/sleep", func(w http.ResponseWriter, r *http.Request) {
		ms, _ := strconv.Atoi(r.URL.Query().Get("ms"))
		if err := db.WithContext(r.Context()).Exec("SELECT pg_sleep(?)", float64(ms)/1000).Error; err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		fmt.Fprint(w, "ok")
	})
	mux.HandleFunc("GET /pg/missing", func(w http.ResponseWriter, r *http.Request) {
		var row struct{ Datname string }
		err := db.WithContext(r.Context()).Table("pg_database").Where("datname = ?", "no such database").First(&row).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, fmt.Sprintf("found %v, err %v", row, err), http.StatusInternalServerError)
	})
	mux.HandleFunc("GET /pg/bad", func(w http.ResponseWriter, r *http.Request) {
		err := db.WithContext(r.Context()).Exec("SELECT * FROM no_such_table").Error
		http.Error(w, fmt.Sprint(err), http.StatusInternalServerError)
	})
	mux.HandleFunc("GET /pg/create", func(w http.ResponseWriter, r *http.Request) {
		err := db.WithContext(r.Context()).Connection(func(tx *gorm.DB) error {
			if err := tx.Exec("CREATE TEMP TABLE IF NOT EXISTS t (n int)").Error; err != nil {
				return err
			}
			return tx.Table("t").Create(map[string]any{"n": 1}).Error
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		fmt.Fprint(w, "ok")
	})
	mux.HandleFunc("GET /pg/prepared", func(w http.ResponseWriter, r *http.Request) {
		// One connection, so both queries run on it.
		err := db.WithContext(r.Context()).Connection(func(tx *gorm.DB) error {
			if err := tx.Exec("SELECT ?::int", 1).Error; err != nil {
				return err
			}
			var n int
			if err := tx.Raw("SELECT count(*) FROM pg_prepared_statements").Scan(&n).Error; err != nil {
				return err
			}
			fmt.Fprint(w, n)
			return nil
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	})
	return mux
}
