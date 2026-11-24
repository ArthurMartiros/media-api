package repository

import (
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"media-api/internal/config"
	"media-api/internal/security"
)

// Field limits shared with the database schema (migrations 0001 and 0002).
const (
	MaxOwnerIDLength       = 255
	MaxTitleLength         = 500
	MaxFailureReasonLength = 1000
	// MaxSourceTokenLength bounds stored ETags and version IDs.
	MaxSourceTokenLength = 1024
)

// transitions is the media lifecycle. Every status change goes through it;
// a status never changes to itself.
//
//	pending_upload ─▶ uploaded ─▶ processing ─▶ ready ◀─▶ disabled
//	      ▲  │            │            │
//	      │  └────────────┴────────────┴─▶ failed ─▶ disabled
//	      └──────────────────────────────────┘ (retry)
//
// Any state except disabled can be disabled. disabled → ready re-publishes
// media that was published before (PublishedAt set); nothing else leaves
// disabled.
var transitions = map[MediaStatus][]MediaStatus{
	MediaStatusPendingUpload: {MediaStatusUploaded, MediaStatusFailed, MediaStatusDisabled},
	MediaStatusUploaded:      {MediaStatusProcessing, MediaStatusFailed, MediaStatusDisabled},
	MediaStatusProcessing:    {MediaStatusReady, MediaStatusFailed, MediaStatusDisabled},
	MediaStatusReady:         {MediaStatusDisabled},
	MediaStatusFailed:        {MediaStatusPendingUpload, MediaStatusDisabled},
	MediaStatusDisabled:      {MediaStatusReady},
}

// CanTransition reports whether the lifecycle allows from → to. Inputs and
// row preconditions are checked separately by MediaTransition.
func CanTransition(from, to MediaStatus) bool {
	for _, s := range transitions[from] {
		if s == to {
			return true
		}
	}
	return false
}

// MediaTransition is a requested status change. From is the status the
// caller observed; the change applies only if the stored status still
// equals it (optimistic concurrency), so two writers can never silently
// overwrite each other.
type MediaTransition struct {
	MediaID string
	From    MediaStatus
	To      MediaStatus
	// SourceObjectKey is required when To is uploaded, and must be empty
	// otherwise.
	SourceObjectKey string
	// ManifestPath may be set only for processing → ready. It is required
	// there if the media has no manifest path yet.
	ManifestPath string
	// FailureReason is required when To is failed, and must be empty
	// otherwise.
	FailureReason string
	// SourceVersionID, SourceETag, SourceSizeBytes and SourceContentType
	// are the verified object metadata, required when To is uploaded and
	// empty otherwise. Size and content type must equal the media's
	// declared upload. They are persisted atomically with the transition.
	SourceVersionID   string
	SourceETag        string
	SourceSizeBytes   int64
	SourceContentType string
	// AllowMissingVersionID accepts an uploaded transition without a
	// version ID. Only for unversioned buckets (local emulators): callers
	// must set it only when APP_ENV=local. Without a version ID, later
	// overwrites of the source object cannot be told apart.
	AllowMissingVersionID bool
	// At is the time of the change. It sets PublishedAt on first
	// publication and the row's updated_at.
	At time.Time
}

