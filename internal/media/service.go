// Package media implements the media use cases: listing accessible media,
// reading metadata and issuing playback sessions. It is HTTP-agnostic.
package media

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"media-api/internal/auth"
	"media-api/internal/authorization"
	"media-api/internal/cloudfront"
	"media-api/internal/repository"
	"media-api/internal/security"
)

// Pagination bounds.
const (
	DefaultPageSize = 20
	MaxPageSize     = 100
)

// Errors returned by Service. Handlers map them to HTTP status codes.
var (
	// ErrNotFound covers both "does not exist" and "not authorized" so that
	// callers cannot probe for other users' media IDs.
	ErrNotFound         = errors.New("media not found")
	ErrInvalidMediaID   = errors.New("invalid media ID")
	ErrInvalidPageToken = errors.New("invalid page token")
	ErrInvalidPageSize  = errors.New("invalid page size")
	ErrNotPlayable      = errors.New("media is not ready for playback")
	ErrUnauthenticated  = errors.New("unauthenticated")
)

// SessionIssuer issues signed playback sessions.
type SessionIssuer interface {
	Issue(mediaID, manifestPath string) (cloudfront.Session, error)
}

// Item is media metadata as visible to an authorized caller.
type Item struct {
	Media  repository.Media
	Access authorization.Access
}

// Page is one page of a listing.
type Page struct {
	Items         []Item
	NextPageToken string
}

// Service implements the media use cases.
type Service struct {
	media  repository.MediaRepository
	access repository.AccessRepository
	authz  authorization.Authorizer
	issuer SessionIssuer
	logger *slog.Logger
	now    func() time.Time
}

// Deps are Service dependencies.
type Deps struct {
	Media  repository.MediaRepository
	Access repository.AccessRepository
	Authz  authorization.Authorizer
	Issuer SessionIssuer
	Logger *slog.Logger
	Now    func() time.Time
}

// NewService builds a Service.
func NewService(d Deps) *Service {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	return &Service{media: d.Media, access: d.Access, authz: d.Authz, issuer: d.Issuer, logger: d.Logger, now: d.Now}
}

// List returns media the principal may view, ordered by ID. pageToken is
// an opaque cursor from a previous response.
func (s *Service) List(ctx context.Context, p *auth.Principal, pageToken string, pageSize int) (Page, error) {
	if p == nil {
		return Page{}, ErrUnauthenticated
	}
	if pageSize == 0 {
		pageSize = DefaultPageSize
	}
	if pageSize < 1 || pageSize > MaxPageSize {
		return Page{}, ErrInvalidPageSize
	}
	after, err := decodePageToken(pageToken)
	if err != nil {
		return Page{}, err
	}

	// Fetch one extra ID to know whether another page exists.
	ids, err := s.access.ListAccessibleMediaIDs(ctx, p.Subject, after, pageSize+1, s.now())
	if err != nil {
		return Page{}, fmt.Errorf("list accessible media: %w", err)
	}
	hasMore := len(ids) > pageSize
	if hasMore {
		ids = ids[:pageSize]
	}

	items := make([]Item, 0, len(ids))
	for _, id := range ids {
		m, err := s.media.GetMedia(ctx, id)
		if errors.Is(err, repository.ErrNotFound) {
			continue
		}
		if err != nil {
			return Page{}, fmt.Errorf("get media: %w", err)
		}
		// Defense in depth: re-check every item with the authorizer rather
		// than trusting the listing query alone.
		d, err := s.authz.Authorize(ctx, p.Subject, m, authorization.ActionView)
		if err != nil {
			return Page{}, err
		}
		if d.Allowed {
			items = append(items, Item{Media: m, Access: d.Access})
		}
	}

	page := Page{Items: items}
	if hasMore && len(ids) > 0 {
		page.NextPageToken = encodePageToken(ids[len(ids)-1])
	}
	return page, nil
}

// Get returns a single media item if the principal may view it.
func (s *Service) Get(ctx context.Context, p *auth.Principal, mediaID string) (Item, error) {
	m, d, err := s.load(ctx, p, mediaID, authorization.ActionView)
	if err != nil {
		return Item{}, err
	}
	return Item{Media: m, Access: d.Access}, nil
}

// CreatePlaybackSession authorizes playback of mediaID and returns a
// CloudFront session scoped to that media item's path only.
func (s *Service) CreatePlaybackSession(ctx context.Context, p *auth.Principal, mediaID string) (cloudfront.Session, error) {
	m, _, err := s.load(ctx, p, mediaID, authorization.ActionPlay)
	if err != nil {
		return cloudfront.Session{}, err
	}
	sess, err := s.issuer.Issue(m.ID, m.ManifestPath)
	if err != nil {
		return cloudfront.Session{}, fmt.Errorf("issue playback session: %w", err)
	}
	s.logger.InfoContext(ctx, "playback session issued",
		slog.String("subject", p.Subject),
		slog.String("media_id", m.ID),
		slog.Time("expires_at", sess.ExpiresAt))
	return sess, nil
}

func (s *Service) load(ctx context.Context, p *auth.Principal, mediaID string, action authorization.Action) (repository.Media, authorization.Decision, error) {
	if p == nil {
		return repository.Media{}, authorization.Decision{}, ErrUnauthenticated
	}
	if !security.ValidMediaID(mediaID) {
		return repository.Media{}, authorization.Decision{}, ErrInvalidMediaID
	}
	m, err := s.media.GetMedia(ctx, mediaID)
	if errors.Is(err, repository.ErrNotFound) {
		return repository.Media{}, authorization.Decision{}, ErrNotFound
	}
	if err != nil {
		return repository.Media{}, authorization.Decision{}, fmt.Errorf("get media: %w", err)
	}
	d, err := s.authz.Authorize(ctx, p.Subject, m, action)
	if err != nil {
		return repository.Media{}, authorization.Decision{}, err
	}
	if !d.Allowed {
		s.logger.InfoContext(ctx, "media access denied",
			slog.String("subject", p.Subject),
			slog.String("media_id", mediaID),
			slog.String("action", string(action)),
			slog.String("reason", string(d.Reason)))
		// The caller can view the item but it cannot be played yet.
		if d.Reason == authorization.ReasonNotPlayable && d.Access != authorization.AccessNone {
			return repository.Media{}, d, ErrNotPlayable
		}
		return repository.Media{}, d, ErrNotFound
	}
	return m, d, nil
}

func encodePageToken(lastID string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(lastID))
}

func decodePageToken(tok string) (string, error) {
	if tok == "" {
		return "", nil
	}
	if len(tok) > 128 {
		return "", ErrInvalidPageToken
	}
	b, err := base64.RawURLEncoding.DecodeString(tok)
	if err != nil || !security.ValidMediaID(string(b)) {
		return "", ErrInvalidPageToken
	}
	return string(b), nil
}
