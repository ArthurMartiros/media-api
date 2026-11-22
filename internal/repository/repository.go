// Package repository defines the persistence contracts and domain records
// for users, media and access grants. Implementations live in
// sub-packages (memory today; a database adapter later).
package repository

import (
	"context"
	"errors"
	"time"
)

// ErrNotFound is returned when a record does not exist.
var ErrNotFound = errors.New("not found")

// User is an application user, keyed by the identity provider's subject.
type User struct {
	ID          string `json:"id"`
	Email       string `json:"email"`
	DisplayName string `json:"displayName"`
	Disabled    bool   `json:"disabled"`
}

// MediaStatus is the processing state of a media item.
type MediaStatus string

// Media status values. Only ready media can be played.
const (
	MediaStatusReady      MediaStatus = "ready"
	MediaStatusProcessing MediaStatus = "processing"
	MediaStatusDisabled   MediaStatus = "disabled"
)

// Media is a video whose HLS files live under
// s3://<bucket>/<prefix>/<ID>/ and are served through CloudFront.
type Media struct {
	ID              string      `json:"id"`
	OwnerID         string      `json:"ownerId"`
	Title           string      `json:"title"`
	Description     string      `json:"description"`
	DurationSeconds int         `json:"durationSeconds"`
	Status          MediaStatus `json:"status"`
	// ManifestPath is the master playlist relative to the media directory,
	// e.g. "master.m3u8".
	ManifestPath string    `json:"manifestPath"`
	CreatedAt    time.Time `json:"createdAt"`
}

// Grant gives a user access to another user's media item.
type Grant struct {
	UserID  string `json:"userId"`
	MediaID string `json:"mediaId"`
	// ExpiresAt is optional; the zero value means the grant does not expire.
	ExpiresAt time.Time `json:"expiresAt,omitzero"`
}

// Active reports whether the grant is valid at t.
func (g Grant) Active(t time.Time) bool {
	return g.ExpiresAt.IsZero() || t.Before(g.ExpiresAt)
}

// UserRepository reads users.
type UserRepository interface {
	GetUser(ctx context.Context, id string) (User, error)
}

// MediaRepository reads media metadata.
type MediaRepository interface {
	GetMedia(ctx context.Context, id string) (Media, error)
}

// AccessRepository reads authorization data.
type AccessRepository interface {
	// GetGrant returns the grant of mediaID to userID, or ErrNotFound.
	GetGrant(ctx context.Context, userID, mediaID string) (Grant, error)
	// ListAccessibleMediaIDs returns up to limit media IDs, in ascending
	// order and strictly greater than afterID, that userID owns or holds an
	// active grant for at time now. A persistent adapter implements this
	// as a single indexed query.
	ListAccessibleMediaIDs(ctx context.Context, userID, afterID string, limit int, now time.Time) ([]string, error)
}

// Pinger reports repository health for readiness probes.
type Pinger interface {
	Ping(ctx context.Context) error
}

// Store is the complete set of persistence contracts the application is
// wired with. Both the memory and the postgres adapters implement it.
type Store interface {
	UserRepository
	MediaRepository
	AccessRepository
	Pinger
}
