package postgres

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"embed"
	"encoding/hex"
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"strconv"
	"time"
)

// Migration files are embedded so the binary (and the container image)
// always carries exactly the schema it was built and tested against.
//
//go:embed migrations/*.sql
var migrationFiles embed.FS

// migrationName matches NNNN_snake_case_description.sql.
var migrationName = regexp.MustCompile(`^(\d{4})_([a-z0-9]+(?:_[a-z0-9]+)*)\.sql$`)

// migrationLockKey serializes concurrent `migrate up` runs (for example two
// Kubernetes Job pods) with a session-level advisory lock. The value is an
// arbitrary constant unique to this application.
const migrationLockKey int64 = 0x6d65646961617069 // "mediaapi"

// Migration is one versioned schema change.
type Migration struct {
	Version  int64
	Name     string
	SQL      string
	Checksum string // hex SHA-256 of SQL
}

// MigrationStatus describes the database schema relative to this build.
type MigrationStatus struct {
	Current int64 // highest applied version (0 if none)
	Latest  int64 // highest embedded version
	Pending []Migration
}

// Migrations returns the embedded migrations in version order. Versions
// must be contiguous from 1 so that a missing file is detected.
func Migrations() ([]Migration, error) { return loadMigrations(migrationFiles, "migrations") }

func loadMigrations(fsys fs.FS, dir string) ([]Migration, error) {
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return nil, fmt.Errorf("postgres: read migrations: %w", err)
	}
	var out []Migration
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		m := migrationName.FindStringSubmatch(e.Name())
		if m == nil {
			return nil, fmt.Errorf("postgres: migration %q: name must match NNNN_description.sql", e.Name())
		}
		v, _ := strconv.ParseInt(m[1], 10, 64)
		body, err := fs.ReadFile(fsys, dir+"/"+e.Name())
		if err != nil {
			return nil, fmt.Errorf("postgres: read migration %q: %w", e.Name(), err)
		}
		sum := sha256.Sum256(body)
		out = append(out, Migration{Version: v, Name: m[2], SQL: string(body), Checksum: hex.EncodeToString(sum[:])})
	}
	slices.SortFunc(out, func(a, b Migration) int { return cmp.Compare(a.Version, b.Version) })
	for i, m := range out {
		if m.Version != int64(i+1) {
			return nil, fmt.Errorf("postgres: migration versions must be contiguous from 0001; found %04d at position %d", m.Version, i+1)
		}
	}
	return out, nil
}

const createMigrationsTable = `
CREATE TABLE IF NOT EXISTS schema_migrations (
    version    bigint PRIMARY KEY,
    name       text        NOT NULL,
    checksum   text        NOT NULL,
    applied_at timestamptz NOT NULL DEFAULT now()
)`

type appliedMigration struct {
	version  int64
	name     string
	checksum string
}

// Status reports applied and pending migrations without changing anything.
// A database that has never been migrated reports Current 0.
func Status(ctx context.Context, db *sql.DB) (MigrationStatus, error) {
	all, err := Migrations()
	if err != nil {
		return MigrationStatus{}, err
	}
	var exists bool
	if err := db.QueryRowContext(ctx, `SELECT to_regclass('schema_migrations') IS NOT NULL`).Scan(&exists); err != nil {
		return MigrationStatus{}, fmt.Errorf("postgres: read schema version: %w", err)
	}
	var applied []appliedMigration
	if exists {
		if applied, err = readApplied(ctx, db); err != nil {
			return MigrationStatus{}, err
		}
	}
	return plan(all, applied)
}

type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func readApplied(ctx context.Context, q querier) ([]appliedMigration, error) {
	rows, err := q.QueryContext(ctx, `SELECT version, name, checksum FROM schema_migrations ORDER BY version`)
	if err != nil {
		return nil, fmt.Errorf("postgres: read schema_migrations: %w", err)
	}
	defer rows.Close()
	var out []appliedMigration
	for rows.Next() {
		var a appliedMigration
		if err := rows.Scan(&a.version, &a.name, &a.checksum); err != nil {
			return nil, fmt.Errorf("postgres: read schema_migrations: %w", err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres: read schema_migrations: %w", err)
	}
	return out, nil
}

// plan verifies that applied migrations are a prefix of the embedded ones
// with identical checksums, and returns what remains to be applied.
func plan(all []Migration, applied []appliedMigration) (MigrationStatus, error) {
	st := MigrationStatus{}
	if len(all) > 0 {
		st.Latest = all[len(all)-1].Version
	}
	for i, a := range applied {
		if i >= len(all) {
			return st, fmt.Errorf("postgres: database has migration %04d (%s) which this build does not know; it was migrated by a newer release", a.version, a.name)
		}
		m := all[i]
		if a.version != m.Version {
			return st, fmt.Errorf("postgres: schema_migrations is inconsistent: expected version %04d, found %04d", m.Version, a.version)
		}
		if a.checksum != m.Checksum {
			return st, fmt.Errorf("postgres: migration %04d_%s was modified after it was applied (checksum mismatch); add a new migration instead", m.Version, m.Name)
		}
		st.Current = a.version
	}
	st.Pending = all[len(applied):]
	return st, nil
}

// Migrate applies all pending migrations and returns the ones it applied.
// It is safe to run repeatedly and concurrently: runs are serialized with an
// advisory lock, already-applied versions are skipped after checksum
// verification, and each migration commits atomically with its
// schema_migrations row.
func Migrate(ctx context.Context, db *sql.DB) ([]Migration, error) {
	all, err := Migrations()
	if err != nil {
		return nil, err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("postgres: migrate: acquire connection: %w", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, migrationLockKey); err != nil {
		return nil, fmt.Errorf("postgres: migrate: acquire lock: %w", err)
	}
	defer func() {
		// Use a fresh context: the caller's may already be cancelled. If the
		// unlock fails, closing the session releases the lock anyway.
		uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, err := conn.ExecContext(uctx, `SELECT pg_advisory_unlock($1)`, migrationLockKey); err != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn }) // drop the session from the pool
		}
	}()

	if _, err := conn.ExecContext(ctx, createMigrationsTable); err != nil {
		return nil, fmt.Errorf("postgres: migrate: create schema_migrations: %w", err)
	}
	applied, err := readApplied(ctx, conn)
	if err != nil {
		return nil, err
	}
	st, err := plan(all, applied)
	if err != nil {
		return nil, err
	}

	var done []Migration
	for _, m := range st.Pending {
		if err := applyOne(ctx, conn, m); err != nil {
			return done, err
		}
		done = append(done, m)
	}
	return done, nil
}

func applyOne(ctx context.Context, conn *sql.Conn, m Migration) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("postgres: migration %04d: begin: %w", m.Version, err)
	}
	defer func() { _ = tx.Rollback() }()
	// No arguments: pgx uses the simple protocol, which permits multiple
	// statements per migration file.
	if _, err := tx.ExecContext(ctx, m.SQL); err != nil {
		return fmt.Errorf("postgres: migration %04d_%s failed: %w", m.Version, m.Name, err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO schema_migrations (version, name, checksum) VALUES ($1, $2, $3)`,
		m.Version, m.Name, m.Checksum); err != nil {
		return fmt.Errorf("postgres: migration %04d: record: %w", m.Version, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("postgres: migration %04d: commit: %w", m.Version, err)
	}
	return nil
}
