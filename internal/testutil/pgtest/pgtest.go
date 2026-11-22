// Package pgtest provides isolated PostgreSQL databases for integration
// tests.
//
// Tests run only when MEDIA_API_TEST_DATABASE_URL points at a disposable
// test server (see `make test-postgres`); otherwise they are skipped. Each
// call creates a uniquely named schema, routes the returned connection URL
// to it through search_path, and drops it when the test ends, so tests are
// isolated from each other and can run in parallel.
package pgtest

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"media-api/internal/repository/postgres"
)

// EnvVar names the variable holding the test server URL.
const EnvVar = "MEDIA_API_TEST_DATABASE_URL"

// Enabled reports whether PostgreSQL integration tests are configured.
func Enabled() bool { return os.Getenv(EnvVar) != "" }

// Schema is an isolated, empty schema on the test server.
type Schema struct {
	// URL connects with search_path set to the schema.
	URL string
	// Name is the schema name.
	Name string
	// DB is an open handle using URL. It is closed automatically.
	DB *sql.DB
}

// New creates an empty isolated schema, or skips the test when no test
// server is configured. It fails (never skips) if the configured database
// does not look like a test database, to make pointing tests at a real
// database impossible by accident.
func New(t testing.TB) *Schema {
	t.Helper()
	base := os.Getenv(EnvVar)
	if base == "" {
		t.Skipf("%s is not set; run `make test-postgres` for PostgreSQL integration tests", EnvVar)
	}
	u, err := url.Parse(base)
	if err != nil {
		t.Fatalf("%s is not a valid URL", EnvVar)
	}
	if db := strings.Trim(u.Path, "/"); !strings.HasSuffix(db, "_test") {
		t.Fatalf("%s must name a database ending in _test (got %q); refusing to run against a non-test database", EnvVar, db)
	}

	name := "t_" + randomHex(t, 8)
	admin := open(t, base)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := admin.ExecContext(ctx, `CREATE SCHEMA `+name); err != nil {
		t.Fatalf("create test schema: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(ctx, `DROP SCHEMA `+name+` CASCADE`); err != nil {
			t.Errorf("drop test schema %s: %v", name, err)
		}
		_ = admin.Close()
	})

	q := u.Query()
	q.Set("search_path", name)
	u.RawQuery = q.Encode()
	s := &Schema{URL: u.String(), Name: name}
	s.DB = open(t, s.URL)
	t.Cleanup(func() { _ = s.DB.Close() })
	return s
}

// Migrated returns a new isolated schema with all migrations applied.
func Migrated(t testing.TB) *Schema {
	t.Helper()
	s := New(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := postgres.Migrate(ctx, s.DB); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return s
}

func open(t testing.TB, raw string) *sql.DB {
	t.Helper()
	db, err := postgres.OpenDB(postgres.Options{URL: raw, MaxOpenConns: 4, MaxIdleConns: 2, ApplicationName: "media-api-test"})
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		t.Fatalf("connect to test database (%s): %v", EnvVar, err)
	}
	return db
}

func randomHex(t testing.TB, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}
