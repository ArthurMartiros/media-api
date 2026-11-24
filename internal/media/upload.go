package media

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"media-api/internal/auth"
	"media-api/internal/authorization"
	"media-api/internal/config"
	"media-api/internal/objectstore"
	"media-api/internal/repository"
	"media-api/internal/security"
)

// HeadTimeout bounds the object-storage check of one completion attempt.
const HeadTimeout = 5 * time.Second

// maxIDAttempts bounds retries when a generated media ID already exists.
const maxIDAttempts = 3

// Upload errors returned by UploadService. ErrNotFound (missing media and
// authorization denials alike), ErrInvalidMediaID and ErrUnauthenticated
// are shared with Service.
var (
	// ErrForbidden: the caller is not a known, enabled user and may not
	// create media.
	ErrForbidden = errors.New("not allowed to create media")
	// ErrInvalidUpload: the upload request is malformed (for example an
	// empty or oversized title).
	ErrInvalidUpload = errors.New("invalid upload request")
	// ErrUnsupportedContentType: the declared content type is not allowed
	// by the upload policy.
	ErrUnsupportedContentType = errors.New("unsupported upload content type")
	// ErrInvalidUploadSize: the declared size is not between 1 byte and the
	// policy maximum.
	ErrInvalidUploadSize = errors.New("invalid upload size")
	// ErrNotPendingUpload: the media is not awaiting an upload (conflict).
	ErrNotPendingUpload = errors.New("media is not awaiting an upload")
	// ErrUploadIncomplete: no verifiable object exists yet (conflict). The
	// media is unchanged; the client may upload and complete again.
	ErrUploadIncomplete = errors.New("upload is not complete")
	// ErrUploadMismatch: the stored object differs from the declared upload
	// or cannot be verified (conflict). The media stays pending_upload.
	ErrUploadMismatch = errors.New("uploaded object does not match the declared upload")
	// ErrTooManyPendingUploads: the caller already has the configured
	// maximum of media items awaiting an upload (S3_MAX_PENDING_UPLOADS).
	ErrTooManyPendingUploads = errors.New("too many uploads are pending")
	// ErrUploadUnavailable: object storage did not answer in time or failed
	// (service unavailable). Timeouts also match context.DeadlineExceeded.
	ErrUploadUnavailable = errors.New("object storage is temporarily unavailable")
)

// UploadAuthorizer is the authorization surface used by UploadService.
// authorization.Service implements it.
type UploadAuthorizer interface {
	Authorize(ctx context.Context, subject string, m repository.Media, action authorization.Action) (authorization.Decision, error)
	AuthorizeCreate(ctx context.Context, subject string) (authorization.Decision, error)
}

// UploadDeps are UploadService dependencies.
type UploadDeps struct {
	Media  repository.MediaRepository
	Writer repository.MediaWriter
	Authz  UploadAuthorizer
	// Store must be built from the same configuration (s3.New(ctx, cfg) in
	// production, an objectstoretest.Fake with objectstore.PolicyFromConfig
	// in tests); NewUploadService checks that its policy matches cfg.
	Store  objectstore.Store
	Logger *slog.Logger
	Now    func() time.Time
	// NewID generates media IDs; it defaults to NewMediaID.
	NewID func() (string, error)
	// HeadTimeout overrides HeadTimeout for tests. Zero selects
	// HeadTimeout; larger values are capped to it.
	HeadTimeout time.Duration
}

// UploadService implements the upload use cases: creating media awaiting
// an upload, issuing presigned upload URLs and verifying completed uploads.
// It is HTTP-agnostic.
type UploadService struct {
	media       repository.MediaRepository
	writer      repository.MediaWriter
	authz       UploadAuthorizer
	store       objectstore.Store
	policy      objectstore.Policy
	logger      *slog.Logger
	now         func() time.Time
	newID       func() (string, error)
	headTimeout time.Duration
	maxPending  int
	// allowUnversioned is cfg.IsLocal(): only local development may accept
	// objects without a version ID (unversioned emulator buckets).
	allowUnversioned bool
}

