package objectstore

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"media-api/internal/config"
	"media-api/internal/security"
)

// SourceObjectName is the file name of an uploaded source, without the
// extension: keys have the form {prefix}/{mediaID}/source.{ext}.
const SourceObjectName = "source"

// Bounds for presigned URL lifetimes, matching S3_UPLOAD_URL_TTL_SECONDS.
const (
	MinURLTTL = time.Minute
	MaxURLTTL = time.Hour
)

// extensions maps each supported content type to the extension used in
// source keys. It must cover config.UploadContentTypes().
var extensions = map[string]string{
	"video/mp4":       "mp4",
	"video/quicktime": "mov",
	"video/webm":      "webm",
}

// Policy is a validated, immutable upload policy. The zero value is not
// usable: build one with NewPolicy or PolicyFromConfig.
type Policy struct {
	prefix       string
	maxBytes     int64
	contentTypes []string
	urlTTL       time.Duration
}

// NewPolicy validates its inputs and returns a Policy. prefix is the upload
// prefix and mediaPrefix the CloudFront-served media prefix
// (CLOUDFRONT_MEDIA_PATH_PREFIX); both must satisfy config.ValidKeyPrefix,
// the same rule configuration enforces, and they must not overlap in
// either direction, so uploaded sources can never sit under a served path.
// contentTypes is copied and must be a non-empty subset of
// config.UploadContentTypes().
func NewPolicy(prefix, mediaPrefix string, maxBytes int64, contentTypes []string, urlTTL time.Duration) (Policy, error) {
	bad := func(format string, a ...any) (Policy, error) {
		return Policy{}, fmt.Errorf("%w: %s", ErrInvalidPolicy, fmt.Sprintf(format, a...))
	}
	switch {
	case !config.ValidKeyPrefix(prefix):
		return bad("upload prefix must be lowercase path segments without leading, trailing or repeated slashes")
	case !config.ValidKeyPrefix(mediaPrefix):
		return bad("media prefix must be lowercase path segments without leading, trailing or repeated slashes")
	case config.PrefixesOverlap(prefix, mediaPrefix):
		return bad("upload prefix must not overlap the CloudFront media prefix")
	}
	if maxBytes < config.MinUploadMaxBytes || maxBytes > config.MaxUploadMaxBytes {
		return bad("maximum upload size must be between %d and %d bytes", config.MinUploadMaxBytes, config.MaxUploadMaxBytes)
	}
	if urlTTL < MinURLTTL || urlTTL > MaxURLTTL {
		return bad("URL lifetime must be between %s and %s", MinURLTTL, MaxURLTTL)
	}
	if len(contentTypes) == 0 {
		return bad("at least one content type is required")
	}
	supported := config.UploadContentTypes()
	for i, ct := range contentTypes {
		if !slices.Contains(supported, ct) || extensions[ct] == "" {
			return bad("content type %q is not supported", ct)
		}
		if slices.Contains(contentTypes[:i], ct) {
			return bad("content type %q is listed more than once", ct)
		}
	}
	return Policy{prefix: prefix, maxBytes: maxBytes, contentTypes: slices.Clone(contentTypes), urlTTL: urlTTL}, nil
}

// ErrUploadsDisabled is returned when building upload components from a
// configuration with OBJECT_STORE_DRIVER=none.
var ErrUploadsDisabled = errors.New("objectstore: uploads are disabled (OBJECT_STORE_DRIVER=none)")

// PolicyFromConfig builds the upload policy from the complete application
// configuration. It is the only supported way to build a production
// policy: it re-validates cfg, requires uploads to be enabled, and reads
// both the upload settings (cfg.ObjectStore.S3) and the CloudFront media
// prefix (cfg.CloudFront.MediaPathPrefix) itself, so callers cannot pair
// the upload prefix with the wrong media prefix.
func PolicyFromConfig(cfg *config.Config) (Policy, error) {
	if err := CheckUploadConfig(cfg); err != nil {
		return Policy{}, err
	}
	s := cfg.ObjectStore.S3
	return NewPolicy(s.UploadPrefix, cfg.CloudFront.MediaPathPrefix, s.UploadMaxBytes, s.AllowedContentTypes, s.UploadURLTTL)
}

