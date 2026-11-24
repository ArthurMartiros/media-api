// Package memory provides a thread-safe, in-memory implementation of the
// repository interfaces for local development and automated tests.
package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"media-api/internal/repository"
	"media-api/internal/security"
)

// Dataset is the JSON-serializable content of a Store.
type Dataset struct {
	Users  []repository.User  `json:"users"`
	Media  []repository.Media `json:"media"`
	Grants []repository.Grant `json:"grants"`
}

// Store implements repository.Store and repository.MediaWriter. Writes are
// serialized by mu, which makes each one atomic.
type Store struct {
	mu     sync.RWMutex
	users  map[string]repository.User
	media  map[string]repository.Media
	grants map[grantKey]repository.Grant
	// sourceKeys maps each recorded source object key to its media ID; keys
	// are unique like the database's unique index.
	sourceKeys map[string]string
	// sortedMediaIDs keeps listing deterministic.
	sortedMediaIDs []string
}

type grantKey struct{ user, media string }

var (
	_ repository.UserRepository   = (*Store)(nil)
	_ repository.MediaRepository  = (*Store)(nil)
	_ repository.AccessRepository = (*Store)(nil)
	_ repository.Pinger           = (*Store)(nil)
	_ repository.Store            = (*Store)(nil)
	_ repository.MediaWriter      = (*Store)(nil)
)

// New validates ds and builds a Store.
func New(ds Dataset) (*Store, error) {
	s := &Store{
		users:      make(map[string]repository.User, len(ds.Users)),
		media:      make(map[string]repository.Media, len(ds.Media)),
		grants:     make(map[grantKey]repository.Grant, len(ds.Grants)),
		sourceKeys: make(map[string]string),
	}
	var errs []error
	for _, u := range ds.Users {
		if u.ID == "" || len(u.ID) > 255 {
			errs = append(errs, fmt.Errorf("user with empty or oversized id"))
			continue
		}
		if _, dup := s.users[u.ID]; dup {
			errs = append(errs, fmt.Errorf("duplicate user %q", u.ID))
		}
		s.users[u.ID] = u
	}
	loadedAt := time.Now()
	for _, m := range ds.Media {
		m = repository.WithLegacyDefaults(m, loadedAt)
		m.CreatedAt = repository.NormalizeTime(m.CreatedAt)
		m.PublishedAt = repository.NormalizeTime(m.PublishedAt)
		m.UploadURLExpiresAt = repository.NormalizeTime(m.UploadURLExpiresAt)
		if !security.ValidMediaID(m.ID) {
			errs = append(errs, fmt.Errorf("media %q: invalid id", m.ID))
			continue
		}
		if err := repository.ValidateMedia(m); err != nil {
			errs = append(errs, err)
		}
		if _, ok := s.users[m.OwnerID]; !ok {
			errs = append(errs, fmt.Errorf("media %q: unknown owner %q", m.ID, m.OwnerID))
		}
		if _, dup := s.media[m.ID]; dup {
			errs = append(errs, fmt.Errorf("duplicate media %q", m.ID))
		}
		if m.SourceObjectKey != "" {
			if other, dup := s.sourceKeys[m.SourceObjectKey]; dup {
				errs = append(errs, fmt.Errorf("media %q: source object key already used by %q", m.ID, other))
			}
			s.sourceKeys[m.SourceObjectKey] = m.ID
		}
		s.media[m.ID] = m
	}
	for _, g := range ds.Grants {
		if _, ok := s.users[g.UserID]; !ok {
			errs = append(errs, fmt.Errorf("grant: unknown user %q", g.UserID))
		}
		if _, ok := s.media[g.MediaID]; !ok {
			errs = append(errs, fmt.Errorf("grant: unknown media %q", g.MediaID))
		}
		s.grants[grantKey{g.UserID, g.MediaID}] = g
	}
	if err := errors.Join(errs...); err != nil {
		return nil, fmt.Errorf("invalid dataset: %w", err)
	}
	for id := range s.media {
		s.sortedMediaIDs = append(s.sortedMediaIDs, id)
	}
	sort.Strings(s.sortedMediaIDs)
	return s, nil
}