// Validate checks the request on its own, before any record is read.
func (t MediaTransition) Validate() error {
	bad := func(format string, a ...any) error {
		return fmt.Errorf("%w: %s", ErrInvalidTransition, fmt.Sprintf(format, a...))
	}
	switch {
	case !security.ValidMediaID(t.MediaID):
		return bad("invalid media ID")
	case !t.From.Valid() || !t.To.Valid():
		return bad("unknown status")
	case !CanTransition(t.From, t.To):
		return bad("%s → %s is not allowed", t.From, t.To)
	case t.At.IsZero():
		return bad("transition time is required")
	}

	if t.To == MediaStatusUploaded {
		if !security.ValidObjectKey(t.SourceObjectKey) {
			return bad("a valid source object key is required")
		}
	} else if t.SourceObjectKey != "" {
		return bad("source object key is only accepted when moving to %s", MediaStatusUploaded)
	}

	if t.To == MediaStatusUploaded {
		switch {
		case !validSourceToken(t.SourceETag):
			return bad("a valid source ETag is required")
		case t.SourceSizeBytes < 1 || t.SourceSizeBytes > config.MaxUploadMaxBytes:
			return bad("a valid source size is required")
		case !validUploadContentType(t.SourceContentType):
			return bad("a supported source content type is required")
		case t.SourceVersionID == "" && !t.AllowMissingVersionID:
			return bad("a source version ID is required")
		case t.SourceVersionID != "" && !validSourceToken(t.SourceVersionID):
			return bad("invalid source version ID")
		}
	} else if t.SourceVersionID != "" || t.SourceETag != "" || t.SourceSizeBytes != 0 || t.SourceContentType != "" || t.AllowMissingVersionID {
		return bad("verified source metadata is only accepted when moving to %s", MediaStatusUploaded)
	}

	if t.To == MediaStatusFailed {
		if err := validFailureReason(t.FailureReason); err != nil {
			return bad("%v", err)
		}
	} else if t.FailureReason != "" {
		return bad("failure reason is only accepted when moving to %s", MediaStatusFailed)
	}

	if t.ManifestPath != "" {
		if t.From != MediaStatusProcessing || t.To != MediaStatusReady {
			return bad("manifest path is only accepted for %s → %s", MediaStatusProcessing, MediaStatusReady)
		}
		if !security.ValidManifestPath(t.ManifestPath) {
			return bad("invalid manifest path")
		}
	}
	return nil
}

// ApplyTransition returns m after the transition t, or an error and the
// unchanged state. It is the single implementation of the lifecycle rules
// used by every adapter; adapters only make it atomic.
func ApplyTransition(m Media, t MediaTransition) (Media, error) {
	if err := t.Validate(); err != nil {
		return Media{}, err
	}
	if m.ID != t.MediaID {
		return Media{}, fmt.Errorf("%w: record does not match the request", ErrInvalidTransition)
	}
	if m.Status != t.From {
		return Media{}, fmt.Errorf("%w: expected %s, found %s", ErrStatusConflict, t.From, m.Status)
	}

	out := m
	out.Status = t.To
	at := NormalizeTime(t.At)
	switch t.To {
	case MediaStatusUploaded:
		switch {
		case m.UploadContentType == "":
			return Media{}, fmt.Errorf("%w: media has no declared upload", ErrInvalidTransition)
		case t.SourceSizeBytes != m.UploadSizeBytes || t.SourceContentType != m.UploadContentType:
			return Media{}, fmt.Errorf("%w: the stored object does not match the declared upload", ErrInvalidTransition)
		}
		out.SourceObjectKey = t.SourceObjectKey
		out.SourceVersionID = t.SourceVersionID
		out.SourceETag = t.SourceETag
		out.SourceSizeBytes = t.SourceSizeBytes
		out.SourceContentType = t.SourceContentType
	case MediaStatusFailed:
		out.FailureReason = t.FailureReason
	case MediaStatusPendingUpload:
		// Retry after a failure: a fresh upload of the same declared object
		// is expected, so everything learned from the previous one is
		// discarded.
		out.FailureReason = ""
		out.SourceObjectKey = ""
		out.SourceVersionID = ""
		out.SourceETag = ""
		out.SourceSizeBytes = 0
		out.SourceContentType = ""
	case MediaStatusReady:
		if t.From == MediaStatusDisabled && m.PublishedAt.IsZero() {
			return Media{}, fmt.Errorf("%w: media that was never published cannot be re-enabled", ErrInvalidTransition)
		}
		if t.ManifestPath != "" {
			out.ManifestPath = t.ManifestPath
		}
		if out.ManifestPath == "" {
			return Media{}, fmt.Errorf("%w: a manifest path is required to publish", ErrInvalidTransition)
		}
		if out.PublishedAt.IsZero() {
			out.PublishedAt = at
		}
	}
	if err := ValidateMedia(out); err != nil {
		return Media{}, fmt.Errorf("%w: %w", ErrInvalidTransition, err)
	}
	return out, nil
}

