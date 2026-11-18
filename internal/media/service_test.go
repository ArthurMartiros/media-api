package media_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"media-api/internal/auth"
	"media-api/internal/authorization"
	"media-api/internal/cloudfront"
	"media-api/internal/media"
	"media-api/internal/repository"
	"media-api/internal/repository/memory"
	"media-api/internal/testutil"
)

var now = time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)

type fixture struct {
	svc   *media.Service
	store *memory.Store
}

func newFixture(t *testing.T, issuer media.SessionIssuer) fixture {
	t.Helper()
	store, err := memory.New(memory.SampleDataset())
	if err != nil {
		t.Fatal(err)
	}
	if issuer == nil {
		signer, _ := cloudfront.NewSigner(testutil.CFKeyPairID, testutil.CloudFrontKey(t), cloudfront.HashSHA256)
		issuer, _ = cloudfront.NewIssuer(signer, cloudfront.IssuerOptions{Domain: testutil.CFDomain, PathPrefix: "media", TTL: 5 * time.Minute, Now: func() time.Time { return now }})
	}
	clock := func() time.Time { return now }
	svc := media.NewService(media.Deps{
		Media: store, Access: store,
		Authz:  authorization.NewService(store, store, clock),
		Issuer: issuer,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:    clock,
	})
	return fixture{svc: svc, store: store}
}

func principal(sub string) *auth.Principal { return &auth.Principal{Subject: sub} }

func ids(items []media.Item) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, it.Media.ID)
	}
	return out
}

func TestListPaginates(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()
	var all []string
	token := ""
	for range 5 {
		page, err := f.svc.List(ctx, principal("user-alice"), token, 2)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, ids(page.Items)...)
		if page.NextPageToken == "" {
			break
		}
		token = page.NextPageToken
	}
	want := []string{"vid-alice-001", "vid-alice-002", "vid-alice-003"}
	if len(all) != len(want) {
		t.Fatalf("got %v, want %v", all, want)
	}
	for i := range want {
		if all[i] != want[i] {
			t.Fatalf("got %v, want %v", all, want)
		}
	}
}

func TestListOnlyReturnsAuthorizedMedia(t *testing.T) {
	f := newFixture(t, nil)
	page, err := f.svc.List(context.Background(), principal("user-bob"), "", 0)
	if err != nil {
		t.Fatal(err)
	}
	got := ids(page.Items)
	if len(got) != 2 || got[0] != "vid-alice-002" || got[1] != "vid-bob-001" {
		t.Fatalf("bob sees %v", got)
	}
	if page.Items[0].Access != authorization.AccessShared || page.Items[1].Access != authorization.AccessOwner {
		t.Fatal("access kinds wrong")
	}
	for _, sub := range []string{"user-carol", "user-unknown", "user-dave"} {
		p, err := f.svc.List(context.Background(), principal(sub), "", 0)
		if err != nil || len(p.Items) != 0 {
			t.Fatalf("%s sees %v (%v)", sub, ids(p.Items), err)
		}
	}
}

func TestListValidation(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()
	if _, err := f.svc.List(ctx, nil, "", 0); !errors.Is(err, media.ErrUnauthenticated) {
		t.Fatal(err)
	}
	for _, n := range []int{-1, 101} {
		if _, err := f.svc.List(ctx, principal("user-alice"), "", n); !errors.Is(err, media.ErrInvalidPageSize) {
			t.Fatalf("size %d: %v", n, err)
		}
	}
	for _, tok := range []string{"!!!", "Li4vZXRj" /* ../etc */, string(make([]byte, 200))} {
		if _, err := f.svc.List(ctx, principal("user-alice"), tok, 0); !errors.Is(err, media.ErrInvalidPageToken) {
			t.Fatalf("token %q: %v", tok, err)
		}
	}
}

