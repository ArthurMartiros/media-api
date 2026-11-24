// Package objectstoretest provides a deterministic, concurrency-safe
// in-memory objectstore.Store for unit and service tests.
//
// TEST-ONLY: it must never be used in production wiring. It stores nothing
// durably, issues URLs that cannot reach any server, enforces no bucket
// ownership and performs no authentication. Production code must build
// its store with s3.New(ctx, cfg) from validated configuration.
//
// The fake enforces the same policy checks as the real adapters and also
// simulates the client side of a presigned upload (Upload), including the
// signature binding of method, content type, content length and expiry, so
// tests can exercise rejected and tampered uploads without S3.
package objectstoretest

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"sync"
	"time"

	"media-api/internal/objectstore"
)

// Errors returned by Upload, mirroring how S3 rejects a presigned PUT.
var (
	ErrUnknownURL        = errors.New("objectstoretest: URL was not issued by this store")
	ErrExpired           = errors.New("objectstoretest: presigned URL has expired")
	ErrSignatureMismatch = errors.New("objectstoretest: request does not match the signed method, content type or length")
)

// FakeHost is the host of every URL the fake issues. The ".invalid" TLD
// guarantees the URLs can never reach a real server.
const FakeHost = "objectstore.fake.invalid"

type grant struct {
	key           string
	contentType   string
	contentLength int64
	expiresAt     time.Time
}

// Fake is an in-memory objectstore.Store. Methods are safe for concurrent
// use. Version IDs ("v1", "v2", ... per key) and ETags (a global counter)
// are deterministic.
type Fake struct {
	policy objectstore.Policy

	mu       sync.Mutex
	now      func() time.Time
	grants   map[string]grant // by URL
	objects  map[string]objectstore.ObjectInfo
	versions map[string]int
	seq      int
	headErr  error
	presigns int
	heads    int
}

var _ objectstore.Store = (*Fake)(nil)

// New returns an empty fake governed by policy. now defaults to time.Now.
func New(policy objectstore.Policy, now func() time.Time) *Fake {
	if now == nil {
		now = time.Now
	}
	return &Fake{
		policy:   policy,
		now:      now,
		grants:   map[string]grant{},
		objects:  map[string]objectstore.ObjectInfo{},
		versions: map[string]int{},
	}
}

// Policy implements objectstore.Store.
func (f *Fake) Policy() objectstore.Policy { return f.policy }

// PresignPut implements objectstore.Store.
func (f *Fake) PresignPut(ctx context.Context, req objectstore.PutRequest) (objectstore.PresignedPut, error) {
	if err := ctx.Err(); err != nil {
		return objectstore.PresignedPut{}, err
	}
	if err := f.policy.CheckPut(req); err != nil {
		return objectstore.PresignedPut{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.presigns++
	f.seq++
	u := url.URL{Scheme: "https", Host: FakeHost, Path: "/" + req.Key, RawQuery: "grant=" + strconv.Itoa(f.seq)}
	g := grant{key: req.Key, contentType: req.ContentType, contentLength: req.ContentLength,
		expiresAt: f.now().Add(f.policy.URLTTL()).UTC().Truncate(time.Second)}
	f.grants[u.String()] = g
	return objectstore.PresignedPut{
		URL:           u.String(),
		Method:        "PUT",
		Headers:       map[string]string{"Content-Type": req.ContentType},
		ContentLength: req.ContentLength,
		ExpiresAt:     g.expiresAt,
	}, nil
}

// Upload simulates a client sending the presigned request with the given
// method, Content-Type and body size. Like S3, it accepts the request only
// if it matches what was signed and the URL has not expired; every
// accepted upload creates a new object version.
func (f *Fake) Upload(rawURL, method, contentType string, size int64) (objectstore.ObjectInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	g, ok := f.grants[rawURL]
	switch {
	case !ok:
		return objectstore.ObjectInfo{}, ErrUnknownURL
	case !f.now().Before(g.expiresAt):
		return objectstore.ObjectInfo{}, ErrExpired
	case method != "PUT" || contentType != g.contentType || size != g.contentLength:
		return objectstore.ObjectInfo{}, ErrSignatureMismatch
	}
	return f.storeLocked(g.key, contentType, size), nil
}

// PutObject stores an object directly, bypassing presigning. Tests use it
// to model objects written by other means (for example with a different
// size or content type than requested). The key must still be a valid
// source key under the policy.
func (f *Fake) PutObject(key, contentType string, size int64) (objectstore.ObjectInfo, error) {
	if _, _, err := f.policy.ParseSourceKey(key); err != nil {
		return objectstore.ObjectInfo{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.storeLocked(key, contentType, size), nil
}

func (f *Fake) storeLocked(key, contentType string, size int64) objectstore.ObjectInfo {
	f.seq++
	f.versions[key]++
	info := objectstore.ObjectInfo{
		Key:          key,
		Size:         size,
		ContentType:  contentType,
		ETag:         fmt.Sprintf("%q", fmt.Sprintf("fake-etag-%d", f.seq)),
		VersionID:    "v" + strconv.Itoa(f.versions[key]),
		LastModified: f.now().UTC().Truncate(time.Second),
	}
	f.objects[key] = info
	return info
}

// Head implements objectstore.Store.
func (f *Fake) Head(ctx context.Context, key string) (objectstore.ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return objectstore.ObjectInfo{}, err
	}
	if _, _, err := f.policy.ParseSourceKey(key); err != nil {
		return objectstore.ObjectInfo{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.heads++
	if f.headErr != nil {
		return objectstore.ObjectInfo{}, f.headErr
	}
	info, ok := f.objects[key]
	if !ok {
		return objectstore.ObjectInfo{}, objectstore.ErrNotFound
	}
	return info, nil
}

// SetHeadError makes every subsequent Head return err (nil restores normal
// behaviour), e.g. objectstore.ErrAccessDenied or a transient failure.
func (f *Fake) SetHeadError(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.headErr = err
}

// SetNow replaces the clock, for expiry tests.
func (f *Fake) SetNow(now func() time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = now
}

// Counts returns how many presign and head calls passed validation.
func (f *Fake) Counts() (presigns, heads int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.presigns, f.heads
}
