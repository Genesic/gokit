package testkit

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	tcmongo "github.com/testcontainers/testcontainers-go/modules/mongodb"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const dbTimeout = 30 * time.Second

// Mongo is a running MongoDB, without authentication.
type Mongo struct {
	DSN    string // mongodb://host:port/
	c      *tcmongo.MongoDBContainer
	client *mongo.Client // for NewDB

	mu   sync.Mutex
	used map[string]bool // names NewDB gave out
}

// StartMongo starts MongoDB from image; Close removes it. For TestMain; tests
// use NewMongo.
func StartMongo(ctx context.Context, image string) (*Mongo, error) {
	ctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	c, err := tcmongo.Run(ctx, image, loopback(ctx))
	if err != nil {
		testcontainers.TerminateContainer(c) // nil-safe; one that started but never got ready
		return nil, fmt.Errorf("testkit: start %s: %w", image, err)
	}
	m := &Mongo{c: c, used: map[string]bool{}}
	if m.DSN, err = c.ConnectionString(ctx); err == nil {
		if m.client, err = mongo.Connect(options.Client().ApplyURI(m.DSN)); err == nil {
			err = m.client.Ping(ctx, nil)
		}
	}
	if err != nil {
		m.Close()
		return nil, fmt.Errorf("testkit: %s: %w", image, err)
	}
	return m, nil
}

// NewMongo starts MongoDB from image for the test; the test fails if it
// cannot.
func NewMongo(t testing.TB, image string) *Mongo {
	t.Helper()
	m, err := StartMongo(context.Background(), image)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := m.Close(); err != nil {
			t.Error(err)
		}
	})
	return m
}

// Close removes the container.
func (m *Mongo) Close() error {
	if m.client != nil {
		m.client.Disconnect(context.Background())
	}
	return testcontainers.TerminateContainer(m.c)
}

// NewDB gives the test database name, which must not exist yet, dropped when
// the test ends, and returns its URL. MongoDB creates it on the first write.
func (m *Mongo) NewDB(t testing.TB, name string) string {
	t.Helper()
	if !dbName.MatchString(name) {
		t.Fatalf("testkit: NewDB(%q): want a new lowercase name", name)
	}
	if name == "admin" || name == "local" || name == "config" {
		// by name: config is created a while after startup
		t.Fatalf("testkit: NewDB(%q): want a new lowercase name, not a MongoDB system database", name)
	}
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()
	names, err := m.client.ListDatabaseNames(ctx, bson.D{{Key: "name", Value: name}})
	if err != nil {
		t.Fatalf("testkit: list databases: %v", err)
	}
	m.mu.Lock()
	taken := m.used[name] || len(names) > 0
	m.used[name] = true
	m.mu.Unlock()
	if taken {
		t.Fatalf("testkit: NewDB(%q): want a new lowercase name; it is in use", name)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
		defer cancel()
		m.client.Database(name).Drop(ctx)
		m.mu.Lock()
		delete(m.used, name)
		m.mu.Unlock()
	})
	return dbURL(t, m.DSN, name)
}