// NewUploadService builds an UploadService for a validated configuration
// with uploads enabled. The unversioned-object waiver is derived from
// cfg.IsLocal() and cannot be set otherwise.
func NewUploadService(cfg *config.Config, d UploadDeps) (*UploadService, error) {
	if err := objectstore.CheckUploadConfig(cfg); err != nil {
		return nil, err
	}
	if d.Media == nil || d.Writer == nil || d.Authz == nil || d.Store == nil {
		return nil, errors.New("media: upload service dependencies are required")
	}
	want, err := objectstore.PolicyFromConfig(cfg)
	if err != nil {
		return nil, err
	}
	got := d.Store.Policy()
	if got.Prefix() != want.Prefix() || got.MaxBytes() != want.MaxBytes() || got.URLTTL() != want.URLTTL() ||
		!slices.Equal(got.ContentTypes(), want.ContentTypes()) {
		return nil, errors.New("media: object store policy does not match the configuration")
	}
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.NewID == nil {
		d.NewID = NewMediaID
	}
	if d.HeadTimeout <= 0 || d.HeadTimeout > HeadTimeout {
		d.HeadTimeout = HeadTimeout
	}
	return &UploadService{
		media: d.Media, writer: d.Writer, authz: d.Authz, store: d.Store, policy: got,
		logger: d.Logger, now: d.Now, newID: d.NewID, headTimeout: d.HeadTimeout,
		maxPending:       cfg.ObjectStore.S3.MaxPendingUploads,
		allowUnversioned: cfg.IsLocal(),
	}, nil
}

// NewMediaID returns a random, server-generated media ID ("vid-" and 32 hex
// characters) that satisfies security.ValidMediaID.
func NewMediaID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("media: generate ID: %w", err)
	}
	return "vid-" + hex.EncodeToString(b), nil
}

// CreateUploadRequest is a client's upload declaration. It deliberately has
// no key, bucket or other storage field: those are derived on the server.
type CreateUploadRequest struct {
	Title       string
	Description string
	// ContentType and SizeBytes declare the file the client will upload.
	// They are validated against the upload policy and bound into the
	// presigned request.
	ContentType string
	SizeBytes   int64
}

// UploadTicket is the presigned upload returned to the client. It holds
// only what the client needs to send the file; storage details (bucket,
// key, region, policy) are never included. UploadURL is a bearer
// capability until ExpiresAt: String, GoString and LogValue redact it, and
// HTTP responses carrying a ticket must be sent with Cache-Control: no-store.
type UploadTicket struct {
	UploadURL     string            `json:"uploadUrl"`
	Method        string            `json:"method"`
	Headers       map[string]string `json:"headers"`
	ContentLength int64             `json:"contentLength"`
	ExpiresAt     time.Time         `json:"expiresAt"`
}

// String implements fmt.Stringer without the URL.
func (t UploadTicket) String() string {
	return "UploadTicket{Method: " + t.Method + ", UploadURL: [REDACTED], ExpiresAt: " + t.ExpiresAt.UTC().Format(time.RFC3339) + "}"
}

// GoString implements fmt.GoStringer without the URL.
func (t UploadTicket) GoString() string { return t.String() }

// LogValue implements slog.LogValuer without the URL.
func (t UploadTicket) LogValue() slog.Value {
	return slog.GroupValue(slog.String("method", t.Method), slog.String("upload_url", "[REDACTED]"), slog.Time("expires_at", t.ExpiresAt))
}

func newTicket(p objectstore.PresignedPut) UploadTicket {
	return UploadTicket{
		UploadURL:     p.URL,
		Method:        p.Method,
		Headers:       maps.Clone(p.Headers),
		ContentLength: p.ContentLength,
		ExpiresAt:     p.ExpiresAt.UTC(),
	}
}

