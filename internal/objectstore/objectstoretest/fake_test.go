package objectstoretest_test

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sync"
	"testing"
	"time"

	"media-api/internal/config"
	"media-api/internal/objectstore"
	"media-api/internal/objectstore/objectstoretest"
)

var t0 = time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)

func newFake(t *testing.T) (*objectstoretest.Fake, *time.Time) {
	t.Helper()
	p, err := objectstore.NewPolicy("uploads", "media", 10<<20, config.UploadContentTypes(), 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	now := t0
	f := objectstoretest.New(p, func() time.Time { return now })
	return f, &now
}

func TestFakePresignAndUpload(t *testing.T) {
	f, now := newFake(t)
	ctx := context.Background()
	key, _ := f.Policy().SourceKey("vid-1", "video/mp4")

	put, err := f.PresignPut(ctx, objectstore.PutRequest{Key: key, ContentType: "video/mp4", ContentLength: 1234})
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(put.URL)
	if put.Method != "PUT" || u.Host != objectstoretest.FakeHost || u.Path != "/"+key || put.ContentLength != 1234 ||
		put.Headers["Content-Type"] != "video/mp4" || len(put.Headers) != 1 || !put.ExpiresAt.Equal(t0.Add(15*time.Minute)) {
		t.Fatalf("presigned = %+v (%s)", put, put.URL)
	}
	if _, err := f.Head(ctx, key); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("head before upload: %v", err)
	}

	// The upload must match the signature.
	for name, c := range map[string]struct {
		method, ct string
		size       int64
	}{
		"wrong method": {"POST", "video/mp4", 1234},
		"wrong type":   {"PUT", "video/webm", 1234},
		"wrong size":   {"PUT", "video/mp4", 1235},
		"empty body":   {"PUT", "video/mp4", 0},
	} {
		if _, err := f.Upload(put.URL, c.method, c.ct, c.size); !errors.Is(err, objectstoretest.ErrSignatureMismatch) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := f.Upload(put.URL+"&x=1", "PUT", "video/mp4", 1234); !errors.Is(err, objectstoretest.ErrUnknownURL) {
		t.Errorf("tampered URL: %v", err)
	}

	info, err := f.Upload(put.URL, "PUT", "video/mp4", 1234)
	if err != nil {
		t.Fatal(err)
	}
	got, err := f.Head(ctx, key)
	if err != nil || got != info || got.Size != 1234 || got.ContentType != "video/mp4" || got.VersionID != "v1" ||
		got.ETag != `"fake-etag-2"` || got.Key != key || !got.LastModified.Equal(t0) {
		t.Fatalf("head = %+v %v", got, err)
	}

	// A second upload through the same URL creates a new version.
	*now = t0.Add(time.Minute)
	again, _ := f.Upload(put.URL, "PUT", "video/mp4", 1234)
	if again.VersionID != "v2" || again.ETag == info.ETag {
		t.Fatalf("second version = %+v", again)
	}

	// Expiry is exclusive, like a signature that is valid "until" ExpiresAt.
	*now = put.ExpiresAt
	if _, err := f.Upload(put.URL, "PUT", "video/mp4", 1234); !errors.Is(err, objectstoretest.ErrExpired) {
		t.Fatalf("expired URL accepted: %v", err)
	}
	if p, h := f.Counts(); p != 1 || h != 2 {
		t.Fatalf("counts = %d presigns, %d heads", p, h)
	}
}

func TestFakeEnforcesPolicy(t *testing.T) {
	f, _ := newFake(t)
	ctx := context.Background()
	key, _ := f.Policy().SourceKey("vid-1", "video/mp4")
	for name, c := range map[string]struct {
		req  objectstore.PutRequest
		want error
	}{
		"arbitrary key": {objectstore.PutRequest{Key: "uploads/x.mp4", ContentType: "video/mp4", ContentLength: 1}, objectstore.ErrInvalidKey},
		"too large":     {objectstore.PutRequest{Key: key, ContentType: "video/mp4", ContentLength: 10<<20 + 1}, objectstore.ErrInvalidRequest},
		"type mismatch": {objectstore.PutRequest{Key: key, ContentType: "video/webm", ContentLength: 1}, objectstore.ErrInvalidRequest},
		"empty":         {objectstore.PutRequest{Key: key, ContentType: "video/mp4", ContentLength: 0}, objectstore.ErrInvalidRequest},
	} {
		if _, err := f.PresignPut(ctx, c.req); !errors.Is(err, c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, k := range []string{"", "media/vid-1/master.m3u8", "uploads/../x/source.mp4", "uploads/vid-1/other.mp4"} {
		if _, err := f.Head(ctx, k); !errors.Is(err, objectstore.ErrInvalidKey) {
			t.Errorf("Head(%q): %v", k, err)
		}
		if _, err := f.PutObject(k, "video/mp4", 1); !errors.Is(err, objectstore.ErrInvalidKey) {
			t.Errorf("PutObject(%q): %v", k, err)
		}
	}
	if p, h := f.Counts(); p != 0 || h != 0 {
		t.Fatalf("rejected calls were counted: %d %d", p, h)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := f.PresignPut(cancelled, objectstore.PutRequest{Key: key, ContentType: "video/mp4", ContentLength: 1}); !errors.Is(err, context.Canceled) {
		t.Errorf("presign ignored cancellation: %v", err)
	}
	if _, err := f.Head(cancelled, key); !errors.Is(err, context.Canceled) {
		t.Errorf("head ignored cancellation: %v", err)
	}
}

func TestFakeSeedingAndInjectedErrors(t *testing.T) {
	f, _ := newFake(t)
	ctx := context.Background()
	key, _ := f.Policy().SourceKey("vid-2", "video/webm")
	// Objects written outside a presigned upload may differ from what the
	// key implies; Head reports what is stored.
	if _, err := f.PutObject(key, "text/html", 99); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.Head(ctx, key); got.ContentType != "text/html" || got.Size != 99 || got.VersionID != "v1" {
		t.Fatalf("seeded = %+v", got)
	}
	f.SetHeadError(objectstore.ErrAccessDenied)
	if _, err := f.Head(ctx, key); !errors.Is(err, objectstore.ErrAccessDenied) {
		t.Fatalf("injected error: %v", err)
	}
	f.SetHeadError(nil)
	if _, err := f.Head(ctx, key); err != nil {
		t.Fatalf("after clearing error: %v", err)
	}
}

func TestFakeIsDeterministic(t *testing.T) {
	run := func() []string {
		f, _ := newFake(t)
		var out []string
		for i := range 3 {
			key, _ := f.Policy().SourceKey(fmt.Sprintf("vid-%d", i), "video/mp4")
			put, _ := f.PresignPut(context.Background(), objectstore.PutRequest{Key: key, ContentType: "video/mp4", ContentLength: 5})
			info, _ := f.Upload(put.URL, "PUT", "video/mp4", 5)
			out = append(out, put.URL, info.ETag, info.VersionID)
		}
		return out
	}
	a, b := run(), run()
	if fmt.Sprint(a) != fmt.Sprint(b) {
		t.Fatalf("runs differ:\n%v\n%v", a, b)
	}
}

func TestFakeConcurrentUse(t *testing.T) {
	f, _ := newFake(t)
	ctx := context.Background()
	const workers, perWorker = 16, 25
	var wg sync.WaitGroup
	errs := make(chan error, workers*perWorker)
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range perWorker {
				// Half the workers share keys to contend on versions.
				key, _ := f.Policy().SourceKey(fmt.Sprintf("vid-%d", (w%8)*perWorker+i), "video/mp4")
				put, err := f.PresignPut(ctx, objectstore.PutRequest{Key: key, ContentType: "video/mp4", ContentLength: 7})
				if err == nil {
					_, err = f.Upload(put.URL, "PUT", "video/mp4", 7)
				}
				if err == nil {
					_, err = f.Head(ctx, key)
				}
				if err != nil {
					errs <- err
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if p, h := f.Counts(); p != workers*perWorker || h != workers*perWorker {
		t.Fatalf("counts = %d, %d", p, h)
	}
	// Every shared key was written twice, so it has exactly two versions.
	key, _ := f.Policy().SourceKey("vid-0", "video/mp4")
	if got, _ := f.Head(ctx, key); got.VersionID != "v2" {
		t.Fatalf("shared key version = %q", got.VersionID)
	}
}
