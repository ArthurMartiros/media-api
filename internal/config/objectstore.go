package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Object-store drivers. "none" disables uploads entirely.
const (
	ObjectStoreNone = "none"
	ObjectStoreS3   = "s3"
)

// Upload limits.
const (
	// DefaultUploadMaxBytes is the default per-upload size limit (2 GiB).
	DefaultUploadMaxBytes int64 = 2 << 30
	// MaxUploadMaxBytes is the largest object a single presigned S3 PUT can
	// create (5 GiB); larger files would need multipart uploads.
	MaxUploadMaxBytes int64 = 5 << 30
	// MinUploadMaxBytes rejects limits too small to hold any real video.
	MinUploadMaxBytes int64 = 1 << 20
)

// uploadContentTypes is the canonical allow-list of upload content types.
// S3_UPLOAD_CONTENT_TYPES can narrow it but never extend it. It is
// unexported so no other package can widen it; use UploadContentTypes.
var uploadContentTypes = []string{"video/mp4", "video/quicktime", "video/webm"}

// UploadContentTypes returns a copy of the upload content-type allow-list.
// Modifying the result does not affect validation.
func UploadContentTypes() []string { return slices.Clone(uploadContentTypes) }

// s3Vars are every variable that only has meaning with OBJECT_STORE_DRIVER=s3.
var s3Vars = []string{
	"S3_BUCKET", "S3_REGION", "S3_UPLOAD_PREFIX", "S3_UPLOAD_URL_TTL_SECONDS",
	"S3_UPLOAD_MAX_BYTES", "S3_UPLOAD_CONTENT_TYPES", "S3_ENDPOINT_URL", "S3_EXPECTED_BUCKET_OWNER",
	"S3_MAX_PENDING_UPLOADS", "S3_PENDING_UPLOAD_GRACE_SECONDS", "S3_PENDING_CLEANUP_INTERVAL_SECONDS",
	"S3_PENDING_CLEANUP_BATCH_SIZE",
}

// ObjectStoreConfig selects and configures object storage for media
// uploads. It is independent of StorageConfig, which configures the
// metadata repository.
type ObjectStoreConfig struct {
	Driver string // none | s3
	S3     S3Config
}

// Enabled reports whether uploads are configured. Only the known S3
// driver enables them: the zero value, "none" and any unknown driver
// report false, so a configuration that bypassed validation fails closed.
func (c ObjectStoreConfig) Enabled() bool { return c.Driver == ObjectStoreS3 }

// S3Config configures presigned uploads to a private S3 bucket. AWS
// credentials are never part of configuration; they come from the SDK's
// default credential chain.
type S3Config struct {
	Bucket string
	// Region defaults to AWS_REGION.
	Region string
	// UploadPrefix is the key prefix (without slashes at either end) under
	// which the backend places uploaded source objects. It never overlaps
	// CLOUDFRONT_MEDIA_PATH_PREFIX.
	UploadPrefix        string
	UploadURLTTL        time.Duration
	UploadMaxBytes      int64
	AllowedContentTypes []string
	// EndpointURL overrides the S3 endpoint (for a local S3-compatible
	// emulator). Accepted only when APP_ENV=local.
	EndpointURL string
	// ExpectedBucketOwner is the 12-digit AWS account ID that must own
	// Bucket. S3 rejects requests (including presigned uploads) for a
	// bucket owned by any other account, so a mistyped or re-registered
	// bucket name cannot receive uploads. Required outside APP_ENV=local.
	ExpectedBucketOwner string
	// MaxPendingUploads caps how many media items one owner may have
	// awaiting an upload at the same time. It is enforced atomically by the
	// metadata repository, which is shared by all replicas (PostgreSQL).
	MaxPendingUploads int
	// PendingUploadGrace is how long after its latest upload URL expired a
	// pending upload is kept before cleanup fails it ("upload_expired"). It
	// covers uploads that started just before the URL expired and the
	// completion call that follows.
	PendingUploadGrace time.Duration
	// PendingCleanupInterval is how often each replica runs cleanup, and
	// PendingCleanupBatchSize how many records one cleanup batch handles.
	PendingCleanupInterval  time.Duration
	PendingCleanupBatchSize int
}

// Stale pending-upload cleanup bounds.
const (
	DefaultPendingUploadGrace      = 12 * time.Hour
	MinPendingUploadGrace          = time.Hour
	MaxPendingUploadGrace          = 7 * 24 * time.Hour
	DefaultPendingCleanupInterval  = 5 * time.Minute
	DefaultPendingCleanupBatchSize = 100
)

// Pending-upload cap bounds.
const (
	DefaultMaxPendingUploads = 10
	MaxMaxPendingUploads     = 1000
)