// UploadResult is a media item awaiting its upload plus the ticket to send
// it. Do not log it: it contains the ticket.
type UploadResult struct {
	Item   Item
	Upload UploadTicket
}

// CreateUpload creates a pending_upload media item owned by the caller and
// returns a presigned upload for its source.
func (s *UploadService) CreateUpload(ctx context.Context, p *auth.Principal, req CreateUploadRequest) (UploadResult, error) {
	if p == nil {
		return UploadResult{}, ErrUnauthenticated
	}
	// Authorize before looking at the request: unregistered or disabled
	// callers always get ErrForbidden, whatever they send, and learn
	// nothing about the upload policy.
	d, err := s.authz.AuthorizeCreate(ctx, p.Subject)
	if err != nil {
		return UploadResult{}, err
	}
	if !d.Allowed {
		s.logger.InfoContext(ctx, "media creation denied", slog.String("subject", p.Subject), slog.String("reason", string(d.Reason)))
		return UploadResult{}, ErrForbidden
	}
	switch {
	case strings.TrimSpace(req.Title) == "" || len([]rune(req.Title)) > repository.MaxTitleLength:
		return UploadResult{}, fmt.Errorf("%w: title must be 1-%d characters", ErrInvalidUpload, repository.MaxTitleLength)
	case !s.policy.Allows(req.ContentType):
		return UploadResult{}, ErrUnsupportedContentType
	case req.SizeBytes < 1 || req.SizeBytes > s.policy.MaxBytes():
		return UploadResult{}, fmt.Errorf("%w: size must be between 1 and %d bytes", ErrInvalidUploadSize, s.policy.MaxBytes())
	}

	var m repository.Media
	for attempt := 1; ; attempt++ {
		id, err := s.newID()
		if err != nil {
			return UploadResult{}, err
		}
		// The per-owner cap is checked atomically with the insert by the
		// shared metadata store.
		created := s.now()
		m, err = s.writer.CreatePendingUpload(ctx, repository.Media{
			ID: id, OwnerID: p.Subject, Title: req.Title, Description: req.Description,
			Status: repository.MediaStatusPendingUpload, CreatedAt: created,
			UploadContentType: req.ContentType, UploadSizeBytes: req.SizeBytes,
			// Expected expiry of the first URL; raised to the exact value
			// by issue() once the URL is signed.
			UploadURLExpiresAt: created.Add(s.policy.URLTTL()),
		}, s.maxPending)
		switch {
		case err == nil:
		case errors.Is(err, repository.ErrPendingUploadLimit):
			s.logger.InfoContext(ctx, "pending upload limit reached", slog.String("subject", p.Subject), slog.Int("limit", s.maxPending))
			return UploadResult{}, ErrTooManyPendingUploads
		case errors.Is(err, repository.ErrConflict) && attempt < maxIDAttempts:
			continue // generated ID already taken
		case errors.Is(err, repository.ErrInvalidMedia):
			return UploadResult{}, fmt.Errorf("%w: %w", ErrInvalidUpload, err)
		default:
			return UploadResult{}, fmt.Errorf("create media: %w", err)
		}
		break
	}

	ticket, err := s.issue(ctx, m)
	if err != nil {
		s.markPresignFailed(ctx, p, m.ID)
		return UploadResult{}, err // the presign error stays the primary error
	}
	m.UploadURLExpiresAt = repository.NormalizeTime(ticket.ExpiresAt)
	s.logger.InfoContext(ctx, "upload created",
		slog.String("subject", p.Subject), slog.String("media_id", m.ID),
		slog.String("content_type", m.UploadContentType), slog.Int64("size_bytes", m.UploadSizeBytes),
		slog.Time("url_expires_at", ticket.ExpiresAt))
	return UploadResult{Item: Item{Media: m, Access: authorization.AccessOwner}, Upload: ticket}, nil
}

