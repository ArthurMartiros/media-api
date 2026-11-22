package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"media-api/internal/repository"
)

// Dataset is the set of records Import loads. Validate it first (for
// example with memory.Dataset.Validate); the schema constraints are a second
// line of defence.
type Dataset struct {
	Users  []repository.User
	Media  []repository.Media
	Grants []repository.Grant
}

// ImportResult counts rows inserted by Import. Existing rows are skipped.
type ImportResult struct {
	Users, Media, Grants int
}

// Import inserts the dataset in a single transaction. Rows whose primary key
// already exists are left untouched (ON CONFLICT DO NOTHING), so running the
// same import twice is harmless. It is intended for explicitly requested
// development seeding and one-off data loads, never for API startup.
func Import(ctx context.Context, db *sql.DB, ds Dataset) (ImportResult, error) {
	var res ImportResult
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return res, fmt.Errorf("postgres: import: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	exec := func(what, q string, args ...any) (int, error) {
		r, err := tx.ExecContext(ctx, q, args...)
		if err != nil {
			return 0, fmt.Errorf("postgres: import %s: %w", what, err)
		}
		n, _ := r.RowsAffected()
		return int(n), nil
	}
	for _, u := range ds.Users {
		n, err := exec("user "+u.ID,
			`INSERT INTO users (id, email, display_name, disabled) VALUES ($1, $2, $3, $4)
			 ON CONFLICT (id) DO NOTHING`, u.ID, u.Email, u.DisplayName, u.Disabled)
		if err != nil {
			return res, err
		}
		res.Users += n
	}
	for _, m := range ds.Media {
		n, err := exec("media "+m.ID,
			`INSERT INTO media (id, owner_id, title, description, duration_seconds, status, manifest_path, created_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, COALESCE($8, now()))
			 ON CONFLICT (id) DO NOTHING`,
			m.ID, m.OwnerID, m.Title, m.Description, m.DurationSeconds, string(m.Status), m.ManifestPath, nullTime(m.CreatedAt))
		if err != nil {
			return res, err
		}
		res.Media += n
	}
	for _, g := range ds.Grants {
		n, err := exec("grant "+g.UserID+"/"+g.MediaID,
			`INSERT INTO access_grants (user_id, media_id, expires_at) VALUES ($1, $2, $3)
			 ON CONFLICT (user_id, media_id) DO NOTHING`, g.UserID, g.MediaID, nullTime(g.ExpiresAt))
		if err != nil {
			return res, err
		}
		res.Grants += n
	}
	if err := tx.Commit(); err != nil {
		return ImportResult{}, fmt.Errorf("postgres: import: commit: %w", err)
	}
	return res, nil
}

func nullTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}