// CheckUploadConfig reports whether cfg is a complete, valid configuration
// with uploads enabled.
func CheckUploadConfig(cfg *config.Config) error {
	if cfg == nil {
		return fmt.Errorf("%w: configuration is required", ErrInvalidPolicy)
	}
	// Validate first, so a tampered driver is reported as invalid rather
	// than as disabled; both fail closed.
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("%w: configuration is invalid: %w", ErrInvalidPolicy, err)
	}
	if !cfg.ObjectStore.Enabled() {
		return ErrUploadsDisabled
	}
	return nil
}

// Prefix returns the upload key prefix (no leading or trailing slash).
func (p Policy) Prefix() string { return p.prefix }

// MaxBytes returns the largest accepted upload, in bytes.
func (p Policy) MaxBytes() int64 { return p.maxBytes }

// URLTTL returns the lifetime of presigned upload URLs.
func (p Policy) URLTTL() time.Duration { return p.urlTTL }

// ContentTypes returns a copy of the accepted content types.
func (p Policy) ContentTypes() []string { return slices.Clone(p.contentTypes) }

// Allows reports whether contentType is accepted by this policy. Matching
// is exact: types are lowercase and carry no parameters.
func (p Policy) Allows(contentType string) bool { return slices.Contains(p.contentTypes, contentType) }

func (p Policy) valid() error {
	if p.prefix == "" {
		return fmt.Errorf("%w: policy is not initialized", ErrInvalidPolicy)
	}
	return nil
}

// SourceKey returns the object key for the source upload of mediaID with
// the given content type: {prefix}/{mediaID}/source.{ext}. It is the only
// way keys are created; callers never supply keys of their own.
func (p Policy) SourceKey(mediaID, contentType string) (string, error) {
	if err := p.valid(); err != nil {
		return "", err
	}
	if !security.ValidMediaID(mediaID) {
		return "", fmt.Errorf("%w: invalid media ID", ErrInvalidKey)
	}
	if !p.Allows(contentType) {
		return "", fmt.Errorf("%w: content type %q is not allowed", ErrInvalidRequest, contentType)
	}
	key := p.prefix + "/" + mediaID + "/" + SourceObjectName + "." + extensions[contentType]
	if !security.ValidObjectKey(key) {
		return "", fmt.Errorf("%w: generated key failed validation", ErrInvalidKey)
	}
	return key, nil
}

// ParseSourceKey checks that key has exactly the shape SourceKey produces
// under this policy's prefix and returns its media ID and the content type
// implied by its extension. The content type need not be in the policy's
// current allow-list, so objects uploaded before the list was narrowed can
// still be inspected; PresignPut additionally requires Allows.
func (p Policy) ParseSourceKey(key string) (mediaID, contentType string, err error) {
	if err := p.valid(); err != nil {
		return "", "", err
	}
	invalid := func(why string) (string, string, error) {
		return "", "", fmt.Errorf("%w: %s", ErrInvalidKey, why)
	}
	if !security.ValidObjectKey(key) {
		return invalid("malformed key")
	}
	rest, ok := strings.CutPrefix(key, p.prefix+"/")
	if !ok {
		return invalid("key is outside the upload prefix")
	}
	mediaID, name, ok := strings.Cut(rest, "/")
	if !ok || strings.Contains(name, "/") {
		return invalid("key must be {prefix}/{mediaID}/" + SourceObjectName + ".{ext}")
	}
	if !security.ValidMediaID(mediaID) {
		return invalid("invalid media ID")
	}
	ext, ok := strings.CutPrefix(name, SourceObjectName+".")
	if !ok {
		return invalid("unexpected object name")
	}
	for ct, e := range extensions {
		if e == ext {
			contentType = ct
		}
	}
	if contentType == "" {
		return invalid("unsupported extension")
	}
	return mediaID, contentType, nil
}

// CheckPut validates an upload request against the policy: the key must
// be a source key, the content type must be allowed and must be the one
// the key was built for, and the size must be between 1 byte and MaxBytes.
func (p Policy) CheckPut(r PutRequest) error {
	_, keyType, err := p.ParseSourceKey(r.Key)
	if err != nil {
		return err
	}
	switch {
	case !p.Allows(r.ContentType):
		return fmt.Errorf("%w: content type %q is not allowed", ErrInvalidRequest, r.ContentType)
	case r.ContentType != keyType:
		return fmt.Errorf("%w: content type does not match the object key", ErrInvalidRequest)
	case r.ContentLength < 1:
		return fmt.Errorf("%w: content length must be positive", ErrInvalidRequest)
	case r.ContentLength > p.maxBytes:
		return fmt.Errorf("%w: content length exceeds the %d-byte limit", ErrInvalidRequest, p.maxBytes)
	}
	return nil
}