func parseObjectStore(p *parser, awsRegion string) ObjectStoreConfig {
	s3 := S3Config{
		Bucket:              p.str("S3_BUCKET", ""),
		Region:              p.str("S3_REGION", awsRegion),
		UploadPrefix:        strings.Trim(p.str("S3_UPLOAD_PREFIX", ""), "/"),
		UploadURLTTL:        p.seconds("S3_UPLOAD_URL_TTL_SECONDS", 900),
		UploadMaxBytes:      p.int64("S3_UPLOAD_MAX_BYTES", DefaultUploadMaxBytes),
		AllowedContentTypes: p.list("S3_UPLOAD_CONTENT_TYPES"),
		EndpointURL:         p.str("S3_ENDPOINT_URL", ""),
		ExpectedBucketOwner: p.str("S3_EXPECTED_BUCKET_OWNER", ""),
		MaxPendingUploads:   p.integer("S3_MAX_PENDING_UPLOADS", DefaultMaxPendingUploads),

		PendingUploadGrace:      p.seconds("S3_PENDING_UPLOAD_GRACE_SECONDS", int(DefaultPendingUploadGrace.Seconds())),
		PendingCleanupInterval:  p.seconds("S3_PENDING_CLEANUP_INTERVAL_SECONDS", int(DefaultPendingCleanupInterval.Seconds())),
		PendingCleanupBatchSize: p.integer("S3_PENDING_CLEANUP_BATCH_SIZE", DefaultPendingCleanupBatchSize),
	}
	for i, ct := range s3.AllowedContentTypes {
		s3.AllowedContentTypes[i] = strings.ToLower(ct)
	}
	if len(s3.AllowedContentTypes) == 0 {
		s3.AllowedContentTypes = UploadContentTypes()
	}
	cfg := ObjectStoreConfig{Driver: strings.ToLower(p.str("OBJECT_STORE_DRIVER", ObjectStoreNone)), S3: s3}
	if cfg.Driver == ObjectStoreNone {
		// Settings that are ignored must not look effective.
		for _, k := range s3Vars {
			if p.str(k, "") != "" {
				p.errs = append(p.errs, fmt.Errorf("%s is set but OBJECT_STORE_DRIVER is none; set OBJECT_STORE_DRIVER=s3 or remove it", k))
			}
		}
		cfg.S3 = S3Config{}
	}
	return cfg
}

// validateObjectStore checks driver selection and, for S3, every setting.
// mediaPrefix is CLOUDFRONT_MEDIA_PATH_PREFIX and awsRegion is AWS_REGION,
// which Validate checks itself.
func validateObjectStore(c ObjectStoreConfig, env Environment, storageDriver, mediaPrefix, awsRegion string, add func(string, ...any), errs *[]error) {
	switch c.Driver {
	case ObjectStoreNone:
		return
	case ObjectStoreS3:
	default:
		add("OBJECT_STORE_DRIVER must be %q or %q", ObjectStoreNone, ObjectStoreS3)
		return
	}
	s := c.S3

	switch {
	case s.Bucket == "":
		add("S3_BUCKET is required when OBJECT_STORE_DRIVER=s3")
	default:
		if err := validateBucketName(s.Bucket); err != nil {
			add("S3_BUCKET: %w", err)
		}
	}

	switch {
	case s.Region == "":
		add("S3_REGION (or AWS_REGION) is required when OBJECT_STORE_DRIVER=s3")
	case s.Region == awsRegion:
		// Inherited from (or equal to) AWS_REGION, which Validate already
		// checks; validating it here would report the same problem twice.
	case !regionPattern.MatchString(s.Region):
		add("S3_REGION %q is not a valid region name", s.Region)
	}

	switch {
	case s.UploadPrefix == "":
		add("S3_UPLOAD_PREFIX is required when OBJECT_STORE_DRIVER=s3 (e.g. uploads)")
	case !ValidKeyPrefix(s.UploadPrefix):
		add("S3_UPLOAD_PREFIX must be lowercase path segments such as \"uploads\"")
	case PrefixesOverlap(s.UploadPrefix, mediaPrefix):
		add("S3_UPLOAD_PREFIX must not overlap CLOUDFRONT_MEDIA_PATH_PREFIX: uploaded sources must never sit under a path CloudFront serves, and served media must never sit under the upload path")
	}

	checkRange(errs, "S3_UPLOAD_URL_TTL_SECONDS", s.UploadURLTTL, time.Minute, time.Hour)
	if s.UploadMaxBytes < MinUploadMaxBytes || s.UploadMaxBytes > MaxUploadMaxBytes {
		add("S3_UPLOAD_MAX_BYTES must be between %d (1 MiB) and %d (5 GiB)", MinUploadMaxBytes, MaxUploadMaxBytes)
	}

	if len(s.AllowedContentTypes) == 0 {
		add("S3_UPLOAD_CONTENT_TYPES must allow at least one content type")
	}
	seen := map[string]bool{}
	for _, ct := range s.AllowedContentTypes {
		switch {
		case !slices.Contains(uploadContentTypes, ct):
			add("S3_UPLOAD_CONTENT_TYPES: %q is not supported (allowed: %s)", ct, strings.Join(uploadContentTypes, ", "))
		case seen[ct]:
			add("S3_UPLOAD_CONTENT_TYPES: %q is listed more than once", ct)
		}
		seen[ct] = true
	}

	if s.MaxPendingUploads < 1 || s.MaxPendingUploads > MaxMaxPendingUploads {
		add("S3_MAX_PENDING_UPLOADS must be between 1 and %d", MaxMaxPendingUploads)
	}
	checkRange(errs, "S3_PENDING_UPLOAD_GRACE_SECONDS", s.PendingUploadGrace, MinPendingUploadGrace, MaxPendingUploadGrace)
	if s.PendingUploadGrace < s.UploadURLTTL {
		add("S3_PENDING_UPLOAD_GRACE_SECONDS must not be shorter than S3_UPLOAD_URL_TTL_SECONDS")
	}
	checkRange(errs, "S3_PENDING_CLEANUP_INTERVAL_SECONDS", s.PendingCleanupInterval, time.Minute, time.Hour)
	if s.PendingCleanupBatchSize < 1 || s.PendingCleanupBatchSize > 1000 {
		add("S3_PENDING_CLEANUP_BATCH_SIZE must be between 1 and 1000")
	}
	// Upload state (and the pending-upload cap) must be shared by every
	// replica and survive restarts; the memory driver offers neither.
	if env != EnvLocal && storageDriver != StoragePostgres {
		add("OBJECT_STORE_DRIVER=s3 requires APP_STORAGE_DRIVER=postgres when APP_ENV is %s", env)
	}

	switch {
	case s.ExpectedBucketOwner != "":
		if !accountIDPattern.MatchString(s.ExpectedBucketOwner) {
			add("S3_EXPECTED_BUCKET_OWNER must be a 12-digit AWS account ID")
		}
	case env != EnvLocal:
		add("S3_EXPECTED_BUCKET_OWNER is required when OBJECT_STORE_DRIVER=s3 and APP_ENV is %s (the AWS account ID that owns S3_BUCKET)", env)
	}

	if s.EndpointURL != "" {
		if env != EnvLocal {
			add("S3_ENDPOINT_URL is a development-only option and is rejected when APP_ENV is not local")
		} else if err := validateEndpointURL(s.EndpointURL); err != nil {
			add("S3_ENDPOINT_URL: %w", err)
		}
	}
}

