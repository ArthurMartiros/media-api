// Package postgres implements the repository interfaces on PostgreSQL using
// database/sql with the pgx driver.
//
// The schema is managed by versioned, embedded migrations (see migrate.go)
// that are applied explicitly with `media-api migrate up`; opening a Store
// never changes the schema, it only verifies that the schema is current.
package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"media-api/internal/repository"
	"media-api/internal/security"
)

// Options configure the connection pool. Zero values select the defaults
// below.
type Options struct {
	// URL is a postgres:// connection string. It is a secret: it is never
	// logged and never included in returned errors.
	URL             string
	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration
	ConnMaxIdleTime time.Duration
	// ConnectTimeout bounds the initial connection check in Open.
	ConnectTimeout time.Duration
	// ApplicationName is reported in pg_stat_activity.
	ApplicationName string
}

// Pool defaults: small and bounded. A stateless API replica needs few
// connections; total connections = replicas x MaxOpenConns must stay below
// the server's max_connections.
const (
	DefaultMaxOpenConns    = 10
	DefaultMaxIdleConns    = 5
	DefaultConnMaxLifetime = 30 * time.Minute
	DefaultConnMaxIdleTime = 5 * time.Minute
	DefaultConnectTimeout  = 5 * time.Second
)

// ErrInvalidURL is returned for a connection string pgx cannot parse. The
// parser's message is deliberately dropped because it can echo the string.
var ErrInvalidURL = errors.New("postgres: invalid connection URL")

// ErrSchemaOutdated is returned by Open when migrations are pending.
var ErrSchemaOutdated = errors.New("postgres: database schema is not up to date")

// Store implements repository.Store on a PostgreSQL database.
type Store struct {
	db *sql.DB
}

var _ repository.Store = (*Store)(nil)

func (o Options) withDefaults() Options {
	if o.MaxOpenConns <= 0 {
		o.MaxOpenConns = DefaultMaxOpenConns
	}
	if o.MaxIdleConns <= 0 {
		o.MaxIdleConns = DefaultMaxIdleConns
	}
	o.MaxIdleConns = min(o.MaxIdleConns, o.MaxOpenConns)
	if o.ConnMaxLifetime <= 0 {
		o.ConnMaxLifetime = DefaultConnMaxLifetime
	}
	if o.ConnMaxIdleTime <= 0 {
		o.ConnMaxIdleTime = DefaultConnMaxIdleTime
	}
	if o.ConnectTimeout <= 0 {
		o.ConnectTimeout = DefaultConnectTimeout
	}
	if o.ApplicationName == "" {
		o.ApplicationName = "media-api"
	}
	return o
}

// OpenDB returns a configured *sql.DB without connecting. Callers own the
// returned handle and must Close it.
func OpenDB(o Options) (*sql.DB, error) {
	o = o.withDefaults()
	cfg, err := pgx.ParseConfig(o.URL)
	if err != nil {
		return nil, ErrInvalidURL
	}
	if _, set := cfg.RuntimeParams["application_name"]; !set {
		cfg.RuntimeParams["application_name"] = o.ApplicationName
	}
	if cfg.ConnectTimeout == 0 || cfg.ConnectTimeout > o.ConnectTimeout {
		cfg.ConnectTimeout = o.ConnectTimeout
	}
	db := stdlib.OpenDB(*cfg)
	db.SetMaxOpenConns(o.MaxOpenConns)
	db.SetMaxIdleConns(o.MaxIdleConns)
	db.SetConnMaxLifetime(o.ConnMaxLifetime)
	db.SetConnMaxIdleTime(o.ConnMaxIdleTime)
	return db, nil
}