// IssueUploadURL returns a fresh presigned upload for a media item that is
// still awaiting its upload, e.g. after the previous URL expired.
func (s *UploadService) IssueUploadURL(ctx context.Context, p *auth.Principal, mediaID string) (UploadTicket, error) {
	m, err := s.loadOwned(ctx, p, mediaID)
	if err != nil {
		return UploadTicket{}, err
	}
	if m.Status != repository.MediaStatusPendingUpload {
		return UploadTicket{}, ErrNotPendingUpload
	}
	return s.issue(ctx, m)
}

// issue presigns an upload for m and persists the URL's expiry before
// returning it, so stale-upload cleanup never fails a record while a URL
// issued for it is still valid. If the media stopped being pending (for
// example cleanup expired it meanwhile), no URL is returned.
func (s *UploadService) issue(ctx context.Context, m repository.Media) (UploadTicket, error) {
	ticket, err := s.presign(ctx, m)
	if err != nil {
		return UploadTicket{}, err
	}
	switch err := s.writer.RecordUploadURL(ctx, m.ID, ticket.ExpiresAt); {
	case err == nil:
		return ticket, nil
	case errors.Is(err, repository.ErrStatusConflict):
		return UploadTicket{}, ErrNotPendingUpload
	case errors.Is(err, repository.ErrNotFound):
		return UploadTicket{}, ErrNotFound
	case ctx.Err() != nil:
		return UploadTicket{}, ctx.Err()
	default:
		s.logger.ErrorContext(ctx, "could not record upload URL expiry",
			slog.String("operation", "record_url"), slog.String("media_id", m.ID), slog.String("error_category", errorCategory(err)))
		return UploadTicket{}, ErrUploadUnavailable
	}
}

// CompleteUpload verifies the uploaded source object and moves the media
// from pending_upload to uploaded, recording exactly the version, ETag,
// size and content type that one HeadObject reported.
func (s *UploadService) CompleteUpload(ctx context.Context, p *auth.Principal, mediaID string) (Item, error) {
	m, err := s.loadOwned(ctx, p, mediaID)
	if err != nil {
		return Item{}, err
	}
	if m.Status != repository.MediaStatusPendingUpload {
		return Item{}, ErrNotPendingUpload
	}
	key, err := s.policy.SourceKey(m.ID, m.UploadContentType)
	if err != nil {
		return Item{}, fmt.Errorf("derive source key: %w", err)
	}

	// Exactly one HeadObject per attempt, bounded by HeadTimeout.
	hctx, cancel := context.WithTimeout(ctx, s.headTimeout)
	info, err := s.store.Head(hctx, key)
	cancel()
	if err != nil {
		return Item{}, s.headError(ctx, p, m.ID, err)
	}

	// Verify against the declaration recorded at creation. Nothing has
	// changed yet, so failing here leaves the media pending_upload.
	switch {
	case info.Size != m.UploadSizeBytes || info.ContentType != m.UploadContentType:
		s.logger.WarnContext(ctx, "uploaded object does not match the declaration",
			slog.String("media_id", m.ID), slog.Int64("declared_size", m.UploadSizeBytes), slog.Int64("stored_size", info.Size),
			slog.Bool("content_type_matches", info.ContentType == m.UploadContentType))
		return Item{}, ErrUploadMismatch
	case info.ETag == "":
		return Item{}, fmt.Errorf("%w: object storage reported no ETag", ErrUploadMismatch)
	case info.VersionID == "" && !s.allowUnversioned:
		// The bucket is not versioned: the verified object could later be
		// replaced unnoticed. Refused outside local development.
		s.logger.ErrorContext(ctx, "uploaded object has no version ID; bucket versioning must be enabled", slog.String("media_id", m.ID))
		return Item{}, fmt.Errorf("%w: object storage reported no version ID", ErrUploadMismatch)
	}

	updated, err := s.writer.TransitionMedia(ctx, repository.MediaTransition{
		MediaID: m.ID, From: repository.MediaStatusPendingUpload, To: repository.MediaStatusUploaded,
		SourceObjectKey: key, SourceVersionID: info.VersionID, SourceETag: info.ETag,
		SourceSizeBytes: info.Size, SourceContentType: info.ContentType,
		AllowMissingVersionID: s.allowUnversioned && info.VersionID == "",
		At:                    s.now(),
	})
	switch {
	case err == nil:
	case errors.Is(err, repository.ErrStatusConflict):
		// Another request moved the media first. It is a repeat of this
		// completion only if it recorded exactly the object verified here.
		return s.completedConcurrently(ctx, m.ID, key, info)
	case errors.Is(err, repository.ErrInvalidTransition):
		return Item{}, fmt.Errorf("%w: %w", ErrUploadMismatch, err)
	default:
		return Item{}, fmt.Errorf("record verified upload: %w", err)
	}
	s.logger.InfoContext(ctx, "upload verified",
		slog.String("subject", p.Subject), slog.String("media_id", updated.ID),
		slog.Int64("size_bytes", updated.SourceSizeBytes), slog.Bool("versioned", updated.SourceVersionID != ""))
	return Item{Media: updated, Access: authorization.AccessOwner}, nil
}