// LoadFile reads a Dataset from a JSON file and builds a Store.
func LoadFile(path string) (*Store, error) {
	ds, err := ReadDatasetFile(path)
	if err != nil {
		return nil, err
	}
	return New(ds)
}

// ReadDatasetFile decodes a Dataset from a JSON file without validating it;
// pass the result to New (or Validate) before use.
func ReadDatasetFile(path string) (Dataset, error) {
	// #nosec G304 -- operator configuration, not request input.
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return Dataset{}, fmt.Errorf("open data file: %w", err)
	}
	defer f.Close()
	dec := json.NewDecoder(io.LimitReader(f, 16<<20))
	dec.DisallowUnknownFields()
	var ds Dataset
	if err := dec.Decode(&ds); err != nil {
		return Dataset{}, fmt.Errorf("decode data file: %w", err)
	}
	return ds, nil
}

// Validate applies the same integrity rules as New (repository.ValidateMedia
// for every media record; known owners and grant targets; no duplicate IDs
// or source object keys).
func (ds Dataset) Validate() error {
	_, err := New(ds)
	return err
}

// GetUser implements repository.UserRepository.
func (s *Store) GetUser(ctx context.Context, id string) (repository.User, error) {
	if err := ctx.Err(); err != nil {
		return repository.User{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	u, ok := s.users[id]
	if !ok {
		return repository.User{}, repository.ErrNotFound
	}
	return u, nil
}

// GetMedia implements repository.MediaRepository.
func (s *Store) GetMedia(ctx context.Context, id string) (repository.Media, error) {
	if err := ctx.Err(); err != nil {
		return repository.Media{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	m, ok := s.media[id]
	if !ok {
		return repository.Media{}, repository.ErrNotFound
	}
	return m, nil
}

// GetGrant implements repository.AccessRepository.
func (s *Store) GetGrant(ctx context.Context, userID, mediaID string) (repository.Grant, error) {
	if err := ctx.Err(); err != nil {
		return repository.Grant{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	g, ok := s.grants[grantKey{userID, mediaID}]
	if !ok {
		return repository.Grant{}, repository.ErrNotFound
	}
	return g, nil
}

// ListAccessibleMediaIDs implements repository.AccessRepository.
func (s *Store) ListAccessibleMediaIDs(ctx context.Context, userID, afterID string, limit int, now time.Time) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		return nil, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	start, _ := slices.BinarySearch(s.sortedMediaIDs, afterID)
	var out []string
	for _, id := range s.sortedMediaIDs[start:] {
		if id <= afterID {
			continue
		}
		m := s.media[id]
		g, granted := s.grants[grantKey{userID, id}]
		if m.OwnerID == userID || (granted && g.Active(now)) {
			out = append(out, id)
			if len(out) == limit {
				break
			}
		}
	}
	return out, nil
}

// Ping implements repository.Pinger.
func (s *Store) Ping(ctx context.Context) error { return ctx.Err() }

// CreateMedia implements repository.MediaWriter.
func (s *Store) CreateMedia(ctx context.Context, m repository.Media) (repository.Media, error) {
	if err := ctx.Err(); err != nil {
		return repository.Media{}, err
	}
	return s.create(m, 0)
}

// CreatePendingUpload implements repository.MediaWriter. The count and the
// insert happen under the store mutex. The cap is per process: the memory
// store is not shared between replicas.
func (s *Store) CreatePendingUpload(ctx context.Context, m repository.Media, limit int) (repository.Media, error) {
	if err := ctx.Err(); err != nil {
		return repository.Media{}, err
	}
	if limit < 1 {
		return repository.Media{}, fmt.Errorf("%w: pending upload limit must be positive", repository.ErrInvalidMedia)
	}
	return s.create(m, limit)
}

// create inserts a new pending media item; limit > 0 enforces the
// per-owner pending-upload cap atomically with the insert.
func (s *Store) create(m repository.Media, limit int) (repository.Media, error) {
	m, err := repository.NewPendingMedia(m)
	if err != nil {
		return repository.Media{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit > 0 {
		pending := 0
		for _, other := range s.media {
			if other.OwnerID == m.OwnerID && other.Status == repository.MediaStatusPendingUpload {
				pending++
			}
		}
		if pending >= limit {
			return repository.Media{}, repository.ErrPendingUploadLimit
		}
	}
	if _, ok := s.users[m.OwnerID]; !ok {
		return repository.Media{}, fmt.Errorf("%w: owner does not exist", repository.ErrInvalidMedia)
	}
	if _, dup := s.media[m.ID]; dup {
		return repository.Media{}, fmt.Errorf("%w: media %q already exists", repository.ErrConflict, m.ID)
	}
	s.media[m.ID] = m
	i, _ := slices.BinarySearch(s.sortedMediaIDs, m.ID)
	s.sortedMediaIDs = slices.Insert(s.sortedMediaIDs, i, m.ID)
	return m, nil
}

// TransitionMedia implements repository.MediaWriter.
func (s *Store) TransitionMedia(ctx context.Context, t repository.MediaTransition) (repository.Media, error) {
	if err := ctx.Err(); err != nil {
		return repository.Media{}, err
	}
	if err := t.Validate(); err != nil {
		return repository.Media{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.media[t.MediaID]
	if !ok {
		return repository.Media{}, repository.ErrNotFound
	}
	next, err := repository.ApplyTransition(cur, t)
	if err != nil {
		return repository.Media{}, err
	}
	if next.SourceObjectKey != "" {
		if other, used := s.sourceKeys[next.SourceObjectKey]; used && other != next.ID {
			return repository.Media{}, fmt.Errorf("%w: source object key is already recorded for another media item", repository.ErrConflict)
		}
	}
	if cur.SourceObjectKey != "" && cur.SourceObjectKey != next.SourceObjectKey {
		delete(s.sourceKeys, cur.SourceObjectKey)
	}
	if next.SourceObjectKey != "" {
		s.sourceKeys[next.SourceObjectKey] = next.ID
	}
	s.media[next.ID] = next
	return next, nil
}

// RecordUploadURL implements repository.MediaWriter.
func (s *Store) RecordUploadURL(ctx context.Context, mediaID string, expiresAt time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if expiresAt.IsZero() {
		return fmt.Errorf("%w: upload URL expiry is required", repository.ErrInvalidMedia)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.media[mediaID]
	switch {
	case !ok:
		return repository.ErrNotFound
	case m.Status != repository.MediaStatusPendingUpload:
		return fmt.Errorf("%w: media is %s", repository.ErrStatusConflict, m.Status)
	}
	if e := repository.NormalizeTime(expiresAt); e.After(m.UploadURLExpiresAt) {
		m.UploadURLExpiresAt = e
		s.media[mediaID] = m
	}
	return nil
}

// ExpireStalePendingUploads implements repository.MediaWriter. The scan and
// the updates happen under the store mutex, so concurrent callers never
// expire the same record twice.
func (s *Store) ExpireStalePendingUploads(ctx context.Context, cutoff time.Time, limit int, at time.Time) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if limit < 1 || limit > repository.MaxExpireBatch {
		return nil, fmt.Errorf("%w: batch size must be between 1 and %d", repository.ErrInvalidMedia, repository.MaxExpireBatch)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var stale []repository.Media
	for _, m := range s.media {
		if m.Status == repository.MediaStatusPendingUpload && m.UploadURLExpiresAt.Before(cutoff) {
			stale = append(stale, m)
		}
	}
	slices.SortFunc(stale, func(a, b repository.Media) int {
		if c := a.UploadURLExpiresAt.Compare(b.UploadURLExpiresAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	if len(stale) > limit {
		stale = stale[:limit]
	}
	var ids []string
	for _, m := range stale {
		next, err := repository.ApplyTransition(m, repository.MediaTransition{
			MediaID: m.ID, From: repository.MediaStatusPendingUpload, To: repository.MediaStatusFailed,
			FailureReason: repository.FailureReasonUploadExpired, At: at,
		})
		if err != nil {
			return ids, err
		}
		s.media[m.ID] = next
		ids = append(ids, m.ID)
	}
	return ids, nil
}