// Open connects to PostgreSQL, verifies connectivity and that all embedded
// migrations have been applied, and returns a Store. It fails fast so that a
// misconfigured deployment never becomes ready.
func Open(ctx context.Context, o Options) (*Store, error) {
	o = o.withDefaults()
	db, err := OpenDB(o)
	if err != nil {
		return nil, err
	}
	cctx, cancel := context.WithTimeout(ctx, o.ConnectTimeout)
	defer cancel()
	if err := db.PingContext(cctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("postgres: connect: %w", err)
	}
	if err := checkSchema(cctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

// NewStore wraps an existing handle (for tests and tools). The schema is
// not checked.
func NewStore(db *sql.DB) *Store { return &Store{db: db} }

// Close releases all pooled connections. Idle connections are closed
// immediately; in-use ones once their query finishes.
func (s *Store) Close() error { return s.db.Close() }

func checkSchema(ctx context.Context, db *sql.DB) error {
	status, err := Status(ctx, db)
	if err != nil {
		return err
	}
	if len(status.Pending) > 0 {
		return fmt.Errorf("%w: at version %d, this build requires %d; run `media-api migrate up`",
			ErrSchemaOutdated, status.Current, status.Latest)
	}
	return nil
}

// GetUser implements repository.UserRepository.
func (s *Store) GetUser(ctx context.Context, id string) (repository.User, error) {
	if err := ctx.Err(); err != nil {
		return repository.User{}, err
	}
	var u repository.User
	err := s.db.QueryRowContext(ctx,
		`SELECT id, email, display_name, disabled FROM users WHERE id = $1`, id).
		Scan(&u.ID, &u.Email, &u.DisplayName, &u.Disabled)
	if err != nil {
		return repository.User{}, mapErr("get user", err)
	}
	return u, nil
}

// GetMedia implements repository.MediaRepository.
func (s *Store) GetMedia(ctx context.Context, id string) (repository.Media, error) {
	if err := ctx.Err(); err != nil {
		return repository.Media{}, err
	}
	var (
		m      repository.Media
		status string
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT id, owner_id, title, description, duration_seconds, status, manifest_path, created_at
		   FROM media WHERE id = $1`, id).
		Scan(&m.ID, &m.OwnerID, &m.Title, &m.Description, &m.DurationSeconds, &status, &m.ManifestPath, &m.CreatedAt)
	if err != nil {
		return repository.Media{}, mapErr("get media", err)
	}
	m.Status = repository.MediaStatus(status)
	m.CreatedAt = m.CreatedAt.UTC()
	// Defense in depth: values flow into CloudFront policies and URLs, so
	// rows that bypassed the schema checks are refused, not served.
	if !security.ValidMediaID(m.ID) || !security.ValidManifestPath(m.ManifestPath) {
		return repository.Media{}, fmt.Errorf("postgres: get media: row %q failed validation", id)
	}
	return m, nil
}

// GetGrant implements repository.AccessRepository.
func (s *Store) GetGrant(ctx context.Context, userID, mediaID string) (repository.Grant, error) {
	if err := ctx.Err(); err != nil {
		return repository.Grant{}, err
	}
	var (
		g       repository.Grant
		expires sql.NullTime
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT user_id, media_id, expires_at FROM access_grants WHERE user_id = $1 AND media_id = $2`,
		userID, mediaID).
		Scan(&g.UserID, &g.MediaID, &expires)
	if err != nil {
		return repository.Grant{}, mapErr("get grant", err)
	}
	if expires.Valid {
		g.ExpiresAt = expires.Time.UTC()
	}
	return g, nil
}

// listAccessibleSQL returns the IDs a user owns or holds an active grant
// for, in byte order after a keyset cursor. Each branch is an index range
// scan (media_owner_id_id_idx, access_grants primary key) limited before
// the merge, so cost is bounded by the page size, not the catalogue size.
const listAccessibleSQL = `
(SELECT id FROM media
  WHERE owner_id = $1 AND id > $2
  ORDER BY id LIMIT $4)
UNION
(SELECT media_id FROM access_grants
  WHERE user_id = $1 AND media_id > $2 AND (expires_at IS NULL OR expires_at > $3)
  ORDER BY media_id LIMIT $4)
ORDER BY 1
LIMIT $4`

// ListAccessibleMediaIDs implements repository.AccessRepository.
func (s *Store) ListAccessibleMediaIDs(ctx context.Context, userID, afterID string, limit int, now time.Time) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, listAccessibleSQL, userID, afterID, now.UTC(), limit)
	if err != nil {
		return nil, mapErr("list accessible media", err)
	}
	defer rows.Close()
	out := make([]string, 0, limit)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, mapErr("list accessible media", err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, mapErr("list accessible media", err)
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// Ping implements repository.Pinger.
func (s *Store) Ping(ctx context.Context) error {
	if err := s.db.PingContext(ctx); err != nil {
		return fmt.Errorf("postgres: ping: %w", err)
	}
	return nil
}

// mapErr converts sql.ErrNoRows to repository.ErrNotFound and annotates
// other errors. Context errors stay matchable with errors.Is.
func mapErr(op string, err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return repository.ErrNotFound
	}
	return fmt.Errorf("postgres: %s: %w", op, err)
}