func (s *UploadService) completedConcurrently(ctx context.Context, mediaID, key string, info objectstore.ObjectInfo) (Item, error) {
	cur, err := s.media.GetMedia(ctx, mediaID)
	if err != nil {
		return Item{}, fmt.Errorf("reload media: %w", err)
	}
	if cur.Status != repository.MediaStatusPendingUpload && cur.SourceObjectKey == key &&
		cur.SourceVersionID == info.VersionID && cur.SourceETag == info.ETag {
		return Item{Media: cur, Access: authorization.AccessOwner}, nil
	}
	return Item{}, ErrNotPendingUpload
}

// headError maps object-storage failures. Missing and access-denied
// objects both mean "not complete yet" to the client; access denials are
// logged separately because they can also indicate a misconfiguration.
func (s *UploadService) headError(ctx context.Context, p *auth.Principal, mediaID string, err error) error {
	switch {
	case errors.Is(err, objectstore.ErrNotFound):
		return ErrUploadIncomplete
	case errors.Is(err, objectstore.ErrAccessDenied):
		s.logger.WarnContext(ctx, "object storage denied access while verifying an upload",
			slog.String("subject", p.Subject), slog.String("media_id", mediaID))
		return ErrUploadIncomplete
	case errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil:
		s.logger.WarnContext(ctx, "object storage timed out while verifying an upload",
			slog.String("operation", "head"), slog.String("subject", p.Subject), slog.String("media_id", mediaID),
			slog.String("error_category", errorCategory(err)))
		return fmt.Errorf("%w: %w", ErrUploadUnavailable, context.DeadlineExceeded)
	case ctx.Err() != nil:
		return ctx.Err()
	default:
		// The error itself is not logged: SDK and transport errors can
		// embed the request URL (bucket host and object key).
		s.logger.ErrorContext(ctx, "object storage failed while verifying an upload",
			slog.String("operation", "head"), slog.String("subject", p.Subject), slog.String("media_id", mediaID),
			slog.String("error_category", errorCategory(err)))
		return ErrUploadUnavailable
	}
}

// compensationTimeout bounds the write that marks a just-created media item
// failed after presigning failed.
const compensationTimeout = 2 * time.Second

// markPresignFailed moves a just-created media item to failed after its
// upload URL could not be issued, so no pending upload is left that nobody
// can upload to. It runs even if the request was cancelled (that may be
// why presigning failed), bounded by compensationTimeout.
func (s *UploadService) markPresignFailed(ctx context.Context, p *auth.Principal, mediaID string) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), compensationTimeout)
	defer cancel()
	_, err := s.writer.TransitionMedia(cctx, repository.MediaTransition{
		MediaID: mediaID, From: repository.MediaStatusPendingUpload, To: repository.MediaStatusFailed,
		FailureReason: "upload URL could not be issued", At: s.now(),
	})
	if err != nil {
		s.logger.ErrorContext(ctx, "could not mark media failed after presign error",
			slog.String("operation", "compensate"), slog.String("subject", p.Subject), slog.String("media_id", mediaID),
			slog.String("error_category", errorCategory(err)))
	}
}