// accountIDPattern matches a 12-digit AWS account ID.
var accountIDPattern = regexp.MustCompile(`^[0-9]{12}$`)

// ValidAccountID reports whether id is a 12-digit AWS account ID.
func ValidAccountID(id string) bool { return accountIDPattern.MatchString(id) }

// ValidKeyPrefix reports whether p is an acceptable object-key prefix: 1-5
// "/"-separated segments of lowercase letters, digits, '_' and '-', each
// starting with a letter or digit, without leading, trailing or repeated
// slashes. It is the single rule for CLOUDFRONT_MEDIA_PATH_PREFIX,
// S3_UPLOAD_PREFIX and objectstore.Policy.
func ValidKeyPrefix(p string) bool { return prefixPattern.MatchString(p) }

// PrefixesOverlap reports whether one key prefix equals the other or
// contains it as a leading path segment sequence ("media/uploads" and
// "media" overlap; "media-uploads" and "media" do not).
func PrefixesOverlap(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

var (
	bucketNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$`)
	bucketReserved    = []string{"xn--", "sthree-", "amzn-s3-demo-"}
	bucketReservedEnd = []string{"-s3alias", "--ol-s3", "--x-s3", "--table-s3"}
)

// validateBucketName applies the S3 general-purpose bucket naming rules.
// Dots, although legal, are rejected: virtual-hosted HTTPS URLs (the form
// presigned URLs use) fail certificate validation for dotted bucket names.
func validateBucketName(b string) error {
	if strings.Contains(b, ".") {
		return errors.New("bucket names containing dots are not supported (presigned HTTPS URLs would fail TLS validation)")
	}
	if !bucketNamePattern.MatchString(b) {
		return errors.New("must be 3-63 characters of lowercase letters, digits and hyphens, starting and ending with a letter or digit")
	}
	for _, p := range bucketReserved {
		if strings.HasPrefix(b, p) {
			return fmt.Errorf("must not start with the reserved prefix %q", p)
		}
	}
	for _, s := range bucketReservedEnd {
		if strings.HasSuffix(b, s) {
			return fmt.Errorf("must not end with the reserved suffix %q", s)
		}
	}
	return nil
}

// validateEndpointURL checks a local emulator endpoint. Messages never
// include the value, which could carry credentials in its userinfo.
func validateEndpointURL(raw string) error {
	// url.Parse reports "http://h?" and "http://h#" with an empty RawQuery
	// and Fragment, so the delimiters themselves are rejected.
	if strings.ContainsAny(raw, "?#") {
		return errors.New("must not contain a query or fragment")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Hostname() == "" {
		return errors.New("must be an absolute URL such as http://localhost:9000")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return errors.New("must use http or https")
	}
	if u.User != nil {
		return errors.New("must not contain credentials; AWS credentials come from the SDK credential chain")
	}
	if u.Path != "" && u.Path != "/" {
		return errors.New("must not contain a path")
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return errors.New("has an invalid port")
		}
	}
	if ip := net.ParseIP(u.Hostname()); ip != nil && ip.IsUnspecified() {
		return errors.New("must name a reachable host")
	}
	return nil
}
