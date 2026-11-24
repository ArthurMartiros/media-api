// Package objectstore defines the object-storage contract used for media
// uploads: presigning a single upload and inspecting the stored object.
//
// It is independent of any storage SDK. Object keys are never chosen by
// clients: they are built by Policy.SourceKey from the configured upload
// prefix and a validated media ID, and every Store refuses keys that do not
// have exactly that shape.
//
// Implementations: objectstore/s3 (AWS SDK for Go v2) and
// objectstore/objectstoretest (in-memory fake for tests).
package objectstore

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"
)

// Errors returned by stores. Match them with errors.Is.
var (
	// ErrInvalidPolicy is returned for an upload policy that fails validation.
	ErrInvalidPolicy = errors.New("objectstore: invalid upload policy")
	// ErrInvalidKey is returned for an object key that is not a source key
	// produced by Policy.SourceKey.
	ErrInvalidKey = errors.New("objectstore: invalid object key")
	// ErrInvalidRequest is returned for an upload request that violates the
	// policy (content type, size) before any storage request is made.
	ErrInvalidRequest = errors.New("objectstore: invalid upload request")
	// ErrNotFound is returned by Head when no object exists at the key.
	ErrNotFound = errors.New("objectstore: object not found")
	// ErrAccessDenied is returned when the storage service refuses access.
	// For S3 without s3:ListBucket, a missing object also returns 403, so
	// this can mean "not uploaded yet" as well as a permission problem.
	ErrAccessDenied = errors.New("objectstore: access denied")
)

// Store presigns uploads and inspects uploaded objects. Implementations
// must be safe for concurrent use and must validate every key and request
// against their Policy before contacting the storage service.
type Store interface {
	// Policy returns the upload policy that governs keys, content types,
	// sizes and URL lifetimes.
	Policy() Policy
	// PresignPut returns a short-lived request that lets a client upload
	// exactly one object: the key, content type and (where the backend
	// supports it) content length are fixed by the signature.
	PresignPut(ctx context.Context, req PutRequest) (PresignedPut, error)
	// Head returns metadata of the current object at key, or ErrNotFound.
	Head(ctx context.Context, key string) (ObjectInfo, error)
}

// PutRequest describes one upload to presign. Key must come from
// Policy.SourceKey; ContentType must be the type that key was built for.
type PutRequest struct {
	Key           string
	ContentType   string
	ContentLength int64
}

// PresignedPut is a presigned upload request. The URL is a bearer
// capability until ExpiresAt: it must be returned only to the uploading
// client and never logged. String, GoString, LogValue and MarshalJSON
// redact it.
type PresignedPut struct {
	// URL is the full presigned URL, including signature query parameters.
	URL string
	// Method is the HTTP method to use (always PUT).
	Method string
	// Headers must be sent with exactly these values. Host and
	// Content-Length are omitted: HTTP clients set them automatically.
	Headers map[string]string
	// ContentLength is the exact body size the request was signed for.
	ContentLength int64
	// ExpiresAt is when the signature stops being accepted. With
	// temporary AWS credentials the URL can stop working earlier, when the
	// credentials expire.
	ExpiresAt time.Time
}

const redacted = "[REDACTED]"

// String implements fmt.Stringer without revealing the URL.
func (p PresignedPut) String() string {
	return "PresignedPut{Method: " + p.Method + ", URL: " + redacted + ", ExpiresAt: " + p.ExpiresAt.UTC().Format(time.RFC3339) + "}"
}

// GoString implements fmt.GoStringer without revealing the URL.
func (p PresignedPut) GoString() string { return p.String() }

// MarshalJSON implements json.Marshaler without revealing the URL, so the
// value cannot leak through JSON logging either. API responses must copy
// the fields they return into their own type explicitly.
func (p PresignedPut) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Method    string    `json:"method"`
		URL       string    `json:"url"`
		ExpiresAt time.Time `json:"expiresAt"`
	}{p.Method, redacted, p.ExpiresAt})
}

// LogValue implements slog.LogValuer without revealing the URL.
func (p PresignedPut) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("method", p.Method),
		slog.String("url", redacted),
		slog.Time("expires_at", p.ExpiresAt),
	)
}

// ObjectInfo is metadata of a stored object.
type ObjectInfo struct {
	Key         string
	Size        int64
	ContentType string
	// ETag is the entity tag as returned by the store (S3 quotes it).
	ETag string
	// VersionID identifies the object version; empty if the bucket is not
	// versioned.
	VersionID    string
	LastModified time.Time
}