// errorCategory classifies an error for logs without including its text,
// which for storage and transport errors can contain request URLs, bucket
// hosts and object keys.
func errorCategory(err error) string {
	switch {
	case err == nil:
		return "none"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, objectstore.ErrNotFound):
		return "not_found"
	case errors.Is(err, objectstore.ErrAccessDenied):
		return "access_denied"
	case errors.Is(err, objectstore.ErrInvalidRequest), errors.Is(err, objectstore.ErrInvalidKey), errors.Is(err, objectstore.ErrInvalidPolicy):
		return "invalid_request"
	case errors.Is(err, repository.ErrStatusConflict):
		return "status_conflict"
	case errors.Is(err, repository.ErrInvalidTransition), errors.Is(err, repository.ErrInvalidMedia):
		return "invalid_state"
	case errors.Is(err, repository.ErrNotFound):
		return "record_not_found"
	case errors.Is(err, repository.ErrConflict):
		return "conflict"
	default:
		return "storage_error"
	}
}

// presign derives the source key from the persisted record and presigns
// its upload with the declared type and size.
func (s *UploadService) presign(ctx context.Context, m repository.Media) (UploadTicket, error) {
	key, err := s.policy.SourceKey(m.ID, m.UploadContentType)
	if err != nil {
		if errors.Is(err, objectstore.ErrInvalidRequest) {
			return UploadTicket{}, fmt.Errorf("%w: the declared content type is no longer allowed", ErrUnsupportedContentType)
		}
		return UploadTicket{}, fmt.Errorf("derive source key: %w", err)
	}
	put, err := s.store.PresignPut(ctx, objectstore.PutRequest{Key: key, ContentType: m.UploadContentType, ContentLength: m.UploadSizeBytes})
	switch {
	case err == nil:
		return newTicket(put), nil
	case errors.Is(err, objectstore.ErrInvalidRequest):
		return UploadTicket{}, fmt.Errorf("%w: the declared upload is no longer allowed by the upload policy", ErrInvalidUploadSize)
	case ctx.Err() != nil:
		return UploadTicket{}, ctx.Err()
	default:
		// Not logged verbatim: credential and SDK errors are not guaranteed
		// to be free of request details.
		s.logger.ErrorContext(ctx, "could not presign upload",
			slog.String("operation", "presign"), slog.String("media_id", m.ID), slog.String("error_category", errorCategory(err)))
		return UploadTicket{}, ErrUploadUnavailable
	}
}

// loadOwned loads mediaID and requires the caller to own it. Missing media
// and denials return the same ErrNotFound, so IDs cannot be probed.
func (s *UploadService) loadOwned(ctx context.Context, p *auth.Principal, mediaID string) (repository.Media, error) {
	if p == nil {
		return repository.Media{}, ErrUnauthenticated
	}
	if !security.ValidMediaID(mediaID) {
		return repository.Media{}, ErrInvalidMediaID
	}
	m, err := s.media.GetMedia(ctx, mediaID)
	if errors.Is(err, repository.ErrNotFound) {
		return repository.Media{}, ErrNotFound
	}
	if err != nil {
		return repository.Media{}, fmt.Errorf("get media: %w", err)
	}
	d, err := s.authz.Authorize(ctx, p.Subject, m, authorization.ActionManage)
	if err != nil {
		return repository.Media{}, err
	}
	if !d.Allowed {
		s.logger.InfoContext(ctx, "media access denied",
			slog.String("subject", p.Subject), slog.String("media_id", mediaID),
			slog.String("action", string(authorization.ActionManage)), slog.String("reason", string(d.Reason)))
		return repository.Media{}, ErrNotFound
	}
	return m, nil
}