func TestGetHidesUnauthorizedAsNotFound(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()
	if it, err := f.svc.Get(ctx, principal("user-alice"), "vid-alice-001"); err != nil || it.Access != authorization.AccessOwner {
		t.Fatalf("owner get: %v %v", it, err)
	}
	// Existing-but-forbidden and nonexistent must be indistinguishable.
	_, errForbidden := f.svc.Get(ctx, principal("user-bob"), "vid-alice-001")
	_, errMissing := f.svc.Get(ctx, principal("user-bob"), "vid-does-not-exist")
	if !errors.Is(errForbidden, media.ErrNotFound) || !errors.Is(errMissing, media.ErrNotFound) {
		t.Fatalf("forbidden=%v missing=%v", errForbidden, errMissing)
	}
	if errForbidden.Error() != errMissing.Error() {
		t.Fatal("forbidden and missing errors are distinguishable")
	}
	if _, err := f.svc.Get(ctx, principal("user-alice"), "../vid"); !errors.Is(err, media.ErrInvalidMediaID) {
		t.Fatal(err)
	}
	if _, err := f.svc.Get(ctx, nil, "vid-alice-001"); !errors.Is(err, media.ErrUnauthenticated) {
		t.Fatal(err)
	}
}

func TestCreatePlaybackSession(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()
	s, err := f.svc.CreatePlaybackSession(ctx, principal("user-bob"), "vid-alice-002")
	if err != nil {
		t.Fatal(err)
	}
	if s.Resource != "https://"+testutil.CFDomain+"/media/vid-alice-002/*" {
		t.Fatalf("resource = %s", s.Resource)
	}
	p, err := cloudfront.Verify(&testutil.CloudFrontKey(t).PublicKey, s.Cookies)
	if err != nil {
		t.Fatal(err)
	}
	if p.Statement[0].Resource != s.Resource || p.Statement[0].Condition.DateLessThan.EpochTime != now.Add(5*time.Minute).Unix() {
		t.Fatalf("policy = %+v", p)
	}

	// Changing the media ID to another user's media is denied.
	if _, err := f.svc.CreatePlaybackSession(ctx, principal("user-bob"), "vid-alice-001"); !errors.Is(err, media.ErrNotFound) {
		t.Fatalf("IDOR not prevented: %v", err)
	}
	// Expired grant.
	if _, err := f.svc.CreatePlaybackSession(ctx, principal("user-alice"), "vid-bob-001"); !errors.Is(err, media.ErrNotFound) {
		t.Fatalf("expired grant: %v", err)
	}
	// Processing media visible to owner but not playable.
	if _, err := f.svc.CreatePlaybackSession(ctx, principal("user-alice"), "vid-alice-003"); !errors.Is(err, media.ErrNotPlayable) {
		t.Fatalf("processing: %v", err)
	}
	// Processing media of someone else must stay hidden (404, not 409).
	if _, err := f.svc.CreatePlaybackSession(ctx, principal("user-bob"), "vid-alice-003"); !errors.Is(err, media.ErrNotFound) {
		t.Fatalf("processing foreign: %v", err)
	}
	if _, err := f.svc.CreatePlaybackSession(ctx, principal("user-alice"), "*"); !errors.Is(err, media.ErrInvalidMediaID) {
		t.Fatalf("wildcard id: %v", err)
	}
}

type failingIssuer struct{}

func (failingIssuer) Issue(string, string) (cloudfront.Session, error) {
	return cloudfront.Session{}, errors.New("signing failed")
}

func TestPlaybackIssuerFailure(t *testing.T) {
	f := newFixture(t, failingIssuer{})
	_, err := f.svc.CreatePlaybackSession(context.Background(), principal("user-alice"), "vid-alice-001")
	if err == nil || errors.Is(err, media.ErrNotFound) {
		t.Fatalf("expected internal error, got %v", err)
	}
}

type brokenRepo struct{ *memory.Store }

func (brokenRepo) GetMedia(context.Context, string) (repository.Media, error) {
	return repository.Media{}, errors.New("db down")
}

func (brokenRepo) ListAccessibleMediaIDs(context.Context, string, string, int, time.Time) ([]string, error) {
	return nil, errors.New("db down")
}

func TestRepositoryFailuresSurfaceAsErrors(t *testing.T) {
	store, _ := memory.New(memory.SampleDataset())
	br := brokenRepo{store}
	svc := media.NewService(media.Deps{Media: br, Access: br, Authz: authorization.NewService(store, store, nil)})
	ctx := context.Background()
	if _, err := svc.Get(ctx, principal("user-alice"), "vid-alice-001"); err == nil || errors.Is(err, media.ErrNotFound) {
		t.Fatalf("get: %v", err)
	}
	if _, err := svc.List(ctx, principal("user-alice"), "", 0); err == nil {
		t.Fatal("list: expected error")
	}
}
