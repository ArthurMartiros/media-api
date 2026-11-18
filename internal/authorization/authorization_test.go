package authorization_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"media-api/internal/authorization"
	"media-api/internal/repository"
	"media-api/internal/repository/memory"
)

var now = time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)

func newService(t *testing.T) (*authorization.Service, *memory.Store) {
	t.Helper()
	s, err := memory.New(memory.SampleDataset())
	if err != nil {
		t.Fatal(err)
	}
	return authorization.NewService(s, s, func() time.Time { return now }), s
}

func get(t *testing.T, s *memory.Store, id string) repository.Media {
	t.Helper()
	m, err := s.GetMedia(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestAuthorize(t *testing.T) {
	svc, store := newService(t)
	cases := []struct {
		subject, media string
		action         authorization.Action
		allowed        bool
		access         authorization.Access
		reason         authorization.Reason
	}{
		{"user-alice", "vid-alice-001", authorization.ActionView, true, authorization.AccessOwner, authorization.ReasonAllowed},
		{"user-alice", "vid-alice-001", authorization.ActionPlay, true, authorization.AccessOwner, authorization.ReasonAllowed},
		{"user-bob", "vid-alice-002", authorization.ActionPlay, true, authorization.AccessShared, authorization.ReasonAllowed},
		{"user-bob", "vid-alice-001", authorization.ActionView, false, authorization.AccessNone, authorization.ReasonNoGrant},
		{"user-bob", "vid-alice-001", authorization.ActionPlay, false, authorization.AccessNone, authorization.ReasonNoGrant},
		{"user-alice", "vid-bob-001", authorization.ActionPlay, false, authorization.AccessNone, authorization.ReasonGrantExpired},
		{"user-carol", "vid-alice-001", authorization.ActionView, false, authorization.AccessNone, authorization.ReasonNoGrant},
		{"user-unknown", "vid-alice-001", authorization.ActionView, false, authorization.AccessNone, authorization.ReasonUnknownUser},
		{"user-dave", "vid-dave-001", authorization.ActionView, false, authorization.AccessNone, authorization.ReasonDisabledUser},
		{"user-alice", "vid-alice-003", authorization.ActionView, true, authorization.AccessOwner, authorization.ReasonAllowed},
		{"user-alice", "vid-alice-003", authorization.ActionPlay, false, authorization.AccessOwner, authorization.ReasonNotPlayable},
	}
	for _, c := range cases {
		d, err := svc.Authorize(context.Background(), c.subject, get(t, store, c.media), c.action)
		if err != nil {
			t.Fatalf("%s/%s/%s: %v", c.subject, c.media, c.action, err)
		}
		if d.Allowed != c.allowed || d.Access != c.access || d.Reason != c.reason {
			t.Errorf("%s/%s/%s = %+v, want allowed=%v access=%q reason=%q", c.subject, c.media, c.action, d, c.allowed, c.access, c.reason)
		}
	}
}

func TestDisabledMediaIsHidden(t *testing.T) {
	ds := memory.SampleDataset()
	ds.Media[0].Status = repository.MediaStatusDisabled
	store, err := memory.New(ds)
	if err != nil {
		t.Fatal(err)
	}
	svc := authorization.NewService(store, store, func() time.Time { return now })
	d, _ := svc.Authorize(context.Background(), "user-alice", get(t, store, "vid-alice-001"), authorization.ActionView)
	if d.Allowed || d.Access != authorization.AccessNone {
		t.Fatalf("disabled media visible: %+v", d)
	}
}

func TestUnknownAction(t *testing.T) {
	svc, store := newService(t)
	if _, err := svc.Authorize(context.Background(), "user-alice", get(t, store, "vid-alice-001"), "delete"); err == nil {
		t.Fatal("unknown action accepted")
	}
}

type failingUsers struct{}

func (failingUsers) GetUser(context.Context, string) (repository.User, error) {
	return repository.User{}, errors.New("db down")
}

type failingAccess struct{ repository.AccessRepository }

func (failingAccess) GetGrant(context.Context, string, string) (repository.Grant, error) {
	return repository.Grant{}, errors.New("db down")
}

func TestRepositoryErrorsFailClosed(t *testing.T) {
	_, store := newService(t)
	m := get(t, store, "vid-alice-001")

	svc := authorization.NewService(failingUsers{}, store, nil)
	if d, err := svc.Authorize(context.Background(), "user-alice", m, authorization.ActionView); err == nil || d.Allowed {
		t.Fatalf("user repo failure: %+v %v", d, err)
	}
	svc = authorization.NewService(store, failingAccess{}, nil)
	if d, err := svc.Authorize(context.Background(), "user-bob", m, authorization.ActionView); err == nil || d.Allowed {
		t.Fatalf("grant repo failure: %+v %v", d, err)
	}
}
