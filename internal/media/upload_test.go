package media_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"media-api/internal/authorization"
	"media-api/internal/config"
	"media-api/internal/media"
	"media-api/internal/objectstore"
	"media-api/internal/objectstore/objectstoretest"
	"media-api/internal/repository"
	"media-api/internal/repository/memory"
)

const maxUpload = 10 << 20

// uploadEnv is a complete configuration with S3 uploads enabled. env is
// "local" or "dev"; dev requires versioned objects.
func uploadConfig(t *testing.T, env string, over map[string]string) *config.Config {
	t.Helper()
	m := map[string]string{
		"APP_ENV": env, "JWT_ISSUER": "https://idp.example.com/", "JWT_AUDIENCE": "media-api",
		"CLOUDFRONT_DOMAIN": "media.example.com", "CLOUDFRONT_PUBLIC_KEY_ID": "K2JCJMDEHXQW5F",
		"CLOUDFRONT_PRIVATE_KEY_PATH": "/run/secrets/key.pem",
		"OBJECT_STORE_DRIVER":         "s3", "S3_BUCKET": "media-bucket", "AWS_REGION": "eu-central-1",
		"S3_UPLOAD_PREFIX": "uploads", "S3_EXPECTED_BUCKET_OWNER": "099989192901",
		"S3_UPLOAD_MAX_BYTES": fmt.Sprint(maxUpload),
	}
	if env == "local" {
		m["JWT_JWKS_FILE"], m["CLOUDFRONT_COOKIE_SECURE"] = "jwks.json", "false"
	} else {
		m["JWT_JWKS_URL"] = "https://idp.example.com/.well-known/jwks.json"
		// Uploads outside local require PostgreSQL metadata storage. The
		// configuration is only parsed here; tests inject the memory store.
		m["APP_STORAGE_DRIVER"] = "postgres"
		m["DATABASE_URL"] = "postgres://media:x@db.example.internal:5432/media?sslmode=verify-full"
	}
	for k, v := range over {
		m[k] = v
	}
	cfg, err := config.Load(func(k string) (string, bool) { v, ok := m[k]; return v, ok })
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// hookStore wraps the fake so tests can replace Head and PresignPut and
// count calls.
type hookStore struct {
	*objectstoretest.Fake
	head    func(ctx context.Context, key string) (objectstore.ObjectInfo, error)
	presign func(ctx context.Context, r objectstore.PutRequest) (objectstore.PresignedPut, error)
	heads   atomic.Int32
	keys    sync.Map // keys passed to Head
}

func (h *hookStore) Head(ctx context.Context, key string) (objectstore.ObjectInfo, error) {
	h.heads.Add(1)
	h.keys.Store(key, true)
	if h.head != nil {
		return h.head(ctx, key)
	}
	return h.Fake.Head(ctx, key)
}

func (h *hookStore) PresignPut(ctx context.Context, r objectstore.PutRequest) (objectstore.PresignedPut, error) {
	if h.presign != nil {
		return h.presign(ctx, r)
	}
	return h.Fake.PresignPut(ctx, r)
}

type uploadFixture struct {
	svc    *media.UploadService
	repo   *memory.Store
	store  *hookStore
	cfg    *config.Config
	logs   *bytes.Buffer
	ids    []string
	idNext atomic.Int32
}

type fixtureOpts struct {
	env         string
	writer      func(*memory.Store) repository.MediaWriter
	headTimeout time.Duration
	ids         []string
	// sharedPending seeds sharedPendingID: alice's pending upload, shared
	// with bob through a grant.
	sharedPending bool
	// clock replaces the fixed test time for the service and the fake.
	clock func() time.Time
	// cfg overrides configuration values.
	cfg map[string]string
}

const sharedPendingID = "vid-pend-001"

func newUploadFixture(t *testing.T, o fixtureOpts) *uploadFixture {
	t.Helper()
	if o.env == "" {
		o.env = "dev"
	}
	cfg := uploadConfig(t, o.env, o.cfg)
	clock := o.clock
	if clock == nil {
		clock = func() time.Time { return now }
	}
	ds := memory.SampleDataset()
	if o.sharedPending {
		ds.Media = append(ds.Media, repository.Media{ID: sharedPendingID, OwnerID: "user-alice", Title: "Shared pending",
			Status: repository.MediaStatusPendingUpload, CreatedAt: now, UploadContentType: "video/mp4", UploadSizeBytes: 4096,
			UploadURLExpiresAt: now.Add(15 * time.Minute)})
		ds.Grants = append(ds.Grants, repository.Grant{UserID: "user-bob", MediaID: sharedPendingID})
	}
	repo, err := memory.New(ds)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := objectstore.PolicyFromConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	f := &uploadFixture{repo: repo, cfg: cfg, logs: &bytes.Buffer{}, ids: o.ids,
		store: &hookStore{Fake: objectstoretest.New(policy, clock)}}
	if f.ids == nil {
		for i := 1; i <= 50; i++ {
			f.ids = append(f.ids, fmt.Sprintf("vid-up-%03d", i))
		}
	}
	var writer repository.MediaWriter = repo
	if o.writer != nil {
		writer = o.writer(repo)
	}
	f.svc, err = media.NewUploadService(cfg, media.UploadDeps{
		Media: repo, Writer: writer, Authz: authorization.NewService(repo, repo, func() time.Time { return now }),
		Store: f.store, Logger: slog.New(slog.NewJSONHandler(&syncWriter{w: f.logs}, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Now: clock, HeadTimeout: o.headTimeout,
		NewID: func() (string, error) {
			i := int(f.idNext.Add(1)) - 1
			if i >= len(f.ids) {
				return "", errors.New("out of test IDs")
			}
			return f.ids[i], nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.assertLogsSafe(t) })
	return f
}

type syncWriter struct {
	mu sync.Mutex
	w  *bytes.Buffer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

// assertLogsSafe fails if any log line contains a presigned URL.
func (f *uploadFixture) assertLogsSafe(t *testing.T) {
	t.Helper()
	logs := f.logs.String()
	for _, leak := range []string{objectstoretest.FakeHost, "grant=", "X-Amz-Signature", "X-Amz-Credential",
		"X-Amz-Security-Token", "amazonaws.com", "media-bucket", "uploads/"} {
		if strings.Contains(logs, leak) {
			t.Errorf("logs contain %q:\n%s", leak, logs)
		}
	}
}

func declared(ct string, size int64) media.CreateUploadRequest {
	return media.CreateUploadRequest{Title: "Holiday", Description: "d", ContentType: ct, SizeBytes: size}
}

// created makes alice's pending upload and returns it.
func (f *uploadFixture) created(t *testing.T) media.UploadResult {
	t.Helper()
	res, err := f.svc.CreateUpload(context.Background(), principal("user-alice"), declared("video/mp4", 4096))
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func (f *uploadFixture) get(t *testing.T, id string) repository.Media {
	t.Helper()
	m, err := f.repo.GetMedia(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestCreateUpload(t *testing.T) {
	f := newUploadFixture(t, fixtureOpts{})
	res := f.created(t)

	// The ID is server-generated and the key derived from it on the server.
	m := res.Item.Media
	if m.ID != "vid-up-001" || m.OwnerID != "user-alice" || m.Status != repository.MediaStatusPendingUpload ||
		m.UploadContentType != "video/mp4" || m.UploadSizeBytes != 4096 || m.SourceObjectKey != "" || res.Item.Access != authorization.AccessOwner {
		t.Fatalf("created = %+v", res.Item)
	}
	if stored := f.get(t, m.ID); !reflect.DeepEqual(stored, m) {
		t.Fatalf("stored %+v, returned %+v", stored, m)
	}

	tk := res.Upload
	u, err := url.Parse(tk.UploadURL)
	if err != nil {
		t.Fatal(err)
	}
	wantKey, _ := f.store.Policy().SourceKey("vid-up-001", "video/mp4")
	if wantKey != "uploads/vid-up-001/source.mp4" || u.Path != "/"+wantKey || tk.Method != "PUT" ||
		!reflect.DeepEqual(tk.Headers, map[string]string{"Content-Type": "video/mp4"}) || tk.ContentLength != 4096 ||
		!tk.ExpiresAt.Equal(now.Add(15*time.Minute)) || tk.ExpiresAt.Location() != time.UTC {
		t.Fatalf("ticket = %+v (%s)", tk, tk.UploadURL)
	}

	// The DTO carries exactly the five client fields.
	js, err := json.Marshal(tk)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	_ = json.Unmarshal(js, &fields)
	var keys []string
	for k := range fields {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if !slices.Equal(keys, []string{"contentLength", "expiresAt", "headers", "method", "uploadUrl"}) {
		t.Fatalf("ticket JSON fields = %v", keys)
	}
	for _, internal := range []string{"media-bucket", "eu-central-1", "099989192901", "bucket", "policy", "region", "sourceObjectKey"} {
		if strings.Contains(strings.ToLower(string(js)), strings.ToLower(internal)) {
			t.Errorf("ticket JSON exposes %q: %s", internal, js)
		}
	}
	// The ticket's headers are a copy.
	tk.Headers["Content-Type"] = "text/html"
	if again, _ := f.svc.IssueUploadURL(context.Background(), principal("user-alice"), m.ID); again.Headers["Content-Type"] != "video/mp4" {
		t.Fatal("ticket headers alias store state")
	}
}

func TestUploadTicketRedactsURL(t *testing.T) {
	f := newUploadFixture(t, fixtureOpts{})
	tk := f.created(t).Upload
	var buf bytes.Buffer
	slog.New(slog.NewTextHandler(&buf, nil)).Info("x", slog.Any("ticket", tk))
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("x", slog.Any("ticket", tk))
	for name, out := range map[string]string{
		"%v": fmt.Sprintf("%v", tk), "%+v": fmt.Sprintf("%+v", tk), "%#v": fmt.Sprintf("%#v", tk),
		"Sprint": fmt.Sprint(tk), "pointer": fmt.Sprintf("%v", &tk), "slog": buf.String(),
	} {
		if strings.Contains(out, objectstoretest.FakeHost) || !strings.Contains(out, "[REDACTED]") {
			t.Errorf("%s: %s", name, out)
		}
	}
}

func TestCreateUploadValidation(t *testing.T) {
	f := newUploadFixture(t, fixtureOpts{})
	ctx := context.Background()
	before, _ := f.repo.ListAccessibleMediaIDs(ctx, "user-alice", "", 100, now)
	cases := map[string]struct {
		p    string
		req  media.CreateUploadRequest
		want error
	}{
		"unsupported type":     {"user-alice", declared("text/html", 10), media.ErrUnsupportedContentType},
		"unconfigured type":    {"user-alice", declared("video/x-matroska", 10), media.ErrUnsupportedContentType},
		"type with parameters": {"user-alice", declared("video/mp4; codecs=avc1", 10), media.ErrUnsupportedContentType},
		"uppercase type":       {"user-alice", declared("VIDEO/MP4", 10), media.ErrUnsupportedContentType},
		"empty type":           {"user-alice", declared("", 10), media.ErrUnsupportedContentType},
		"zero size":            {"user-alice", declared("video/mp4", 0), media.ErrInvalidUploadSize},
		"negative size":        {"user-alice", declared("video/mp4", -1), media.ErrInvalidUploadSize},
		"above policy maximum": {"user-alice", declared("video/mp4", maxUpload+1), media.ErrInvalidUploadSize},
		"empty title":          {"user-alice", media.CreateUploadRequest{Title: "  ", ContentType: "video/mp4", SizeBytes: 10}, media.ErrInvalidUpload},
		"long title":           {"user-alice", media.CreateUploadRequest{Title: strings.Repeat("é", 501), ContentType: "video/mp4", SizeBytes: 10}, media.ErrInvalidUpload},
		"unknown user":         {"user-unknown", declared("video/mp4", 10), media.ErrForbidden},
		"disabled user":        {"user-dave", declared("video/mp4", 10), media.ErrForbidden},
	}
	for name, c := range cases {
		if _, err := f.svc.CreateUpload(ctx, principal(c.p), c.req); !errors.Is(err, c.want) {
			t.Errorf("%s: err = %v, want %v", name, err, c.want)
		}
	}
	if _, err := f.svc.CreateUpload(ctx, nil, declared("video/mp4", 10)); !errors.Is(err, media.ErrUnauthenticated) {
		t.Errorf("no principal: %v", err)
	}
	// Authorization runs first: unregistered or disabled callers are
	// refused even with malformed requests, and learn nothing about the
	// upload policy.
	for _, sub := range []string{"user-unknown", "user-dave"} {
		for name, req := range map[string]media.CreateUploadRequest{
			"unsupported type": declared("text/html", 10),
			"zero size":        declared("video/mp4", 0),
			"oversized":        declared("video/mp4", maxUpload+1),
			"empty title":      {ContentType: "video/mp4", SizeBytes: 10},
			"everything wrong": {},
		} {
			if _, err := f.svc.CreateUpload(ctx, principal(sub), req); !errors.Is(err, media.ErrForbidden) {
				t.Errorf("%s / %s: err = %v, want ErrForbidden", sub, name, err)
			}
		}
	}
	if _, err := f.svc.CreateUpload(ctx, principal("user-alice"), declared("video/webm", maxUpload)); err != nil {
		t.Errorf("maximum size rejected: %v", err)
	}
	after, _ := f.repo.ListAccessibleMediaIDs(ctx, "user-alice", "", 100, now)
	if len(after) != len(before)+1 {
		t.Fatalf("rejected requests created media: %v -> %v", before, after)
	}
	if p, _ := f.store.Counts(); p != 1 {
		t.Fatalf("rejected requests were presigned: %d presigns", p)
	}
}

// TestCreateUploadRequestHasNoStorageFields pins that clients cannot pass a
// key, bucket or other storage detail: the request type has no such field.
func TestCreateUploadRequestHasNoStorageFields(t *testing.T) {
	var names []string
	rt := reflect.TypeOf(media.CreateUploadRequest{})
	for i := range rt.NumField() {
		names = append(names, rt.Field(i).Name)
	}
	if !slices.Equal(names, []string{"Title", "Description", "ContentType", "SizeBytes"}) {
		t.Fatalf("CreateUploadRequest fields = %v; storage details must be derived on the server", names)
	}
	// A path-like title is just a title: it never reaches the key.
	f := newUploadFixture(t, fixtureOpts{})
	res, err := f.svc.CreateUpload(context.Background(), principal("user-alice"),
		media.CreateUploadRequest{Title: "../../media/vid-alice-001/master.m3u8", ContentType: "video/webm", SizeBytes: 5})
	if err != nil {
		t.Fatal(err)
	}
	if u, _ := url.Parse(res.Upload.UploadURL); u.Path != "/uploads/vid-up-001/source.webm" {
		t.Fatalf("key = %s", u.Path)
	}
}

func TestCreateUploadRetriesIDCollisions(t *testing.T) {
	f := newUploadFixture(t, fixtureOpts{ids: []string{"vid-alice-001", "vid-bob-001", "vid-fresh-1"}})
	res, err := f.svc.CreateUpload(context.Background(), principal("user-alice"), declared("video/mp4", 10))
	if err != nil || res.Item.Media.ID != "vid-fresh-1" {
		t.Fatalf("after collisions: %v %v", res.Item.Media.ID, err)
	}
	if m := f.get(t, "vid-alice-001"); m.Status != repository.MediaStatusReady || m.UploadContentType != "" {
		t.Fatalf("colliding ID overwrote existing media: %+v", m)
	}
	g := newUploadFixture(t, fixtureOpts{ids: []string{"vid-alice-001", "vid-alice-002", "vid-alice-003"}})
	if _, err := g.svc.CreateUpload(context.Background(), principal("user-alice"), declared("video/mp4", 10)); err == nil {
		t.Fatal("persistent collisions accepted")
	}
}

func TestCreateUploadPresignFailureMarksMediaFailed(t *testing.T) {
	f := newUploadFixture(t, fixtureOpts{})
	f.store.presign = func(context.Context, objectstore.PutRequest) (objectstore.PresignedPut, error) {
		return objectstore.PresignedPut{}, errors.New("no credentials")
	}
	if _, err := f.svc.CreateUpload(context.Background(), principal("user-alice"), declared("video/mp4", 10)); !errors.Is(err, media.ErrUploadUnavailable) {
		t.Fatalf("err = %v", err)
	}
	if m := f.get(t, "vid-up-001"); m.Status != repository.MediaStatusFailed || m.FailureReason == "" {
		t.Fatalf("media after presign failure = %+v", m)
	}
}

func TestIssueUploadURLAuthorization(t *testing.T) {
	f := newUploadFixture(t, fixtureOpts{sharedPending: true})
	ctx := context.Background()
	id := sharedPendingID
	// Bob may view the pending upload through his grant, but viewing
	// access never allows managing it.
	if d, _ := authorization.NewService(f.repo, f.repo, func() time.Time { return now }).Authorize(ctx, "user-bob", f.get(t, id), authorization.ActionView); !d.Allowed {
		t.Fatal("fixture: bob cannot view the shared pending upload")
	}
	tk, err := f.svc.IssueUploadURL(ctx, principal("user-alice"), id)
	if err != nil || tk.UploadURL == "" {
		t.Fatalf("owner: %v", err)
	}
	var msgs []string
	for name, c := range map[string]struct{ sub, id string }{
		"grantee": {"user-bob", id}, "stranger": {"user-carol", id}, "unknown user": {"user-unknown", id},
		"disabled user": {"user-dave", id}, "missing media": {"user-alice", "vid-missing"},
		"other's seeded media": {"user-bob", "vid-alice-001"},
	} {
		_, err := f.svc.IssueUploadURL(ctx, principal(c.sub), c.id)
		if !errors.Is(err, media.ErrNotFound) {
			t.Errorf("%s: err = %v, want ErrNotFound", name, err)
		}
		if err != nil {
			msgs = append(msgs, err.Error())
		}
	}
	for _, m := range msgs[1:] {
		if m != msgs[0] {
			t.Errorf("denials are distinguishable: %q vs %q", m, msgs[0])
		}
	}
	if _, err := f.svc.IssueUploadURL(ctx, principal("user-alice"), "../x"); !errors.Is(err, media.ErrInvalidMediaID) {
		t.Errorf("invalid ID: %v", err)
	}
	if _, err := f.svc.IssueUploadURL(ctx, nil, id); !errors.Is(err, media.ErrUnauthenticated) {
		t.Errorf("no principal: %v", err)
	}
	// Owner, but not awaiting an upload.
	if _, err := f.svc.IssueUploadURL(ctx, principal("user-alice"), "vid-alice-001"); !errors.Is(err, media.ErrNotPendingUpload) {
		t.Errorf("ready media: %v", err)
	}
}

// upload simulates the client sending the file through its ticket.
func upload(t *testing.T, f *uploadFixture, tk media.UploadTicket, contentType string, size int64) objectstore.ObjectInfo {
	t.Helper()
	info, err := f.store.Upload(tk.UploadURL, tk.Method, contentType, size)
	if err != nil {
		t.Fatal(err)
	}
	return info
}

func TestCompleteUpload(t *testing.T) {
	f := newUploadFixture(t, fixtureOpts{})
	res := f.created(t)
	info := upload(t, f, res.Upload, "video/mp4", 4096)

	item, err := f.svc.CompleteUpload(context.Background(), principal("user-alice"), res.Item.Media.ID)
	if err != nil {
		t.Fatal(err)
	}
	m := item.Media
	if m.Status != repository.MediaStatusUploaded || m.SourceObjectKey != "uploads/vid-up-001/source.mp4" ||
		m.SourceVersionID != info.VersionID || m.SourceVersionID != "v1" || m.SourceETag != info.ETag ||
		m.SourceSizeBytes != 4096 || m.SourceContentType != "video/mp4" ||
		m.UploadContentType != "video/mp4" || m.UploadSizeBytes != 4096 || item.Access != authorization.AccessOwner {
		t.Fatalf("completed = %+v", m)
	}
	if stored := f.get(t, m.ID); !reflect.DeepEqual(stored, m) {
		t.Fatalf("persisted %+v, returned %+v", stored, m)
	}
	if n := f.store.heads.Load(); n != 1 {
		t.Fatalf("Head called %d times, want exactly 1", n)
	}
	if _, ok := f.store.keys.Load("uploads/vid-up-001/source.mp4"); !ok {
		t.Fatal("Head did not use the server-derived key")
	}

	// A sequential repeat finds the media no longer pending; no second Head.
	if _, err := f.svc.CompleteUpload(context.Background(), principal("user-alice"), m.ID); !errors.Is(err, media.ErrNotPendingUpload) {
		t.Fatalf("repeat: %v", err)
	}
	if _, err := f.svc.IssueUploadURL(context.Background(), principal("user-alice"), m.ID); !errors.Is(err, media.ErrNotPendingUpload) {
		t.Fatalf("URL for uploaded media: %v", err)
	}
	if n := f.store.heads.Load(); n != 1 {
		t.Fatalf("repeat called Head: %d", n)
	}
}

func TestCompleteUploadAuthorization(t *testing.T) {
	f := newUploadFixture(t, fixtureOpts{sharedPending: true})
	tk, err := f.svc.IssueUploadURL(context.Background(), principal("user-alice"), sharedPendingID)
	if err != nil {
		t.Fatal(err)
	}
	upload(t, f, tk, "video/mp4", 4096)
	heads := f.store.heads.Load()
	for _, sub := range []string{"user-bob", "user-carol", "user-unknown", "user-dave"} {
		if _, err := f.svc.CompleteUpload(context.Background(), principal(sub), sharedPendingID); !errors.Is(err, media.ErrNotFound) {
			t.Errorf("%s: err = %v", sub, err)
		}
	}
	if _, err := f.svc.CompleteUpload(context.Background(), principal("user-alice"), "vid-missing"); !errors.Is(err, media.ErrNotFound) {
		t.Errorf("missing: %v", err)
	}
	if n := f.store.heads.Load(); n != heads {
		t.Fatalf("unauthorized completion reached object storage (%d Head calls)", n-heads)
	}
	if m := f.get(t, sharedPendingID); m.Status != repository.MediaStatusPendingUpload {
		t.Fatalf("state changed: %+v", m)
	}
	// The owner completes it.
	if _, err := f.svc.CompleteUpload(context.Background(), principal("user-alice"), sharedPendingID); err != nil {
		t.Fatalf("owner: %v", err)
	}
}

func TestCompleteUploadIncomplete(t *testing.T) {
	f := newUploadFixture(t, fixtureOpts{})
	ctx := context.Background()
	res := f.created(t)
	id := res.Item.Media.ID
	pending := f.get(t, id)

	if _, err := f.svc.CompleteUpload(ctx, principal("user-alice"), id); !errors.Is(err, media.ErrUploadIncomplete) {
		t.Fatalf("missing object: %v", err)
	}
	f.store.SetHeadError(objectstore.ErrAccessDenied)
	if _, err := f.svc.CompleteUpload(ctx, principal("user-alice"), id); !errors.Is(err, media.ErrUploadIncomplete) {
		t.Fatalf("access denied: %v", err)
	}
	f.store.SetHeadError(nil)
	if m := f.get(t, id); !reflect.DeepEqual(m, pending) {
		t.Fatalf("state changed: %+v", m)
	}
	logs := f.logs.String()
	if !strings.Contains(logs, `"level":"WARN","msg":"object storage denied access while verifying an upload"`) {
		t.Fatalf("access denial not logged at WARN:\n%s", logs)
	}
	// The upload can still be completed afterwards.
	upload(t, f, res.Upload, "video/mp4", 4096)
	if _, err := f.svc.CompleteUpload(ctx, principal("user-alice"), id); err != nil {
		t.Fatalf("completion after upload: %v", err)
	}
}

func TestCompleteUploadMismatch(t *testing.T) {
	f := newUploadFixture(t, fixtureOpts{})
	ctx := context.Background()
	res := f.created(t)
	id := res.Item.Media.ID
	pending := f.get(t, id)
	key := "uploads/" + id + "/source.mp4"

	for name, obj := range map[string]struct {
		ct   string
		size int64
	}{
		"size differs":         {"video/mp4", 4095},
		"content type differs": {"video/webm", 4096},
		"both differ":          {"text/html", 1},
	} {
		if _, err := f.store.PutObject(key, obj.ct, obj.size); err != nil {
			t.Fatal(err)
		}
		if _, err := f.svc.CompleteUpload(ctx, principal("user-alice"), id); !errors.Is(err, media.ErrUploadMismatch) {
			t.Errorf("%s: err = %v", name, err)
		}
		if m := f.get(t, id); !reflect.DeepEqual(m, pending) {
			t.Fatalf("%s: state changed: %+v", name, m)
		}
	}
	// A correct re-upload creates a new version, which is what gets recorded.
	info := upload(t, f, res.Upload, "video/mp4", 4096)
	item, err := f.svc.CompleteUpload(ctx, principal("user-alice"), id)
	if err != nil || item.Media.SourceVersionID != info.VersionID || info.VersionID != "v4" {
		t.Fatalf("after re-upload: %+v %v", item.Media, err)
	}
}

func TestCompleteUploadVersionRequirement(t *testing.T) {
	unversioned := func(f *uploadFixture) {
		f.store.head = func(ctx context.Context, key string) (objectstore.ObjectInfo, error) {
			info, err := f.store.Fake.Head(ctx, key)
			info.VersionID = ""
			return info, err
		}
	}
	// Outside local development an unversioned object is never accepted.
	f := newUploadFixture(t, fixtureOpts{env: "dev"})
	res := f.created(t)
	upload(t, f, res.Upload, "video/mp4", 4096)
	unversioned(f)
	if _, err := f.svc.CompleteUpload(context.Background(), principal("user-alice"), res.Item.Media.ID); !errors.Is(err, media.ErrUploadMismatch) {
		t.Fatalf("dev, unversioned: %v", err)
	}
	if m := f.get(t, res.Item.Media.ID); m.Status != repository.MediaStatusPendingUpload {
		t.Fatalf("dev, unversioned: state changed: %+v", m)
	}

	// Local development (cfg.IsLocal) accepts it and records no version.
	l := newUploadFixture(t, fixtureOpts{env: "local"})
	res = l.created(t)
	upload(t, l, res.Upload, "video/mp4", 4096)
	unversioned(l)
	item, err := l.svc.CompleteUpload(context.Background(), principal("user-alice"), res.Item.Media.ID)
	if err != nil || item.Media.SourceVersionID != "" || item.Media.SourceETag == "" || item.Media.Status != repository.MediaStatusUploaded {
		t.Fatalf("local, unversioned: %+v %v", item.Media, err)
	}

	// An object without an ETag is never accepted.
	e := newUploadFixture(t, fixtureOpts{env: "local"})
	res = e.created(t)
	upload(t, e, res.Upload, "video/mp4", 4096)
	e.store.head = func(ctx context.Context, key string) (objectstore.ObjectInfo, error) {
		info, err := e.store.Fake.Head(ctx, key)
		info.ETag = ""
		return info, err
	}
	if _, err := e.svc.CompleteUpload(context.Background(), principal("user-alice"), res.Item.Media.ID); !errors.Is(err, media.ErrUploadMismatch) {
		t.Fatalf("no ETag: %v", err)
	}
}

func TestCompleteUploadTimeout(t *testing.T) {
	// The default deadline is HeadTimeout (five seconds).
	f := newUploadFixture(t, fixtureOpts{})
	res := f.created(t)
	upload(t, f, res.Upload, "video/mp4", 4096)
	var remaining time.Duration
	f.store.head = func(ctx context.Context, key string) (objectstore.ObjectInfo, error) {
		dl, ok := ctx.Deadline()
		if !ok {
			t.Error("Head called without a deadline")
		}
		remaining = time.Until(dl)
		return f.store.Fake.Head(ctx, key)
	}
	if _, err := f.svc.CompleteUpload(context.Background(), principal("user-alice"), res.Item.Media.ID); err != nil {
		t.Fatal(err)
	}
	if remaining <= 4*time.Second || remaining > media.HeadTimeout {
		t.Fatalf("Head deadline = %v, want about %v", remaining, media.HeadTimeout)
	}

	// A Head that does not answer in time maps to unavailable, unchanged.
	g := newUploadFixture(t, fixtureOpts{headTimeout: 20 * time.Millisecond})
	res = g.created(t)
	upload(t, g, res.Upload, "video/mp4", 4096)
	g.store.head = func(ctx context.Context, _ string) (objectstore.ObjectInfo, error) {
		<-ctx.Done()
		return objectstore.ObjectInfo{}, ctx.Err()
	}
	start := time.Now()
	_, err := g.svc.CompleteUpload(context.Background(), principal("user-alice"), res.Item.Media.ID)
	if !errors.Is(err, media.ErrUploadUnavailable) || !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 2*time.Second {
		t.Fatalf("timeout: %v after %v", err, time.Since(start))
	}
	if m := g.get(t, res.Item.Media.ID); m.Status != repository.MediaStatusPendingUpload {
		t.Fatalf("timeout changed state: %+v", m)
	}
	// Override values above HeadTimeout are capped (checked via deadline).
	h := newUploadFixture(t, fixtureOpts{headTimeout: time.Hour})
	res = h.created(t)
	h.store.head = func(ctx context.Context, _ string) (objectstore.ObjectInfo, error) {
		dl, _ := ctx.Deadline()
		remaining = time.Until(dl)
		return objectstore.ObjectInfo{}, objectstore.ErrNotFound
	}
	_, _ = h.svc.CompleteUpload(context.Background(), principal("user-alice"), res.Item.Media.ID)
	if remaining > media.HeadTimeout {
		t.Fatalf("HeadTimeout override not capped: %v", remaining)
	}

	// A cancelled request is reported as cancelled, not as unavailable.
	ctx, cancel := context.WithCancel(context.Background())
	g.store.head = func(context.Context, string) (objectstore.ObjectInfo, error) {
		cancel()
		return objectstore.ObjectInfo{}, context.Canceled
	}
	if _, err := g.svc.CompleteUpload(ctx, principal("user-alice"), res.Item.Media.ID); !errors.Is(err, context.Canceled) || errors.Is(err, media.ErrUploadUnavailable) {
		t.Fatalf("cancelled: %v", err)
	}
	// Other storage failures are unavailable as well.
	g.store.head = func(context.Context, string) (objectstore.ObjectInfo, error) {
		return objectstore.ObjectInfo{}, errors.New("objectstore/s3: head object failed with HTTP status 500")
	}
	if _, err := g.svc.CompleteUpload(context.Background(), principal("user-alice"), res.Item.Media.ID); !errors.Is(err, media.ErrUploadUnavailable) {
		t.Fatalf("storage failure: %v", err)
	}
}

// racingWriter completes the same media "from another request" just before
// the service's own transition, forcing the concurrent-completion path.
type racingWriter struct {
	*memory.Store
	version string // version the competing request records
	etag    string // ETag the competing request records (empty: same as ours)
	once    sync.Once
}

func (r *racingWriter) TransitionMedia(ctx context.Context, tr repository.MediaTransition) (repository.Media, error) {
	if tr.To == repository.MediaStatusUploaded {
		r.once.Do(func() {
			competing := tr
			competing.SourceVersionID = r.version
			if r.etag != "" {
				competing.SourceETag = r.etag
			}
			if _, err := r.Store.TransitionMedia(ctx, competing); err != nil {
				panic(err)
			}
		})
	}
	return r.Store.TransitionMedia(ctx, tr)
}

func TestCompleteUploadConcurrentRepeat(t *testing.T) {
	// The competing request recorded the same object: the repeat succeeds
	// with the current state.
	same := newUploadFixture(t, fixtureOpts{writer: func(s *memory.Store) repository.MediaWriter { return &racingWriter{Store: s, version: "v1"} }})
	res := same.created(t)
	upload(t, same, res.Upload, "video/mp4", 4096)
	item, err := same.svc.CompleteUpload(context.Background(), principal("user-alice"), res.Item.Media.ID)
	if err != nil || item.Media.Status != repository.MediaStatusUploaded || item.Media.SourceVersionID != "v1" {
		t.Fatalf("matching concurrent completion: %+v %v", item.Media, err)
	}

	// The competing request recorded a different version: conflict.
	other := newUploadFixture(t, fixtureOpts{writer: func(s *memory.Store) repository.MediaWriter { return &racingWriter{Store: s, version: "v9"} }})
	res = other.created(t)
	upload(t, other, res.Upload, "video/mp4", 4096)
	if _, err := other.svc.CompleteUpload(context.Background(), principal("user-alice"), res.Item.Media.ID); !errors.Is(err, media.ErrNotPendingUpload) {
		t.Fatalf("differing concurrent completion: %v", err)
	}
	if m := other.get(t, res.Item.Media.ID); m.SourceVersionID != "v9" {
		t.Fatalf("the first recorded version was replaced: %+v", m)
	}

	// Same key and version, but a different ETag: not the object this
	// request verified, so it must not report success.
	etag := newUploadFixture(t, fixtureOpts{writer: func(s *memory.Store) repository.MediaWriter {
		return &racingWriter{Store: s, version: "v1", etag: `"competing-etag"`}
	}})
	res = etag.created(t)
	info := upload(t, etag, res.Upload, "video/mp4", 4096)
	if info.ETag == `"competing-etag"` {
		t.Fatal("fixture: ETags must differ")
	}
	if _, err := etag.svc.CompleteUpload(context.Background(), principal("user-alice"), res.Item.Media.ID); !errors.Is(err, media.ErrNotPendingUpload) {
		t.Fatalf("same version, different ETag: %v", err)
	}
	if m := etag.get(t, res.Item.Media.ID); m.SourceETag != `"competing-etag"` || m.SourceVersionID != "v1" {
		t.Fatalf("the first recorded completion was replaced: %+v", m)
	}
}

func TestCompleteUploadConcurrentRequests(t *testing.T) {
	f := newUploadFixture(t, fixtureOpts{})
	res := f.created(t)
	info := upload(t, f, res.Upload, "video/mp4", 4096)
	const n = 8
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
		got  []repository.Media
	)
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			item, err := f.svc.CompleteUpload(context.Background(), principal("user-alice"), res.Item.Media.ID)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, err)
				return
			}
			got = append(got, item.Media)
		}()
	}
	wg.Wait()
	// Each request either completed, saw the completion it raced with, or
	// found the media no longer pending; nothing else is acceptable.
	for _, err := range errs {
		if !errors.Is(err, media.ErrNotPendingUpload) {
			t.Errorf("unexpected error: %v", err)
		}
	}
	if len(got) == 0 {
		t.Fatal("no request completed the upload")
	}
	for _, m := range got {
		if m.SourceVersionID != info.VersionID || m.Status != repository.MediaStatusUploaded {
			t.Errorf("returned %+v", m)
		}
	}
	if heads := f.store.heads.Load(); int(heads) > n || int(heads) < len(got) {
		t.Fatalf("Head calls = %d for %d requests", heads, n)
	}
}

func TestNewUploadServiceRequiresValidConfig(t *testing.T) {
	cfg := uploadConfig(t, "dev", nil)
	repo, _ := memory.New(memory.SampleDataset())
	policy, _ := objectstore.PolicyFromConfig(cfg)
	authz := authorization.NewService(repo, repo, nil)
	deps := func(store objectstore.Store) media.UploadDeps {
		return media.UploadDeps{Media: repo, Writer: repo, Authz: authz, Store: store}
	}
	fake := objectstoretest.New(policy, nil)
	if _, err := media.NewUploadService(cfg, deps(fake)); err != nil {
		t.Fatalf("valid: %v", err)
	}

	disabled := uploadConfig(t, "dev", nil)
	disabled.ObjectStore = config.ObjectStoreConfig{Driver: config.ObjectStoreNone}
	tampered := uploadConfig(t, "dev", nil)
	tampered.CloudFront.MediaPathPrefix = "uploads"
	ownerless := uploadConfig(t, "dev", nil)
	ownerless.ObjectStore.S3.ExpectedBucketOwner = ""
	for name, c := range map[string]struct {
		cfg  *config.Config
		want error
	}{
		"nil config":        {nil, objectstore.ErrInvalidPolicy},
		"uploads disabled":  {disabled, objectstore.ErrUploadsDisabled},
		"prefix overlap":    {tampered, objectstore.ErrInvalidPolicy},
		"owner removed":     {ownerless, objectstore.ErrInvalidPolicy},
		"unvalidated empty": {&config.Config{}, objectstore.ErrInvalidPolicy},
	} {
		if _, err := media.NewUploadService(c.cfg, deps(fake)); !errors.Is(err, c.want) {
			t.Errorf("%s: err = %v, want %v", name, err, c.want)
		}
	}

	// The store must enforce the configured policy.
	for name, p := range map[string]func() (objectstore.Policy, error){
		"other prefix": func() (objectstore.Policy, error) {
			return objectstore.NewPolicy("other", "media", maxUpload, config.UploadContentTypes(), 15*time.Minute)
		},
		"larger maximum": func() (objectstore.Policy, error) {
			return objectstore.NewPolicy("uploads", "media", maxUpload*2, config.UploadContentTypes(), 15*time.Minute)
		},
		"other content types": func() (objectstore.Policy, error) {
			return objectstore.NewPolicy("uploads", "media", maxUpload, []string{"video/mp4"}, 15*time.Minute)
		},
		"other URL lifetime": func() (objectstore.Policy, error) {
			return objectstore.NewPolicy("uploads", "media", maxUpload, config.UploadContentTypes(), time.Hour)
		},
	} {
		pol, err := p()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := media.NewUploadService(cfg, deps(objectstoretest.New(pol, nil))); err == nil {
			t.Errorf("%s: store policy mismatch accepted", name)
		}
	}
	missing := deps(fake)
	missing.Writer = nil
	if _, err := media.NewUploadService(cfg, missing); err == nil {
		t.Error("missing writer accepted")
	}
	// UploadDeps has no way to set the unversioned waiver: it comes from
	// cfg.IsLocal() only (behaviour checked in TestCompleteUploadVersionRequirement).
	if _, ok := reflect.TypeOf(media.UploadDeps{}).FieldByName("AllowMissingVersionID"); ok {
		t.Fatal("UploadDeps exposes AllowMissingVersionID")
	}
}

func TestNewMediaID(t *testing.T) {
	seen := map[string]bool{}
	for range 100 {
		id, err := media.NewMediaID()
		if err != nil || len(id) != 36 || !strings.HasPrefix(id, "vid-") || seen[id] {
			t.Fatalf("id %q %v", id, err)
		}
		seen[id] = true
	}
}

// compensationWriter records the context the compensating transition to
// failed runs with, and can make that transition fail.
type compensationWriter struct {
	*memory.Store
	mu       sync.Mutex
	ctxErr   error
	deadline time.Duration
	called   bool
	fail     error
}

func (c *compensationWriter) TransitionMedia(ctx context.Context, tr repository.MediaTransition) (repository.Media, error) {
	if tr.To == repository.MediaStatusFailed {
		c.mu.Lock()
		c.called, c.ctxErr = true, ctx.Err()
		if dl, ok := ctx.Deadline(); ok {
			c.deadline = time.Until(dl)
		}
		fail := c.fail
		c.mu.Unlock()
		if fail != nil {
			return repository.Media{}, fail
		}
	}
	return c.Store.TransitionMedia(ctx, tr)
}

func TestCreateUploadCompensatesAfterRequestCancellation(t *testing.T) {
	var cw *compensationWriter
	f := newUploadFixture(t, fixtureOpts{writer: func(s *memory.Store) repository.MediaWriter {
		cw = &compensationWriter{Store: s}
		return cw
	}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The client goes away while the URL is being presigned.
	f.store.presign = func(pctx context.Context, _ objectstore.PutRequest) (objectstore.PresignedPut, error) {
		cancel()
		return objectstore.PresignedPut{}, pctx.Err()
	}
	_, err := f.svc.CreateUpload(ctx, principal("user-alice"), declared("video/mp4", 10))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("primary error = %v, want the presign (cancellation) error", err)
	}
	cw.mu.Lock()
	defer cw.mu.Unlock()
	if !cw.called || cw.ctxErr != nil {
		t.Fatalf("compensation called=%v with context error %v; it must not inherit the cancellation", cw.called, cw.ctxErr)
	}
	if cw.deadline <= 0 || cw.deadline > 2*time.Second {
		t.Fatalf("compensation deadline = %v, want at most 2s", cw.deadline)
	}
	if m := f.get(t, "vid-up-001"); m.Status != repository.MediaStatusFailed || m.FailureReason != "upload URL could not be issued" {
		t.Fatalf("media after cancelled presign = %+v", m)
	}
}

func TestCreateUploadCompensationFailureKeepsPresignError(t *testing.T) {
	var cw *compensationWriter
	f := newUploadFixture(t, fixtureOpts{writer: func(s *memory.Store) repository.MediaWriter {
		cw = &compensationWriter{Store: s, fail: errors.New(`postgres: transition media: write uploads/vid-up-001/source.mp4 to db.internal`)}
		return cw
	}})
	f.store.presign = func(context.Context, objectstore.PutRequest) (objectstore.PresignedPut, error) {
		return objectstore.PresignedPut{}, errors.New("failed to refresh cached credentials")
	}
	if _, err := f.svc.CreateUpload(context.Background(), principal("user-alice"), declared("video/mp4", 10)); !errors.Is(err, media.ErrUploadUnavailable) {
		t.Fatalf("primary error = %v, want ErrUploadUnavailable", err)
	}
	logs := f.logs.String()
	if !strings.Contains(logs, `"msg":"could not mark media failed after presign error"`) || !strings.Contains(logs, `"error_category":"storage_error"`) ||
		strings.Contains(logs, "db.internal") || strings.Contains(logs, "refresh cached credentials") {
		t.Fatalf("compensation failure log:\n%s", logs)
	}
}

// TestStorageErrorsDoNotLeakIntoLogs feeds realistic SDK/transport errors
// that embed the request URL, bucket host, object key and signature, and
// requires the logs to carry only a safe category.
func TestStorageErrorsDoNotLeakIntoLogs(t *testing.T) {
	const transportErr = `operation error S3: HeadObject, https response error: Head "https://media-bucket.s3.eu-central-1.amazonaws.com/uploads/vid-up-001/source.mp4?x-id=HeadObject": dial tcp: lookup media-bucket.s3.eu-central-1.amazonaws.com: no such host`
	const presignErr = `presign "https://media-bucket.s3.eu-central-1.amazonaws.com/uploads/vid-up-001/source.mp4?X-Amz-Credential=ASIAEXAMPLE&X-Amz-Security-Token=tok&X-Amz-Signature=abc": failed`

	// Head failure (assertLogsSafe runs at cleanup with the wider markers).
	f := newUploadFixture(t, fixtureOpts{})
	res := f.created(t)
	f.store.head = func(context.Context, string) (objectstore.ObjectInfo, error) {
		return objectstore.ObjectInfo{}, errors.New(transportErr)
	}
	_, err := f.svc.CompleteUpload(context.Background(), principal("user-alice"), res.Item.Media.ID)
	if !errors.Is(err, media.ErrUploadUnavailable) || strings.Contains(err.Error(), "amazonaws") {
		t.Fatalf("head failure: %v", err)
	}
	for _, want := range []string{`"operation":"head"`, `"media_id":"vid-up-001"`, `"subject":"user-alice"`, `"error_category":"storage_error"`} {
		if !strings.Contains(f.logs.String(), want) {
			t.Errorf("head failure log lacks %s:\n%s", want, f.logs.String())
		}
	}

	// Presign failure, at creation and on URL renewal.
	g := newUploadFixture(t, fixtureOpts{})
	res = g.created(t)
	g.store.presign = func(context.Context, objectstore.PutRequest) (objectstore.PresignedPut, error) {
		return objectstore.PresignedPut{}, errors.New(presignErr)
	}
	if _, err := g.svc.IssueUploadURL(context.Background(), principal("user-alice"), res.Item.Media.ID); !errors.Is(err, media.ErrUploadUnavailable) {
		t.Fatalf("renewal: %v", err)
	}
	if _, err := g.svc.CreateUpload(context.Background(), principal("user-alice"), declared("video/mp4", 10)); !errors.Is(err, media.ErrUploadUnavailable) || strings.Contains(err.Error(), "Signature") {
		t.Fatalf("creation: %v", err)
	}
	if !strings.Contains(g.logs.String(), `"operation":"presign"`) || !strings.Contains(g.logs.String(), `"error_category":"storage_error"`) {
		t.Errorf("presign failure log:\n%s", g.logs.String())
	}

	// Timeouts and access denials are categorized, never quoted.
	h := newUploadFixture(t, fixtureOpts{headTimeout: 10 * time.Millisecond})
	res = h.created(t)
	h.store.head = func(ctx context.Context, _ string) (objectstore.ObjectInfo, error) {
		<-ctx.Done()
		return objectstore.ObjectInfo{}, fmt.Errorf("%s: %w", transportErr, ctx.Err())
	}
	if _, err := h.svc.CompleteUpload(context.Background(), principal("user-alice"), res.Item.Media.ID); !errors.Is(err, media.ErrUploadUnavailable) {
		t.Fatalf("timeout: %v", err)
	}
	if !strings.Contains(h.logs.String(), `"error_category":"timeout"`) {
		t.Errorf("timeout log:\n%s", h.logs.String())
	}
}

func TestCreateUploadPendingLimit(t *testing.T) {
	f := newUploadFixture(t, fixtureOpts{})
	ctx := context.Background()
	limit := f.cfg.ObjectStore.S3.MaxPendingUploads
	var first media.UploadResult
	for i := range limit {
		res, err := f.svc.CreateUpload(ctx, principal("user-alice"), declared("video/mp4", 10))
		if err != nil {
			t.Fatalf("upload %d of %d: %v", i+1, limit, err)
		}
		if i == 0 {
			first = res
		}
	}
	presigns, _ := f.store.Counts()
	if _, err := f.svc.CreateUpload(ctx, principal("user-alice"), declared("video/mp4", 10)); !errors.Is(err, media.ErrTooManyPendingUploads) {
		t.Fatalf("over the limit: %v", err)
	}
	if p, _ := f.store.Counts(); p != presigns {
		t.Fatal("a refused creation was presigned")
	}
	// Other owners are unaffected; completing an upload frees a slot.
	if _, err := f.svc.CreateUpload(ctx, principal("user-bob"), declared("video/mp4", 10)); err != nil {
		t.Fatalf("other owner: %v", err)
	}
	upload(t, f, first.Upload, "video/mp4", 10)
	if _, err := f.svc.CompleteUpload(ctx, principal("user-alice"), first.Item.Media.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.CreateUpload(ctx, principal("user-alice"), declared("video/mp4", 10)); err != nil {
		t.Fatalf("after completing one: %v", err)
	}
}
