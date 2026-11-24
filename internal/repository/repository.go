// Package repository defines the persistence contracts and domain records
// for users, media and access grants. Implementations live in
// sub-packages (memory and postgres).
package repository

import (
	"context"
	"errors"
	"time"
)

// Errors returned by repositories. Adapters wrap them with context; match
// them with errors.Is.
var (
	// ErrNotFound is returned when a record does not exist.
	ErrNotFound = errors.New("not found")
	// ErrConflict is returned when a write collides with an existing record:
	// a duplicate media ID, or a source object key already recorded for
	// another media item.
	ErrConflict = errors.New("conflict")
	// ErrInvalidMedia is returned when a media record fails validation
	// (see ValidateMedia) or references an unknown owner.
	ErrInvalidMedia = errors.New("invalid media")
	// ErrInvalidTransition is returned for a status change that the
	// lifecycle does not allow, or whose inputs or preconditions are not met.
	ErrInvalidTransition = errors.New("invalid media status transition")
	// ErrStatusConflict is returned when the stored status differs from the
	// status the caller expected (MediaTransition.From): another writer got
	// there first, or the caller acted on stale data. Nothing is changed.
	ErrStatusConflict = errors.New("media status changed concurrently")
	// ErrPendingUploadLimit is returned by CreatePendingUpload when the owner
	// already has the maximum number of media items awaiting an upload.
	ErrPendingUploadLimit = errors.New("pending upload limit reached")
)

// FailureReasonUploadExpired is the failure reason recorded when a pending
// upload is expired by cleanup. It is stable: clients and operators may
// match on it.
const FailureReasonUploadExpired = "upload_expired"

// MaxExpireBatch bounds one ExpireStalePendingUploads call.
const MaxExpireBatch = 1000

// User is an application user, keyed by the identity provider's subject.
type User struct {
	ID          string `json:"id"`
	Email       string `json:"email"`
	DisplayName string `json:"displayName"`
	Disabled    bool   `json:"disabled"`
}

// MediaStatus is the lifecycle state of a media item. See lifecycle.go for
// the allowed transitions.
type MediaStatus string

// Media status values. Only ready media can be played; disabled media is
// hidden from everyone.
const (
	// MediaStatusPendingUpload: the record exists, the source is not uploaded.
	MediaStatusPendingUpload MediaStatus = "pending_upload"
	// MediaStatusUploaded: the source object is stored and recorded.
	MediaStatusUploaded MediaStatus = "uploaded"
	// MediaStatusProcessing: the source is being packaged into HLS.
	MediaStatusProcessing MediaStatus = "processing"
	// MediaStatusReady: published; HLS files exist under the media directory.
	MediaStatusReady MediaStatus = "ready"
	// MediaStatusFailed: upload or processing failed (see FailureReason).
	MediaStatusFailed MediaStatus = "failed"
	// MediaStatusDisabled: taken down; hidden from owner and grantees.
	MediaStatusDisabled MediaStatus = "disabled"
)

// MediaStatuses lists every valid status, in lifecycle order.
var MediaStatuses = []MediaStatus{
	MediaStatusPendingUpload, MediaStatusUploaded, MediaStatusProcessing,
	MediaStatusReady, MediaStatusFailed, MediaStatusDisabled,
}

// Valid reports whether s is a known status.
func (s MediaStatus) Valid() bool {
	for _, v := range MediaStatuses {
		if s == v {
			return true
		}
	}
	return false
}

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
	// e.g. "master.m3u8". It may be empty only before the media is ready.
	ManifestPath string    `json:"manifestPath"`
	CreatedAt    time.Time `json:"createdAt"`

	// SourceObjectKey is the bucket-relative key of the uploaded source
	// file. Empty until the upload is recorded. Internal: never exposed to
	// clients.
	SourceObjectKey string `json:"sourceObjectKey,omitempty"`
	// PublishedAt is when the media first became ready. Zero if it was
	// never published; kept when the media is later disabled.
	PublishedAt time.Time `json:"publishedAt,omitzero"`
	// FailureReason explains a failed upload or processing run. Set exactly
	// when Status is failed (and kept if the failed item is then disabled).
	// Internal: never exposed to clients.
	FailureReason string `json:"failureReason,omitempty"`

	// UploadContentType and UploadSizeBytes are what the client declared
	// when the upload was created. They are set on every pending_upload
	// record created through the upload workflow and kept afterwards; both
	// are empty for media that predates it.
	UploadContentType string `json:"uploadContentType,omitempty"`
	UploadSizeBytes   int64  `json:"uploadSizeBytes,omitempty"`
	// UploadURLExpiresAt is when the latest upload URL issued for this
	// media expires. It is set on creation, only ever moves later
	// (RecordUploadURL) and is required while the media is pending_upload;
	// stale-upload cleanup is based on it. Internal: never exposed.
	UploadURLExpiresAt time.Time `json:"uploadUrlExpiresAt,omitzero"`

	// The Source* fields describe the stored object exactly as the store
	// reported it when the upload was verified (pending_upload → uploaded).
	// Processing must read that exact version (SourceVersionID) and never
	// the latest one. SourceVersionID is empty only for unversioned buckets
	// (local emulators). All are empty when no upload was verified.
	SourceVersionID   string `json:"sourceVersionId,omitempty"`
	SourceETag        string `json:"sourceEtag,omitempty"`
	SourceSizeBytes   int64  `json:"sourceSizeBytes,omitempty"`
	SourceContentType string `json:"sourceContentType,omitempty"`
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

// MediaWriter changes media records. It is deliberately narrow: media is
// created in the pending_upload state and every later change is a status
// transition checked against the lifecycle (see MediaTransition). There is
// no general-purpose update, so fields cannot drift outside the lifecycle.
type MediaWriter interface {
	// CreateMedia inserts a new media item. m must be in the pending_upload
	// state with no lifecycle fields set, and its owner must exist. It
	// returns the stored record, ErrConflict if the ID is taken, or
	// ErrInvalidMedia.
	CreateMedia(ctx context.Context, m Media) (Media, error)
	// CreatePendingUpload is CreateMedia with an atomic per-owner cap: it
	// creates m only if its owner has fewer than limit media items in the
	// pending_upload state, and returns ErrPendingUploadLimit otherwise.
	// The check and the insert are one atomic step, also across processes
	// sharing the same database, so concurrent requests cannot exceed limit.
	CreatePendingUpload(ctx context.Context, m Media, limit int) (Media, error)
	// RecordUploadURL raises the recorded expiry of mediaID's latest upload
	// URL to expiresAt (never lowers it). It succeeds only while the media
	// is pending_upload and returns ErrNotFound or ErrStatusConflict
	// otherwise. A URL must not be handed out unless this succeeded.
	RecordUploadURL(ctx context.Context, mediaID string, expiresAt time.Time) error
	// ExpireStalePendingUploads moves at most limit (1..MaxExpireBatch)
	// pending uploads whose latest URL expired before cutoff to failed with
	// FailureReasonUploadExpired, oldest first, and returns their IDs.
	// Records locked by another transaction (for example a completion in
	// progress) are skipped, and concurrent callers never expire the same
	// record twice.
	ExpireStalePendingUploads(ctx context.Context, cutoff time.Time, limit int, at time.Time) ([]string, error)
	// TransitionMedia atomically moves a media item from t.From to t.To and
	// returns the updated record. It fails with ErrNotFound,
	// ErrStatusConflict (the stored status is not t.From),
	// ErrInvalidTransition or ErrConflict (source key already used), and
	// changes nothing in those cases.
	TransitionMedia(ctx context.Context, t MediaTransition) (Media, error)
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
