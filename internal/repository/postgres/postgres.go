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
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"

	"media-api/internal/repository"
)

// SQLSTATE codes mapped by mapWriteErr.
const (
	sqlStateUniqueViolation     = "23505"
	sqlStateForeignKeyViolation = "23503"
	sqlStateCheckViolation      = "23514"
	sqlStateNotNullViolation    = "23502"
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

var (
	_ repository.Store       = (*Store)(nil)
	_ repository.MediaWriter = (*Store)(nil)
)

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

// mediaColumns is the column list scanned by scanMedia.
const mediaColumns = `id, owner_id, title, description, duration_seconds, status, manifest_path, created_at,
       source_object_key, published_at, failure_reason,
       upload_content_type, upload_size_bytes,
       source_version_id, source_etag, source_size_bytes, source_content_type,
       upload_url_expires_at`

// rowScanner is satisfied by *sql.Row and *sql.Rows.
type rowScanner interface{ Scan(dest ...any) error }

func scanMedia(r rowScanner) (repository.Media, error) {
	var (
		m         repository.Media
		status    string
		sourceKey sql.NullString
		published sql.NullTime
		urlExpiry sql.NullTime
	)
	err := r.Scan(&m.ID, &m.OwnerID, &m.Title, &m.Description, &m.DurationSeconds, &status, &m.ManifestPath, &m.CreatedAt,
		&sourceKey, &published, &m.FailureReason,
		&m.UploadContentType, &m.UploadSizeBytes,
		&m.SourceVersionID, &m.SourceETag, &m.SourceSizeBytes, &m.SourceContentType,
		&urlExpiry)
	if err != nil {
		return repository.Media{}, err
	}
	m.Status = repository.MediaStatus(status)
	m.CreatedAt = m.CreatedAt.UTC()
	m.SourceObjectKey = sourceKey.String
	if published.Valid {
		m.PublishedAt = published.Time.UTC()
	}
	if urlExpiry.Valid {
		m.UploadURLExpiresAt = urlExpiry.Time.UTC()
	}
	return m, nil
}

// GetMedia implements repository.MediaRepository.
func (s *Store) GetMedia(ctx context.Context, id string) (repository.Media, error) {
	if err := ctx.Err(); err != nil {
		return repository.Media{}, err
	}
	m, err := scanMedia(s.db.QueryRowContext(ctx, `SELECT `+mediaColumns+` FROM media WHERE id = $1`, id))
	if err != nil {
		return repository.Media{}, mapErr("get media", err)
	}
	// Defense in depth: values flow into CloudFront policies and URLs, so
	// rows that bypassed the schema checks are refused, not served.
	if err := repository.ValidateMedia(m); err != nil {
		return repository.Media{}, fmt.Errorf("postgres: get media: row %q failed validation", id)
	}
	return m, nil
}

// CreateMedia implements repository.MediaWriter.
func (s *Store) CreateMedia(ctx context.Context, m repository.Media) (repository.Media, error) {
	if err := ctx.Err(); err != nil {
		return repository.Media{}, err
	}
	m, err := repository.NewPendingMedia(m)
	if err != nil {
		return repository.Media{}, err
	}
	if err := insertMedia(ctx, s.db, m); err != nil {
		return repository.Media{}, err
	}
	return m, nil
}

// pendingLockClass namespaces the per-owner advisory locks taken by
// CreatePendingUpload ("medi"). Two-key advisory locks do not share a key
// space with the single-key migration lock.
const pendingLockClass = 0x6d656469

// CreatePendingUpload implements repository.MediaWriter. A transaction-level
// advisory lock per owner serializes concurrent creations for that owner
// across every process using the database, so the count and the insert
// cannot be raced past the limit. The lock is released at commit or
// rollback.
func (s *Store) CreatePendingUpload(ctx context.Context, m repository.Media, limit int) (_ repository.Media, err error) {
	if err := ctx.Err(); err != nil {
		return repository.Media{}, err
	}
	if limit < 1 {
		return repository.Media{}, fmt.Errorf("%w: pending upload limit must be positive", repository.ErrInvalidMedia)
	}
	m, err = repository.NewPendingMedia(m)
	if err != nil {
		return repository.Media{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return repository.Media{}, mapErr("create pending upload: begin", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1, hashtext($2))`, pendingLockClass, m.OwnerID); err != nil {
		return repository.Media{}, mapErr("create pending upload: lock", err)
	}
	var pending int
	if err = tx.QueryRowContext(ctx,
		`SELECT count(*) FROM media WHERE owner_id = $1 AND status = 'pending_upload'`, m.OwnerID).Scan(&pending); err != nil {
		return repository.Media{}, mapErr("create pending upload: count", err)
	}
	if pending >= limit {
		err = repository.ErrPendingUploadLimit
		return repository.Media{}, err
	}
	if err = insertMedia(ctx, tx, m); err != nil {
		return repository.Media{}, err
	}
	if err = tx.Commit(); err != nil {
		return repository.Media{}, mapErr("create pending upload: commit", err)
	}
	return m, nil
}

// RecordUploadURL implements repository.MediaWriter. The update is
// conditional on the media still being pending, and GREATEST keeps the
// recorded expiry from moving earlier when renewals race.
func (s *Store) RecordUploadURL(ctx context.Context, mediaID string, expiresAt time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if expiresAt.IsZero() {
		return fmt.Errorf("%w: upload URL expiry is required", repository.ErrInvalidMedia)
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE media SET upload_url_expires_at = GREATEST(upload_url_expires_at, $2)
		  WHERE id = $1 AND status = 'pending_upload'`,
		mediaID, repository.NormalizeTime(expiresAt))
	if err != nil {
		return mapWriteErr("record upload URL", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return mapErr("record upload URL", err)
	} else if n == 1 {
		return nil
	}
	// Nothing updated: report whether the media is missing or moved on.
	var status string
	switch err := s.db.QueryRowContext(ctx, `SELECT status FROM media WHERE id = $1`, mediaID).Scan(&status); {
	case errors.Is(err, sql.ErrNoRows):
		return repository.ErrNotFound
	case err != nil:
		return mapErr("record upload URL", err)
	}
	return fmt.Errorf("%w: media is %s", repository.ErrStatusConflict, status)
}

// expireStaleSQL fails up to $2 pending uploads whose latest URL expired
// before $1, oldest first, in one statement. FOR UPDATE SKIP LOCKED makes
// concurrent cleaners (on any replica) take disjoint rows and skip rows a
// completion currently holds; the outer status predicate re-checks each row
// after locking.
const expireStaleSQL = `
WITH stale AS (
  SELECT id FROM media
   WHERE status = 'pending_upload' AND upload_url_expires_at < $1
   ORDER BY upload_url_expires_at, id
   LIMIT $2
   FOR UPDATE SKIP LOCKED)
UPDATE media m
   SET status = 'failed', failure_reason = $3, updated_at = $4
  FROM stale
 WHERE m.id = stale.id AND m.status = 'pending_upload'
RETURNING m.id`

// ExpireStalePendingUploads implements repository.MediaWriter.
func (s *Store) ExpireStalePendingUploads(ctx context.Context, cutoff time.Time, limit int, at time.Time) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if limit < 1 || limit > repository.MaxExpireBatch {
		return nil, fmt.Errorf("%w: batch size must be between 1 and %d", repository.ErrInvalidMedia, repository.MaxExpireBatch)
	}
	rows, err := s.db.QueryContext(ctx, expireStaleSQL, cutoff.UTC(), limit, repository.FailureReasonUploadExpired, repository.NormalizeTime(at))
	if err != nil {
		return nil, mapWriteErr("expire stale pending uploads", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, mapErr("expire stale pending uploads", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, mapErr("expire stale pending uploads", err)
	}
	slices.Sort(ids)
	return ids, nil
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func insertMedia(ctx context.Context, db execer, m repository.Media) error {
	_, err := db.ExecContext(ctx,
		`INSERT INTO media (id, owner_id, title, description, duration_seconds, status, manifest_path, created_at, updated_at,
		                    upload_content_type, upload_size_bytes, upload_url_expires_at)
		 VALUES ($1, $2, $3, $4, $5, $6, '', $7, $7, $8, $9, $10)`,
		m.ID, m.OwnerID, m.Title, m.Description, m.DurationSeconds, string(m.Status), m.CreatedAt,
		m.UploadContentType, m.UploadSizeBytes, nullTime(m.UploadURLExpiresAt))
	if err != nil {
		return mapWriteErr("create media", err)
	}
	return nil
}

// TransitionMedia implements repository.MediaWriter. The row is locked for
// the duration of the transaction, so concurrent transitions of the same
// media serialize: the first wins and the others see the new status and
// fail with ErrStatusConflict. The UPDATE repeats the status predicate as a
// second guard.
func (s *Store) TransitionMedia(ctx context.Context, t repository.MediaTransition) (_ repository.Media, err error) {
	if err := ctx.Err(); err != nil {
		return repository.Media{}, err
	}
	if err := t.Validate(); err != nil {
		return repository.Media{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return repository.Media{}, mapErr("transition media: begin", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	cur, err := scanMedia(tx.QueryRowContext(ctx, `SELECT `+mediaColumns+` FROM media WHERE id = $1 FOR UPDATE`, t.MediaID))
	if err != nil {
		return repository.Media{}, mapErr("transition media", err)
	}
	next, err := repository.ApplyTransition(cur, t)
	if err != nil {
		return repository.Media{}, err
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE media
		    SET status = $3, manifest_path = $4, source_object_key = $5, published_at = $6,
		        failure_reason = $7, updated_at = $8,
		        source_version_id = $9, source_etag = $10, source_size_bytes = $11, source_content_type = $12
		  WHERE id = $1 AND status = $2`,
		next.ID, string(t.From), string(next.Status), next.ManifestPath, nullString(next.SourceObjectKey),
		nullTime(next.PublishedAt), next.FailureReason, repository.NormalizeTime(t.At),
		next.SourceVersionID, next.SourceETag, next.SourceSizeBytes, next.SourceContentType)
	if err != nil {
		return repository.Media{}, mapWriteErr("transition media", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return repository.Media{}, fmt.Errorf("%w: expected %s", repository.ErrStatusConflict, t.From)
	}
	if err := tx.Commit(); err != nil {
		return repository.Media{}, mapErr("transition media: commit", err)
	}
	return next, nil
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

// mapWriteErr maps constraint violations to repository errors. Only the
// SQLSTATE class is used; the server message (which may echo values) is not
// included.
func mapWriteErr(op string, err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case sqlStateUniqueViolation:
			return fmt.Errorf("%w: postgres: %s: %s", repository.ErrConflict, op, pgErr.ConstraintName)
		case sqlStateForeignKeyViolation, sqlStateCheckViolation, sqlStateNotNullViolation:
			return fmt.Errorf("%w: postgres: %s: %s", repository.ErrInvalidMedia, op, pgErr.ConstraintName)
		}
	}
	return mapErr(op, err)
}

func nullString(v string) any {
	if v == "" {
		return nil
	}
	return v
}

// mapErr converts sql.ErrNoRows to repository.ErrNotFound and annotates
// other errors. Context errors stay matchable with errors.Is.
func mapErr(op string, err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return repository.ErrNotFound
	}
	return fmt.Errorf("postgres: %s: %w", op, err)
}
