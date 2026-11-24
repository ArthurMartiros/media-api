package media_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"media-api/internal/config"
	"media-api/internal/media"
	"media-api/internal/repository"
	"media-api/internal/repository/memory"
)

// movableClock is a test clock shared by the service, the fake store and
// the cleaner.
type movableClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *movableClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *movableClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t
}

func newCleaner(t *testing.T, f *uploadFixture, w repository.MediaWriter, clock func() time.Time, logs *bytes.Buffer, d media.CleanerDeps) *media.PendingUploadCleaner {
	t.Helper()
	d.Writer, d.Now = w, clock
	if logs == nil {
		logs = &bytes.Buffer{}
	}
	d.Logger = slog.New(slog.NewJSONHandler(&syncWriter{w: logs}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	c, err := media.NewPendingUploadCleaner(f.cfg, d)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

const (
	ttl   = 15 * time.Minute // S3_UPLOAD_URL_TTL_SECONDS default
	grace = 12 * time.Hour   // S3_PENDING_UPLOAD_GRACE_SECONDS default
)

func TestCleanerExpiresAbandonedUploads(t *testing.T) {
	clock := &movableClock{t: now}
	f := newUploadFixture(t, fixtureOpts{clock: clock.Now})
	ctx := context.Background()
	if f.cfg.ObjectStore.S3.PendingUploadGrace != grace {
		t.Fatalf("default grace = %v", f.cfg.ObjectStore.S3.PendingUploadGrace)
	}
	abandoned := f.created(t)
	clock.Set(now.Add(6 * time.Hour))
	recent := f.created(t)
	c := newCleaner(t, f, f.repo, clock.Now, nil, media.CleanerDeps{})

	// Not yet: the first URL expired, but the grace period has not passed.
	clock.Set(now.Add(ttl + grace - time.Second))
	if n, err := c.RunOnce(ctx); err != nil || n != 0 {
		t.Fatalf("before grace: %d %v", n, err)
	}
	clock.Set(now.Add(ttl + grace + time.Second))
	if n, err := c.RunOnce(ctx); err != nil || n != 1 {
		t.Fatalf("after grace: %d %v", n, err)
	}
	m := f.get(t, abandoned.Item.Media.ID)
	if m.Status != repository.MediaStatusFailed || m.FailureReason != repository.FailureReasonUploadExpired ||
		m.UploadContentType != "video/mp4" || m.UploadSizeBytes != 4096 || m.SourceObjectKey != "" || m.SourceETag != "" {
		t.Fatalf("expired record = %+v", m)
	}
	if r := f.get(t, recent.Item.Media.ID); r.Status != repository.MediaStatusPendingUpload {
		t.Fatalf("recent upload expired: %+v", r)
	}
	// The expired upload can no longer be renewed or completed.
	if tk, err := f.svc.IssueUploadURL(ctx, principal("user-alice"), abandoned.Item.Media.ID); !errors.Is(err, media.ErrNotPendingUpload) || tk.UploadURL != "" {
		t.Fatalf("renew expired: %v %q", err, tk.UploadURL)
	}
	if _, err := f.svc.CompleteUpload(ctx, principal("user-alice"), abandoned.Item.Media.ID); !errors.Is(err, media.ErrNotPendingUpload) {
		t.Fatalf("complete expired: %v", err)
	}
}

func TestCleanerHonoursRenewedURLs(t *testing.T) {
	clock := &movableClock{t: now}
	f := newUploadFixture(t, fixtureOpts{clock: clock.Now})
	ctx := context.Background()
	res := f.created(t)
	id := res.Item.Media.ID
	if m := f.get(t, id); !m.UploadURLExpiresAt.Equal(now.Add(ttl)) {
		t.Fatalf("expiry at creation = %v", m.UploadURLExpiresAt)
	}
	c := newCleaner(t, f, f.repo, clock.Now, nil, media.CleanerDeps{})

	// Renewed ten hours later: its new URL is valid for another 15 minutes.
	clock.Set(now.Add(10 * time.Hour))
	tk, err := f.svc.IssueUploadURL(ctx, principal("user-alice"), id)
	if err != nil {
		t.Fatal(err)
	}
	if m := f.get(t, id); !m.UploadURLExpiresAt.Equal(tk.ExpiresAt) || !tk.ExpiresAt.Equal(now.Add(10*time.Hour+ttl)) {
		t.Fatalf("renewal recorded %v, ticket %v", m.UploadURLExpiresAt, tk.ExpiresAt)
	}
	// The client uploads with the renewed URL while it is valid.
	upload(t, f, tk, "video/mp4", 4096)
	// Past creation + TTL + grace, but not past the renewal's expiry + grace.
	clock.Set(now.Add(ttl + grace + time.Hour))
	if n, _ := c.RunOnce(ctx); n != 0 {
		t.Fatal("renewed upload expired based on its first URL")
	}
	// So the upload can still be completed.
	if _, err := f.svc.CompleteUpload(ctx, principal("user-alice"), id); err != nil {
		t.Fatalf("complete after renewal: %v", err)
	}
	clock.Set(now.Add(10*time.Hour + ttl + grace + time.Hour))
	if n, _ := c.RunOnce(ctx); n != 0 {
		t.Fatal("uploaded media expired")
	}
}

// recordRacingWriter expires the media just before its URL is recorded,
// as a cleaner on another replica would.
type recordRacingWriter struct {
	*memory.Store
	at time.Time
}

func (r *recordRacingWriter) RecordUploadURL(ctx context.Context, id string, exp time.Time) error {
	if _, err := r.Store.ExpireStalePendingUploads(ctx, r.at, repository.MaxExpireBatch, r.at); err != nil {
		return err
	}
	return r.Store.RecordUploadURL(ctx, id, exp)
}

func TestRenewalRacingCleanupReturnsNoURL(t *testing.T) {
	f := newUploadFixture(t, fixtureOpts{sharedPending: true,
		writer: func(s *memory.Store) repository.MediaWriter {
			return &recordRacingWriter{Store: s, at: now.Add(48 * time.Hour)}
		}})
	tk, err := f.svc.IssueUploadURL(context.Background(), principal("user-alice"), sharedPendingID)
	if !errors.Is(err, media.ErrNotPendingUpload) || tk.UploadURL != "" {
		t.Fatalf("renewal lost to cleanup: %v, ticket %q", err, tk.UploadURL)
	}
	if m := f.get(t, sharedPendingID); m.Status != repository.MediaStatusFailed || m.FailureReason != repository.FailureReasonUploadExpired {
		t.Fatalf("media = %+v", m)
	}
}

func TestCleanerFreesPendingSlots(t *testing.T) {
	clock := &movableClock{t: now}
	f := newUploadFixture(t, fixtureOpts{clock: clock.Now, cfg: map[string]string{"S3_MAX_PENDING_UPLOADS": "2"}})
	ctx := context.Background()
	f.created(t)
	f.created(t)
	if _, err := f.svc.CreateUpload(ctx, principal("user-alice"), declared("video/mp4", 10)); !errors.Is(err, media.ErrTooManyPendingUploads) {
		t.Fatalf("at the cap: %v", err)
	}
	clock.Set(now.Add(ttl + grace + time.Minute))
	c := newCleaner(t, f, f.repo, clock.Now, nil, media.CleanerDeps{})
	if n, err := c.RunOnce(ctx); err != nil || n != 2 {
		t.Fatalf("cleanup: %d %v", n, err)
	}
	if _, err := f.svc.CreateUpload(ctx, principal("user-alice"), declared("video/mp4", 10)); err != nil {
		t.Fatalf("after cleanup: %v", err)
	}
}

// countingWriter records cleanup calls and can fail, block or report full
// batches forever.
type countingWriter struct {
	*memory.Store
	calls  atomic.Int32
	limits []int
	mu     sync.Mutex
	fail   error
	block  bool
	full   bool
}

func (c *countingWriter) ExpireStalePendingUploads(ctx context.Context, cutoff time.Time, limit int, at time.Time) ([]string, error) {
	c.calls.Add(1)
	c.mu.Lock()
	c.limits = append(c.limits, limit)
	fail, block, full := c.fail, c.block, c.full
	c.mu.Unlock()
	switch {
	case block:
		<-ctx.Done()
		return nil, ctx.Err()
	case fail != nil:
		return nil, fail
	case full:
		ids := make([]string, limit)
		for i := range ids {
			ids[i] = "vid-x"
		}
		return ids, nil
	}
	return c.Store.ExpireStalePendingUploads(ctx, cutoff, limit, at)
}

func TestCleanerBatches(t *testing.T) {
	clock := &movableClock{t: now}
	f := newUploadFixture(t, fixtureOpts{clock: clock.Now, cfg: map[string]string{"S3_PENDING_CLEANUP_BATCH_SIZE": "2", "S3_MAX_PENDING_UPLOADS": "10"}})
	for range 5 {
		f.created(t)
	}
	clock.Set(now.Add(ttl + grace + time.Minute))
	w := &countingWriter{Store: f.repo}
	c := newCleaner(t, f, w, clock.Now, nil, media.CleanerDeps{})
	if n, err := c.RunOnce(context.Background()); err != nil || n != 5 {
		t.Fatalf("expired %d, %v", n, err)
	}
	// Batches of 2, 2, 1: the short batch ends the run.
	if got := w.calls.Load(); got != 3 {
		t.Fatalf("batches = %d, want 3", got)
	}
	for _, l := range w.limits {
		if l != 2 {
			t.Fatalf("batch limits = %v", w.limits)
		}
	}
	// A run never exceeds CleanupMaxBatches, even if batches stay full.
	full := &countingWriter{Store: f.repo, full: true}
	n, err := newCleaner(t, f, full, clock.Now, nil, media.CleanerDeps{}).RunOnce(context.Background())
	if err != nil || int(full.calls.Load()) != media.CleanupMaxBatches || n != 2*media.CleanupMaxBatches {
		t.Fatalf("unbounded run: %d batches, %d expired, %v", full.calls.Load(), n, err)
	}
}

func TestCleanerRunTimeoutAndErrors(t *testing.T) {
	f := newUploadFixture(t, fixtureOpts{})
	var logs bytes.Buffer

	// A run is bounded by its timeout.
	blocked := &countingWriter{Store: f.repo, block: true}
	start := time.Now()
	_, err := newCleaner(t, f, blocked, nil, &logs, media.CleanerDeps{RunTimeout: 50 * time.Millisecond}).RunOnce(context.Background())
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 2*time.Second {
		t.Fatalf("blocked run: %v after %v", err, time.Since(start))
	}

	// Database errors are returned and logged by category only.
	dbErr := errors.New(`postgres: expire stale pending uploads: dial tcp db.internal.example:5432: connection refused`)
	failing := &countingWriter{Store: f.repo, fail: dbErr}
	if _, err := newCleaner(t, f, failing, nil, &logs, media.CleanerDeps{}).RunOnce(context.Background()); !errors.Is(err, dbErr) {
		t.Fatalf("database error: %v", err)
	}
	out := logs.String()
	if !strings.Contains(out, `"msg":"stale pending-upload cleanup failed"`) || !strings.Contains(out, `"error_category":"storage_error"`) ||
		strings.Contains(out, "db.internal.example") {
		t.Fatalf("cleanup error log:\n%s", out)
	}
}

func TestCleanerRunLoopAndShutdown(t *testing.T) {
	f := newUploadFixture(t, fixtureOpts{})
	w := &countingWriter{Store: f.repo, fail: errors.New("transient")}
	c := newCleaner(t, f, w, nil, nil, media.CleanerDeps{Interval: 5 * time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); c.Run(ctx) }()
	// Errors do not stop the loop: it keeps running on later ticks.
	deadline := time.After(5 * time.Second)
	for w.calls.Load() < 3 {
		select {
		case <-deadline:
			t.Fatalf("loop ran %d times", w.calls.Load())
		case <-time.After(time.Millisecond):
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not stop after cancellation")
	}
	// An in-flight run is cancelled with the context.
	blocked := &countingWriter{Store: f.repo, block: true}
	bc := newCleaner(t, f, blocked, nil, nil, media.CleanerDeps{Interval: time.Millisecond})
	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := make(chan struct{})
	go func() { defer close(done2); bc.Run(ctx2) }()
	for blocked.calls.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	cancel2()
	select {
	case <-done2:
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight run not cancelled")
	}
}

func TestNewPendingUploadCleanerRequiresConfig(t *testing.T) {
	f := newUploadFixture(t, fixtureOpts{})
	disabled := uploadConfig(t, "dev", nil)
	disabled.ObjectStore = config.ObjectStoreConfig{Driver: config.ObjectStoreNone}
	if _, err := media.NewPendingUploadCleaner(disabled, media.CleanerDeps{Writer: f.repo}); err == nil {
		t.Error("cleaner built with uploads disabled")
	}
	if _, err := media.NewPendingUploadCleaner(nil, media.CleanerDeps{Writer: f.repo}); err == nil {
		t.Error("cleaner built without configuration")
	}
	if _, err := media.NewPendingUploadCleaner(f.cfg, media.CleanerDeps{}); err == nil {
		t.Error("cleaner built without a writer")
	}
}