// NewPendingMedia validates m as a record for CreateMedia and returns it
// with timestamps normalized. Only the descriptive fields and the upload
// declaration (UploadContentType, UploadSizeBytes) may be set, and the
// declaration is required.
func NewPendingMedia(m Media) (Media, error) {
	switch {
	case m.Status != MediaStatusPendingUpload:
		return Media{}, fmt.Errorf("%w: new media must be %s", ErrInvalidMedia, MediaStatusPendingUpload)
	case m.ManifestPath != "" || m.SourceObjectKey != "" || m.FailureReason != "" || !m.PublishedAt.IsZero() ||
		m.SourceVersionID != "" || m.SourceETag != "" || m.SourceSizeBytes != 0 || m.SourceContentType != "":
		return Media{}, fmt.Errorf("%w: lifecycle fields must be empty on creation", ErrInvalidMedia)
	case m.CreatedAt.IsZero():
		return Media{}, fmt.Errorf("%w: creation time is required", ErrInvalidMedia)
	}
	m.CreatedAt = NormalizeTime(m.CreatedAt)
	m.UploadURLExpiresAt = NormalizeTime(m.UploadURLExpiresAt)
	if err := ValidateMedia(m); err != nil {
		return Media{}, err
	}
	return m, nil
}

// ValidateMedia checks the invariants of a stored media record. The
// database enforces the same rules with CHECK constraints; the application
// checks them too because media values flow into CloudFront policies.
func ValidateMedia(m Media) error {
	bad := func(format string, a ...any) error {
		return fmt.Errorf("%w: media %q: %s", ErrInvalidMedia, m.ID, fmt.Sprintf(format, a...))
	}
	switch {
	case !security.ValidMediaID(m.ID):
		return bad("invalid id")
	case m.OwnerID == "" || utf8.RuneCountInString(m.OwnerID) > MaxOwnerIDLength:
		return bad("invalid owner id")
	case m.Title == "" || utf8.RuneCountInString(m.Title) > MaxTitleLength:
		return bad("title must be 1-%d characters", MaxTitleLength)
	case m.DurationSeconds < 0:
		return bad("negative duration")
	case !m.Status.Valid():
		return bad("invalid status %q", m.Status)
	}

	if m.ManifestPath == "" {
		if m.Status == MediaStatusReady {
			return bad("ready media requires a manifest path")
		}
	} else if !security.ValidManifestPath(m.ManifestPath) {
		return bad("invalid manifestPath")
	}

	if m.SourceObjectKey == "" {
		if m.Status == MediaStatusUploaded {
			return bad("uploaded media requires a source object key")
		}
	} else if !security.ValidObjectKey(m.SourceObjectKey) {
		return bad("invalid source object key")
	}

	switch {
	case m.Status == MediaStatusFailed && m.FailureReason == "":
		return bad("failed media requires a failure reason")
	case m.FailureReason != "" && m.Status != MediaStatusFailed && m.Status != MediaStatusDisabled:
		return bad("failure reason is only kept on failed or disabled media")
	case m.FailureReason != "":
		if err := validFailureReason(m.FailureReason); err != nil {
			return bad("%v", err)
		}
	}

	if !m.PublishedAt.IsZero() && m.Status != MediaStatusReady && m.Status != MediaStatusDisabled {
		return bad("only ready or disabled media can have a publication time")
	}

	// Declared upload: both fields or neither (media predating uploads).
	switch {
	case (m.UploadContentType == "") != (m.UploadSizeBytes == 0):
		return bad("upload content type and size must be declared together")
	case m.UploadContentType != "" && !validUploadContentType(m.UploadContentType):
		return bad("unsupported declared upload content type")
	case m.UploadSizeBytes < 0 || m.UploadSizeBytes > config.MaxUploadMaxBytes:
		return bad("declared upload size is out of range")
	case m.Status == MediaStatusPendingUpload && m.UploadContentType == "":
		return bad("pending uploads require a declared content type and size")
	case m.Status == MediaStatusPendingUpload && m.UploadURLExpiresAt.IsZero():
		return bad("pending uploads require the expiry of their latest upload URL")
	case !m.UploadURLExpiresAt.IsZero() && (m.UploadContentType == "" || !m.UploadURLExpiresAt.After(m.CreatedAt)):
		return bad("an upload URL expiry requires a declared upload and must be after creation")
	case m.Status == MediaStatusPendingUpload && (m.SourceObjectKey != "" || m.SourceVersionID != "" ||
		m.SourceETag != "" || m.SourceSizeBytes != 0 || m.SourceContentType != ""):
		// Nothing has been uploaded or verified yet: the key and the
		// verified source are recorded only by pending_upload → uploaded
		// and cleared again on retry.
		return bad("pending uploads must not have a source object key or verified source metadata")
	}

	// Verified source: ETag, size and content type together (a version ID
	// only with them), only for a recorded source key and declared upload,
	// and equal to the declaration. Uploaded media must have one.
	verified := m.SourceETag != ""
	switch {
	case verified != (m.SourceSizeBytes != 0) || verified != (m.SourceContentType != ""):
		return bad("verified source ETag, size and content type must be set together")
	case m.SourceVersionID != "" && !verified:
		return bad("a source version ID requires verified source metadata")
	case verified && !validSourceToken(m.SourceETag):
		return bad("invalid source ETag")
	case m.SourceVersionID != "" && !validSourceToken(m.SourceVersionID):
		return bad("invalid source version ID")
	case verified && (m.SourceSizeBytes < 1 || m.SourceSizeBytes > config.MaxUploadMaxBytes):
		return bad("verified source size is out of range")
	case verified && !validUploadContentType(m.SourceContentType):
		return bad("unsupported verified source content type")
	case verified && m.SourceObjectKey == "":
		return bad("verified source metadata requires a source object key")
	case verified && m.UploadContentType == "":
		return bad("verified source metadata requires a declared upload")
	case verified && (m.SourceSizeBytes != m.UploadSizeBytes || m.SourceContentType != m.UploadContentType):
		return bad("verified source does not match the declared upload")
	case m.Status == MediaStatusUploaded && !verified:
		return bad("uploaded media requires verified source metadata")
	}
	return nil
}

