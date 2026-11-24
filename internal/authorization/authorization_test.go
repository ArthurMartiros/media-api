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
	svc = authorization.NewService(failingUsers{}, store, nil)
	if d, err := svc.Authorize(context.Background(), "user-alice", m, authorization.ActionManage); err == nil || d.Allowed {
		t.Fatalf("manage with user repo failure: %+v %v", d, err)
	}
	if d, err := svc.AuthorizeCreate(context.Background(), "user-alice"); err == nil || d.Allowed {
		t.Fatalf("create with user repo failure: %+v %v", d, err)
	}
}

// TestLifecycleStatesArePlayableOnlyWhenReady pins the playback policy for
// the publishing states: owner and grantees may view an unfinished item
// (and learn it is not playable), nobody may play it, and strangers still
// get the same denial as for missing media.
func TestLifecycleStatesArePlayableOnlyWhenReady(t *testing.T) {
	states := map[repository.MediaStatus]func(*repository.Media){
		repository.MediaStatusPendingUpload: func(m *repository.Media) {
			m.ManifestPath = ""
			m.UploadContentType, m.UploadSizeBytes = "video/mp4", 10
		},
		repository.MediaStatusUploaded: func(m *repository.Media) {
			m.ManifestPath = ""
			m.SourceObjectKey = "uploads/vid-alice-002/source.mp4"
			m.UploadContentType, m.UploadSizeBytes = "video/mp4", 10
			m.SourceVersionID, m.SourceETag, m.SourceSizeBytes, m.SourceContentType = "v1", `"e"`, 10, "video/mp4"
		},
		repository.MediaStatusProcessing: func(m *repository.Media) {},
		repository.MediaStatusFailed:     func(m *repository.Media) { m.FailureReason = "transcode error" },
	}
	for status, mutate := range states {
		ds := memory.SampleDataset()
		m := &ds.Media[1] // vid-alice-002, shared with bob
		m.Status = status
		mutate(m)
		store, err := memory.New(ds)
		if err != nil {
			t.Fatalf("%s: %v", status, err)
		}
		svc := authorization.NewService(store, store, func() time.Time { return now })
		media := get(t, store, "vid-alice-002")
		for _, c := range []struct {
			subject string
			access  authorization.Access
		}{{"user-alice", authorization.AccessOwner}, {"user-bob", authorization.AccessShared}} {
			view, _ := svc.Authorize(context.Background(), c.subject, media, authorization.ActionView)
			play, _ := svc.Authorize(context.Background(), c.subject, media, authorization.ActionPlay)
			if !view.Allowed || view.Access != c.access {
				t.Errorf("%s/%s view = %+v", status, c.subject, view)
			}
			if play.Allowed || play.Reason != authorization.ReasonNotPlayable || play.Access != c.access {
				t.Errorf("%s/%s play = %+v", status, c.subject, play)
			}
		}
		stranger, _ := svc.Authorize(context.Background(), "user-carol", media, authorization.ActionPlay)
		if stranger.Allowed || stranger.Reason != authorization.ReasonNoGrant {
			t.Errorf("%s/stranger = %+v", status, stranger)
		}
	}
}

// TestManageIsOwnerOnly pins that managing media (uploading its source) is
// reserved for an active owner: grants, even active ones, never confer it,
// and disabled media cannot be managed.
func TestManageIsOwnerOnly(t *testing.T) {
	svc, store := newService(t)
	ctx := context.Background()
	cases := []struct {
		subject, media string
		allowed        bool
		reason         authorization.Reason
	}{
		{"user-alice", "vid-alice-001", true, authorization.ReasonAllowed},
		{"user-alice", "vid-alice-003", true, authorization.ReasonAllowed}, // any status but disabled
		{"user-bob", "vid-alice-002", false, authorization.ReasonNotOwner}, // active grant
		{"user-alice", "vid-bob-001", false, authorization.ReasonNotOwner}, // expired grant
		{"user-carol", "vid-alice-001", false, authorization.ReasonNotOwner},
		{"user-unknown", "vid-alice-001", false, authorization.ReasonUnknownUser},
		{"user-dave", "vid-dave-001", false, authorization.ReasonDisabledUser}, // disabled owner
	}
	for _, c := range cases {
		d, err := svc.Authorize(ctx, c.subject, get(t, store, c.media), authorization.ActionManage)
		if err != nil {
			t.Fatal(err)
		}
		if d.Allowed != c.allowed || d.Reason != c.reason || (d.Allowed && d.Access != authorization.AccessOwner) {
			t.Errorf("%s/%s manage = %+v, want allowed=%v reason=%s", c.subject, c.media, d, c.allowed, c.reason)
		}
	}
	ds := memory.SampleDataset()
	ds.Media[0].Status = repository.MediaStatusDisabled
	disabled, _ := memory.New(ds)
	dsvc := authorization.NewService(disabled, disabled, func() time.Time { return now })
	if d, _ := dsvc.Authorize(ctx, "user-alice", get(t, disabled, "vid-alice-001"), authorization.ActionManage); d.Allowed {
		t.Errorf("disabled media manageable: %+v", d)
	}
}

func TestAuthorizeCreate(t *testing.T) {
	svc, _ := newService(t)
	for subject, want := range map[string]authorization.Decision{
		"user-alice":   {Allowed: true, Reason: authorization.ReasonAllowed},
		"user-carol":   {Allowed: true, Reason: authorization.ReasonAllowed},
		"user-dave":    {Reason: authorization.ReasonDisabledUser},
		"user-unknown": {Reason: authorization.ReasonUnknownUser},
		"":             {Reason: authorization.ReasonUnknownUser},
	} {
		d, err := svc.AuthorizeCreate(context.Background(), subject)
		if err != nil || d != want {
			t.Errorf("%q: %+v %v, want %+v", subject, d, err, want)
		}
	}
}
