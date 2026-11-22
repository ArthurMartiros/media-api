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

// Store implements repository.UserRepository, MediaRepository,
// AccessRepository and Pinger.
type Store struct {
	mu     sync.RWMutex
	users  map[string]repository.User
	media  map[string]repository.Media
	grants map[grantKey]repository.Grant
	// sortedMediaIDs keeps listing deterministic.
	sortedMediaIDs []string
}

type grantKey struct{ user, media string }

var (
	_ repository.UserRepository   = (*Store)(nil)
	_ repository.MediaRepository  = (*Store)(nil)
	_ repository.AccessRepository = (*Store)(nil)
	_ repository.Pinger           = (*Store)(nil)
)

// New validates ds and builds a Store.
func New(ds Dataset) (*Store, error) {
	s := &Store{
		users:  make(map[string]repository.User, len(ds.Users)),
		media:  make(map[string]repository.Media, len(ds.Media)),
		grants: make(map[grantKey]repository.Grant, len(ds.Grants)),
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
	for _, m := range ds.Media {
		switch {
		case !security.ValidMediaID(m.ID):
			errs = append(errs, fmt.Errorf("media %q: invalid id", m.ID))
			continue
		case !security.ValidManifestPath(m.ManifestPath):
			errs = append(errs, fmt.Errorf("media %q: invalid manifestPath", m.ID))
		case m.Status != repository.MediaStatusReady && m.Status != repository.MediaStatusProcessing && m.Status != repository.MediaStatusDisabled:
			errs = append(errs, fmt.Errorf("media %q: invalid status %q", m.ID, m.Status))
		}
		if _, ok := s.users[m.OwnerID]; !ok {
			errs = append(errs, fmt.Errorf("media %q: unknown owner %q", m.ID, m.OwnerID))
		}
		if _, dup := s.media[m.ID]; dup {
			errs = append(errs, fmt.Errorf("duplicate media %q", m.ID))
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

// Validate applies the same integrity rules as New (valid IDs, manifest
// paths and statuses; known owners and grant targets; no duplicates).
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