// validUploadContentType reports whether ct is one of the supported upload
// content types (config.UploadContentTypes; exact, lowercase match).
func validUploadContentType(ct string) bool {
	for _, v := range config.UploadContentTypes() {
		if ct == v {
			return true
		}
	}
	return false
}

// validSourceToken accepts an ETag or version ID as reported by the store:
// 1 to MaxSourceTokenLength printable ASCII characters without spaces.
func validSourceToken(v string) bool {
	if v == "" || len(v) > MaxSourceTokenLength {
		return false
	}
	for i := 0; i < len(v); i++ {
		if v[i] < 0x21 || v[i] > 0x7e {
			return false
		}
	}
	return true
}

func validFailureReason(r string) error {
	switch {
	case strings.TrimSpace(r) == "":
		return fmt.Errorf("a failure reason is required")
	case !utf8.ValidString(r) || utf8.RuneCountInString(r) > MaxFailureReasonLength:
		return fmt.Errorf("failure reason must be valid text of at most %d characters", MaxFailureReasonLength)
	case strings.ContainsFunc(r, unicode.IsControl):
		return fmt.Errorf("failure reason must not contain control characters")
	}
	return nil
}

// NormalizeTime returns t in UTC at microsecond precision (PostgreSQL
// timestamptz resolution) without a monotonic clock reading, so values
// compare equal across adapters.
func NormalizeTime(t time.Time) time.Time {
	return t.UTC().Truncate(time.Microsecond)
}

// LegacyUploadURLLifetime is the longest possible upload URL lifetime
// (S3_UPLOAD_URL_TTL_SECONDS maximum). Pending uploads without a recorded
// URL expiry are treated as having a URL valid this long from load or
// migration time (migration 0004 does the same).
const LegacyUploadURLLifetime = time.Hour

// WithLegacyDefaults fills lifecycle fields that datasets written before
// they existed do not carry: ready media is treated as published when it
// was created, and a pending upload without a URL expiry gets the
// conservative now + LegacyUploadURLLifetime.
func WithLegacyDefaults(m Media, now time.Time) Media {
	if m.Status == MediaStatusReady && m.PublishedAt.IsZero() {
		m.PublishedAt = m.CreatedAt
	}
	if m.Status == MediaStatusPendingUpload && m.UploadURLExpiresAt.IsZero() {
		m.UploadURLExpiresAt = now.Add(LegacyUploadURLLifetime)
	}
	return m
}
