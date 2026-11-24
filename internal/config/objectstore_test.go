package config_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"media-api/internal/config"
	"media-api/internal/testutil"
)

// prodS3 is a complete, valid S3 upload configuration for prodEnv.
func prodS3(over map[string]string) map[string]string {
	env := map[string]string{
		"OBJECT_STORE_DRIVER": "s3",
		"S3_BUCKET":           "media-ops-platform-dev-099989192901",
		"S3_UPLOAD_PREFIX":    "uploads",
		"AWS_REGION":          "eu-central-1",
		// Matches the media bucket's account; required outside local.
		"S3_EXPECTED_BUCKET_OWNER": "099989192901",
		// Uploads outside local need shared, durable metadata storage.
		"APP_STORAGE_DRIVER": "postgres", "APP_DATA_FILE": "", "DATABASE_URL": prodDBURL,
	}
	for k, v := range over {
		env[k] = v
	}
	return env
}

func TestObjectStoreDisabledByDefault(t *testing.T) {
	for name, base := range map[string]map[string]string{"local": localEnv, "production": prodEnv} {
		t.Run(name, func(t *testing.T) {
			cfg, err := config.Load(testutil.Env(base))
			if err != nil {
				t.Fatal(err)
			}
			obs := cfg.ObjectStore
			if obs.Driver != config.ObjectStoreNone || obs.Enabled() {
				t.Fatalf("driver = %q, want none", obs.Driver)
			}
			if obs.S3.Bucket != "" || obs.S3.UploadPrefix != "" || obs.S3.Region != "" || obs.S3.AllowedContentTypes != nil {
				t.Fatalf("S3 settings populated while disabled: %+v", obs.S3)
			}
		})
	}
	// Explicit "none" (any case) and an AWS_REGION used for Secrets Manager
	// alone do not enable or require anything.
	cfg, err := config.Load(testutil.Env(prodEnv, map[string]string{"OBJECT_STORE_DRIVER": "NONE", "AWS_REGION": "eu-central-1"}))
	if err != nil || cfg.ObjectStore.Enabled() {
		t.Fatalf("explicit none: %v %+v", err, cfg)
	}
}

func TestObjectStoreS3Defaults(t *testing.T) {
	cfg, err := config.Load(testutil.Env(prodEnv, prodS3(nil)))
	if err != nil {
		t.Fatal(err)
	}
	obs := cfg.ObjectStore
	if obs.Driver != config.ObjectStoreS3 || !obs.Enabled() {
		t.Fatalf("driver = %q", obs.Driver)
	}
	s := obs.S3
	if s.Bucket != "media-ops-platform-dev-099989192901" || s.Region != "eu-central-1" || s.UploadPrefix != "uploads" ||
		s.UploadURLTTL != 15*time.Minute || s.UploadMaxBytes != 2<<30 || s.EndpointURL != "" {
		t.Fatalf("S3 defaults = %+v", s)
	}
	if !slices.Equal(s.AllowedContentTypes, []string{"video/mp4", "video/quicktime", "video/webm"}) {
		t.Fatalf("content types = %v", s.AllowedContentTypes)
	}
	// The default list is a copy: changing it cannot widen the allow-list.
	s.AllowedContentTypes[0] = "text/html"
	if config.UploadContentTypes()[0] != "video/mp4" {
		t.Fatal("default content types alias the package allow-list")
	}
}

func TestObjectStoreS3ValidConfigurations(t *testing.T) {
	cases := []struct {
		name  string
		base  map[string]string
		over  map[string]string
		check func(t *testing.T, s config.S3Config)
	}{
		{"explicit region overrides AWS_REGION", prodEnv, prodS3(map[string]string{"S3_REGION": "eu-west-1"}),
			func(t *testing.T, s config.S3Config) {
				if s.Region != "eu-west-1" {
					t.Errorf("region = %q", s.Region)
				}
			}},
		{"region without AWS_REGION", prodEnv, prodS3(map[string]string{"AWS_REGION": "", "S3_REGION": "us-east-1"}),
			func(t *testing.T, s config.S3Config) {
				if s.Region != "us-east-1" {
					t.Errorf("region = %q", s.Region)
				}
			}},
		{"limits at the lower bounds", prodEnv, prodS3(map[string]string{"S3_UPLOAD_URL_TTL_SECONDS": "60", "S3_UPLOAD_MAX_BYTES": "1048576"}),
			func(t *testing.T, s config.S3Config) {
				if s.UploadURLTTL != time.Minute || s.UploadMaxBytes != 1<<20 {
					t.Errorf("limits = %v %d", s.UploadURLTTL, s.UploadMaxBytes)
				}
			}},
		{"limits at the upper bounds", prodEnv, prodS3(map[string]string{"S3_UPLOAD_URL_TTL_SECONDS": "3600", "S3_UPLOAD_MAX_BYTES": "5368709120"}),
			func(t *testing.T, s config.S3Config) {
				if s.UploadURLTTL != time.Hour || s.UploadMaxBytes != 5<<30 {
					t.Errorf("limits = %v %d", s.UploadURLTTL, s.UploadMaxBytes)
				}
			}},
		{"narrowed and normalized content types", prodEnv, prodS3(map[string]string{"S3_UPLOAD_CONTENT_TYPES": " Video/MP4 , video/webm "}),
			func(t *testing.T, s config.S3Config) {
				if !slices.Equal(s.AllowedContentTypes, []string{"video/mp4", "video/webm"}) {
					t.Errorf("content types = %v", s.AllowedContentTypes)
				}
			}},
		{"blank content types fall back to the full list", prodEnv, prodS3(map[string]string{"S3_UPLOAD_CONTENT_TYPES": " , "}),
			func(t *testing.T, s config.S3Config) {
				if len(s.AllowedContentTypes) != 3 {
					t.Errorf("content types = %v", s.AllowedContentTypes)
				}
			}},
		{"nested prefix with surrounding slashes", prodEnv, prodS3(map[string]string{"S3_UPLOAD_PREFIX": "/ingest/raw/"}),
			func(t *testing.T, s config.S3Config) {
				if s.UploadPrefix != "ingest/raw" {
					t.Errorf("prefix = %q", s.UploadPrefix)
				}
			}},
		{"prefix sharing characters but not a segment", prodEnv, prodS3(map[string]string{"S3_UPLOAD_PREFIX": "media-uploads"}),
			func(t *testing.T, s config.S3Config) {
				if s.UploadPrefix != "media-uploads" {
					t.Errorf("prefix = %q", s.UploadPrefix)
				}
			}},
		{"sibling under a common parent", prodEnv, prodS3(map[string]string{"CLOUDFRONT_MEDIA_PATH_PREFIX": "content/media", "CLOUDFRONT_COOKIE_PATH": "", "S3_UPLOAD_PREFIX": "content/uploads"}),
			func(t *testing.T, s config.S3Config) {
				if s.UploadPrefix != "content/uploads" {
					t.Errorf("prefix = %q", s.UploadPrefix)
				}
			}},
		{"driver is case-insensitive", prodEnv, prodS3(map[string]string{"OBJECT_STORE_DRIVER": "S3"}), nil},
		{"local endpoint override", localEnv, prodS3(map[string]string{"S3_ENDPOINT_URL": "http://localhost:9000"}),
			func(t *testing.T, s config.S3Config) {
				if s.EndpointURL != "http://localhost:9000" {
					t.Errorf("endpoint = %q", s.EndpointURL)
				}
			}},
		{"local endpoint on a compose service", localEnv, prodS3(map[string]string{"S3_ENDPOINT_URL": "https://s3-emulator:4566/"}), nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg, err := config.Load(testutil.Env(c.base, c.over))
			if err != nil {
				t.Fatal(err)
			}
			if cfg.ObjectStore.Driver != config.ObjectStoreS3 {
				t.Fatalf("driver = %q", cfg.ObjectStore.Driver)
			}
			if c.check != nil {
				c.check(t, cfg.ObjectStore.S3)
			}
		})
	}
}

func TestObjectStoreRejectsInvalidConfiguration(t *testing.T) {
	const endpointSecret = "emulator-secret-must-not-leak"
	cases := []struct {
		name, wantErr string
		base, over    map[string]string
	}{
		// Driver selection.
		{"unknown driver", `OBJECT_STORE_DRIVER must be "none" or "s3"`, prodEnv, map[string]string{"OBJECT_STORE_DRIVER": "gcs"}},
		{"bucket without driver", "S3_BUCKET is set but OBJECT_STORE_DRIVER is none", prodEnv, map[string]string{"S3_BUCKET": "media-bucket"}},
		{"prefix without driver", "S3_UPLOAD_PREFIX is set but OBJECT_STORE_DRIVER is none", localEnv, map[string]string{"S3_UPLOAD_PREFIX": "uploads"}},
		{"ttl without driver", "S3_UPLOAD_URL_TTL_SECONDS is set but OBJECT_STORE_DRIVER is none", prodEnv, map[string]string{"S3_UPLOAD_URL_TTL_SECONDS": "900"}},
		{"endpoint without driver", "S3_ENDPOINT_URL is set but OBJECT_STORE_DRIVER is none", localEnv, map[string]string{"S3_ENDPOINT_URL": "http://localhost:9000"}},

		// Required settings.
		{"missing bucket", "S3_BUCKET is required", prodEnv, prodS3(map[string]string{"S3_BUCKET": ""})},
		{"missing prefix", "S3_UPLOAD_PREFIX is required", prodEnv, prodS3(map[string]string{"S3_UPLOAD_PREFIX": ""})},
		{"slashes-only prefix", "S3_UPLOAD_PREFIX is required", prodEnv, prodS3(map[string]string{"S3_UPLOAD_PREFIX": "//"})},
		{"missing region", "S3_REGION (or AWS_REGION) is required", prodEnv, prodS3(map[string]string{"AWS_REGION": ""})},

		// Bucket names.
		{"bucket too short", "S3_BUCKET: must be 3-63", prodEnv, prodS3(map[string]string{"S3_BUCKET": "ab"})},
		{"bucket too long", "S3_BUCKET: must be 3-63", prodEnv, prodS3(map[string]string{"S3_BUCKET": strings.Repeat("a", 64)})},
		{"bucket uppercase", "S3_BUCKET: must be 3-63", prodEnv, prodS3(map[string]string{"S3_BUCKET": "Media-Bucket"})},
		{"bucket underscore", "S3_BUCKET: must be 3-63", prodEnv, prodS3(map[string]string{"S3_BUCKET": "media_bucket"})},
		{"bucket leading hyphen", "S3_BUCKET: must be 3-63", prodEnv, prodS3(map[string]string{"S3_BUCKET": "-media"})},
		{"bucket trailing hyphen", "S3_BUCKET: must be 3-63", prodEnv, prodS3(map[string]string{"S3_BUCKET": "media-"})},
		{"bucket with dots", "S3_BUCKET: bucket names containing dots", prodEnv, prodS3(map[string]string{"S3_BUCKET": "media.example.com"})},
		{"bucket as IP", "S3_BUCKET: bucket names containing dots", prodEnv, prodS3(map[string]string{"S3_BUCKET": "192.168.1.1"})},
		{"bucket ARN", "S3_BUCKET: must be 3-63", prodEnv, prodS3(map[string]string{"S3_BUCKET": "arn:aws:s3:::media-bucket"})},
		{"bucket URL", "S3_BUCKET: must be 3-63", prodEnv, prodS3(map[string]string{"S3_BUCKET": "s3://media-bucket"})},
		{"bucket reserved prefix", `reserved prefix "xn--"`, prodEnv, prodS3(map[string]string{"S3_BUCKET": "xn--media"})},
		{"bucket reserved sthree", `reserved prefix "sthree-"`, prodEnv, prodS3(map[string]string{"S3_BUCKET": "sthree-media"})},
		{"bucket reserved suffix", `reserved suffix "-s3alias"`, prodEnv, prodS3(map[string]string{"S3_BUCKET": "media-s3alias"})},
		{"bucket directory suffix", `reserved suffix "--x-s3"`, prodEnv, prodS3(map[string]string{"S3_BUCKET": "media--x-s3"})},

		// Region.
		{"invalid explicit region", `S3_REGION "eu-central"`, prodEnv, prodS3(map[string]string{"S3_REGION": "eu-central"})},
		{"invalid defaulted region", `AWS_REGION "Frankfurt"`, prodEnv, prodS3(map[string]string{"AWS_REGION": "Frankfurt"})},

		// Prefix.
		{"prefix uppercase", "S3_UPLOAD_PREFIX must be lowercase", prodEnv, prodS3(map[string]string{"S3_UPLOAD_PREFIX": "Uploads"})},
		{"prefix traversal", "S3_UPLOAD_PREFIX must be lowercase", prodEnv, prodS3(map[string]string{"S3_UPLOAD_PREFIX": "uploads/../media"})},
		{"prefix dot segment", "S3_UPLOAD_PREFIX must be lowercase", prodEnv, prodS3(map[string]string{"S3_UPLOAD_PREFIX": "./uploads"})},
		{"prefix empty segment", "S3_UPLOAD_PREFIX must be lowercase", prodEnv, prodS3(map[string]string{"S3_UPLOAD_PREFIX": "uploads//raw"})},
		{"prefix wildcard", "S3_UPLOAD_PREFIX must be lowercase", prodEnv, prodS3(map[string]string{"S3_UPLOAD_PREFIX": "uploads*"})},
		{"prefix encoded", "S3_UPLOAD_PREFIX must be lowercase", prodEnv, prodS3(map[string]string{"S3_UPLOAD_PREFIX": "uploads%2f"})},
		{"prefix whitespace", "S3_UPLOAD_PREFIX must be lowercase", prodEnv, prodS3(map[string]string{"S3_UPLOAD_PREFIX": "up loads"})},
		{"prefix too deep", "S3_UPLOAD_PREFIX must be lowercase", prodEnv, prodS3(map[string]string{"S3_UPLOAD_PREFIX": "a/b/c/d/e/f"})},

		// Overlap with the CloudFront media prefix, in both directions.
		{"prefix equals media prefix", "must not overlap CLOUDFRONT_MEDIA_PATH_PREFIX", prodEnv, prodS3(map[string]string{"S3_UPLOAD_PREFIX": "media"})},
		{"prefix inside media prefix", "must not overlap CLOUDFRONT_MEDIA_PATH_PREFIX", prodEnv, prodS3(map[string]string{"S3_UPLOAD_PREFIX": "media/uploads"})},
		{"media prefix inside upload prefix", "must not overlap CLOUDFRONT_MEDIA_PATH_PREFIX", prodEnv,
			prodS3(map[string]string{"S3_UPLOAD_PREFIX": "content", "CLOUDFRONT_MEDIA_PATH_PREFIX": "content/media", "CLOUDFRONT_COOKIE_PATH": ""})},
		{"overlap after slash trimming", "must not overlap CLOUDFRONT_MEDIA_PATH_PREFIX", prodEnv, prodS3(map[string]string{"S3_UPLOAD_PREFIX": "/media/"})},

		// TTL.
		{"ttl too short", "S3_UPLOAD_URL_TTL_SECONDS must be between 60 and 3600", prodEnv, prodS3(map[string]string{"S3_UPLOAD_URL_TTL_SECONDS": "59"})},
		{"ttl too long", "S3_UPLOAD_URL_TTL_SECONDS must be between 60 and 3600", prodEnv, prodS3(map[string]string{"S3_UPLOAD_URL_TTL_SECONDS": "3601"})},
		{"ttl zero", "S3_UPLOAD_URL_TTL_SECONDS must be between 60 and 3600", prodEnv, prodS3(map[string]string{"S3_UPLOAD_URL_TTL_SECONDS": "0"})},
		{"ttl negative", "S3_UPLOAD_URL_TTL_SECONDS must be between 60 and 3600", prodEnv, prodS3(map[string]string{"S3_UPLOAD_URL_TTL_SECONDS": "-900"})},
		{"ttl not an integer", "S3_UPLOAD_URL_TTL_SECONDS must be an integer", prodEnv, prodS3(map[string]string{"S3_UPLOAD_URL_TTL_SECONDS": "15m"})},

		// Size limit.
		{"max bytes above 5 GiB", "S3_UPLOAD_MAX_BYTES must be between", prodEnv, prodS3(map[string]string{"S3_UPLOAD_MAX_BYTES": "5368709121"})},
		{"max bytes below 1 MiB", "S3_UPLOAD_MAX_BYTES must be between", prodEnv, prodS3(map[string]string{"S3_UPLOAD_MAX_BYTES": "1048575"})},
		{"max bytes zero", "S3_UPLOAD_MAX_BYTES must be between", prodEnv, prodS3(map[string]string{"S3_UPLOAD_MAX_BYTES": "0"})},
		{"max bytes negative", "S3_UPLOAD_MAX_BYTES must be between", prodEnv, prodS3(map[string]string{"S3_UPLOAD_MAX_BYTES": "-1"})},
		{"max bytes with unit", "S3_UPLOAD_MAX_BYTES must be an integer", prodEnv, prodS3(map[string]string{"S3_UPLOAD_MAX_BYTES": "2GiB"})},
		{"max bytes overflow", "S3_UPLOAD_MAX_BYTES must be an integer", prodEnv, prodS3(map[string]string{"S3_UPLOAD_MAX_BYTES": "99999999999999999999"})},

		// Content types.
		{"unsupported content type", `"video/x-matroska" is not supported`, prodEnv, prodS3(map[string]string{"S3_UPLOAD_CONTENT_TYPES": "video/mp4,video/x-matroska"})},
		{"wildcard content type", `"video/*" is not supported`, prodEnv, prodS3(map[string]string{"S3_UPLOAD_CONTENT_TYPES": "video/*"})},
		{"content type with parameters", "is not supported", prodEnv, prodS3(map[string]string{"S3_UPLOAD_CONTENT_TYPES": "video/mp4; codecs=avc1"})},
		{"html content type", `"text/html" is not supported`, prodEnv, prodS3(map[string]string{"S3_UPLOAD_CONTENT_TYPES": "text/html"})},
		{"duplicate content type", "listed more than once", prodEnv, prodS3(map[string]string{"S3_UPLOAD_CONTENT_TYPES": "video/mp4,VIDEO/MP4"})},

		// Endpoint override: local only, and well-formed.
		{"endpoint in production", "S3_ENDPOINT_URL is a development-only option", prodEnv, prodS3(map[string]string{"S3_ENDPOINT_URL": "https://s3.eu-central-1.amazonaws.com"})},
		{"endpoint in dev", "S3_ENDPOINT_URL is a development-only option", prodEnv, prodS3(map[string]string{"APP_ENV": "dev", "S3_ENDPOINT_URL": "http://localhost:9000"})},
		{"endpoint in staging", "S3_ENDPOINT_URL is a development-only option", prodEnv, prodS3(map[string]string{"APP_ENV": "staging", "S3_ENDPOINT_URL": "http://localhost:9000"})},
		{"endpoint without scheme", "S3_ENDPOINT_URL: must be an absolute URL", localEnv, prodS3(map[string]string{"S3_ENDPOINT_URL": "localhost:9000"})},
		{"endpoint relative", "S3_ENDPOINT_URL: must be an absolute URL", localEnv, prodS3(map[string]string{"S3_ENDPOINT_URL": "/s3"})},
		{"endpoint bad scheme", "S3_ENDPOINT_URL: must use http or https", localEnv, prodS3(map[string]string{"S3_ENDPOINT_URL": "ftp://localhost:21"})},
		{"endpoint with credentials", "S3_ENDPOINT_URL: must not contain credentials", localEnv, prodS3(map[string]string{"S3_ENDPOINT_URL": "http://key:" + endpointSecret + "@localhost:9000"})},
		{"endpoint with path", "S3_ENDPOINT_URL: must not contain a path", localEnv, prodS3(map[string]string{"S3_ENDPOINT_URL": "http://localhost:9000/bucket"})},
		{"endpoint with query", "S3_ENDPOINT_URL: must not contain a query or fragment", localEnv, prodS3(map[string]string{"S3_ENDPOINT_URL": "http://localhost:9000?x=1"})},
		{"endpoint with empty query", "S3_ENDPOINT_URL: must not contain a query or fragment", localEnv, prodS3(map[string]string{"S3_ENDPOINT_URL": "http://localhost:9000?"})},
		{"endpoint with empty fragment", "S3_ENDPOINT_URL: must not contain a query or fragment", localEnv, prodS3(map[string]string{"S3_ENDPOINT_URL": "http://localhost:9000#"})},
		{"endpoint with fragment", "S3_ENDPOINT_URL: must not contain a query or fragment", localEnv, prodS3(map[string]string{"S3_ENDPOINT_URL": "http://localhost:9000#" + endpointSecret})},
		{"endpoint with slash then delimiters", "S3_ENDPOINT_URL: must not contain a query or fragment", localEnv, prodS3(map[string]string{"S3_ENDPOINT_URL": "http://localhost:9000/?#"})},
		{"endpoint with secret in query", "S3_ENDPOINT_URL: must not contain a query or fragment", localEnv, prodS3(map[string]string{"S3_ENDPOINT_URL": "http://localhost:9000/?token=" + endpointSecret})},
		{"endpoint with delimiter in host", "S3_ENDPOINT_URL: must not contain a query or fragment", localEnv, prodS3(map[string]string{"S3_ENDPOINT_URL": "http://local?host:9000"})},
		{"endpoint bad port", "S3_ENDPOINT_URL: has an invalid port", localEnv, prodS3(map[string]string{"S3_ENDPOINT_URL": "http://localhost:99999"})},
		{"memory driver with uploads in production", "OBJECT_STORE_DRIVER=s3 requires APP_STORAGE_DRIVER=postgres when APP_ENV is production", prodEnv,
			prodS3(map[string]string{"APP_STORAGE_DRIVER": "memory", "APP_DATA_FILE": "/etc/media-api/data.json", "DATABASE_URL": ""})},
		{"memory driver with uploads in dev", "OBJECT_STORE_DRIVER=s3 requires APP_STORAGE_DRIVER=postgres when APP_ENV is dev", prodEnv,
			prodS3(map[string]string{"APP_ENV": "dev", "APP_STORAGE_DRIVER": "", "DATABASE_URL": ""})},
		{"pending cap zero", "S3_MAX_PENDING_UPLOADS must be between 1 and 1000", prodEnv, prodS3(map[string]string{"S3_MAX_PENDING_UPLOADS": "0"})},
		{"pending cap too large", "S3_MAX_PENDING_UPLOADS must be between 1 and 1000", prodEnv, prodS3(map[string]string{"S3_MAX_PENDING_UPLOADS": "1001"})},
		{"pending cap not a number", "S3_MAX_PENDING_UPLOADS must be an integer", prodEnv, prodS3(map[string]string{"S3_MAX_PENDING_UPLOADS": "ten"})},
		{"grace below 1 hour", "S3_PENDING_UPLOAD_GRACE_SECONDS must be between 3600 and 604800 seconds", prodEnv, prodS3(map[string]string{"S3_PENDING_UPLOAD_GRACE_SECONDS": "3599"})},
		{"grace above 7 days", "S3_PENDING_UPLOAD_GRACE_SECONDS must be between 3600 and 604800 seconds", prodEnv, prodS3(map[string]string{"S3_PENDING_UPLOAD_GRACE_SECONDS": "604801"})},
		{"grace not a number", "S3_PENDING_UPLOAD_GRACE_SECONDS must be an integer", prodEnv, prodS3(map[string]string{"S3_PENDING_UPLOAD_GRACE_SECONDS": "12h"})},
		{"cleanup interval too short", "S3_PENDING_CLEANUP_INTERVAL_SECONDS must be between 60 and 3600 seconds", prodEnv, prodS3(map[string]string{"S3_PENDING_CLEANUP_INTERVAL_SECONDS": "59"})},
		{"cleanup interval too long", "S3_PENDING_CLEANUP_INTERVAL_SECONDS must be between 60 and 3600 seconds", prodEnv, prodS3(map[string]string{"S3_PENDING_CLEANUP_INTERVAL_SECONDS": "3601"})},
		{"cleanup batch zero", "S3_PENDING_CLEANUP_BATCH_SIZE must be between 1 and 1000", prodEnv, prodS3(map[string]string{"S3_PENDING_CLEANUP_BATCH_SIZE": "0"})},
		{"cleanup batch too large", "S3_PENDING_CLEANUP_BATCH_SIZE must be between 1 and 1000", prodEnv, prodS3(map[string]string{"S3_PENDING_CLEANUP_BATCH_SIZE": "1001"})},
		{"grace without driver", "S3_PENDING_UPLOAD_GRACE_SECONDS is set but OBJECT_STORE_DRIVER is none", prodEnv, map[string]string{"S3_PENDING_UPLOAD_GRACE_SECONDS": "43200"}},
		{"pending cap without driver", "S3_MAX_PENDING_UPLOADS is set but OBJECT_STORE_DRIVER is none", prodEnv, map[string]string{"S3_MAX_PENDING_UPLOADS": "5"}},
		{"owner without driver", "S3_EXPECTED_BUCKET_OWNER is set but OBJECT_STORE_DRIVER is none", prodEnv, map[string]string{"S3_EXPECTED_BUCKET_OWNER": "099989192901"}},
		{"owner missing in production", "S3_EXPECTED_BUCKET_OWNER is required when OBJECT_STORE_DRIVER=s3 and APP_ENV is production", prodEnv, prodS3(map[string]string{"S3_EXPECTED_BUCKET_OWNER": ""})},
		{"owner missing in dev", "S3_EXPECTED_BUCKET_OWNER is required when OBJECT_STORE_DRIVER=s3 and APP_ENV is dev", prodEnv, prodS3(map[string]string{"APP_ENV": "dev", "S3_EXPECTED_BUCKET_OWNER": ""})},
		{"owner missing in staging", "S3_EXPECTED_BUCKET_OWNER is required", prodEnv, prodS3(map[string]string{"APP_ENV": "staging", "S3_EXPECTED_BUCKET_OWNER": ""})},
		{"owner too short", "S3_EXPECTED_BUCKET_OWNER must be a 12-digit AWS account ID", prodEnv, prodS3(map[string]string{"S3_EXPECTED_BUCKET_OWNER": "09998919290"})},
		{"owner too long", "S3_EXPECTED_BUCKET_OWNER must be a 12-digit AWS account ID", prodEnv, prodS3(map[string]string{"S3_EXPECTED_BUCKET_OWNER": "0999891929011"})},
		{"owner with letters", "S3_EXPECTED_BUCKET_OWNER must be a 12-digit AWS account ID", prodEnv, prodS3(map[string]string{"S3_EXPECTED_BUCKET_OWNER": "09998919290a"})},
		{"owner with dashes", "S3_EXPECTED_BUCKET_OWNER must be a 12-digit AWS account ID", prodEnv, prodS3(map[string]string{"S3_EXPECTED_BUCKET_OWNER": "0999-8919-2901"})},
		{"owner as ARN", "S3_EXPECTED_BUCKET_OWNER must be a 12-digit AWS account ID", prodEnv, prodS3(map[string]string{"S3_EXPECTED_BUCKET_OWNER": "arn:aws:iam::099989192901:root"})},
		{"owner unicode digits", "S3_EXPECTED_BUCKET_OWNER must be a 12-digit AWS account ID", prodEnv, prodS3(map[string]string{"S3_EXPECTED_BUCKET_OWNER": "٠٩٩٩٨٩١٩٢٩٠١"})},
		{"malformed owner in local", "S3_EXPECTED_BUCKET_OWNER must be a 12-digit AWS account ID", localEnv, prodS3(map[string]string{"S3_EXPECTED_BUCKET_OWNER": "x"})},
		{"endpoint unspecified host", "S3_ENDPOINT_URL: must name a reachable host", localEnv, prodS3(map[string]string{"S3_ENDPOINT_URL": "http://0.0.0.0:9000"})},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := config.Load(testutil.Env(c.base, c.over))
			if err == nil {
				t.Fatal("expected error")
			}
			if !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("error %q does not mention %q", err, c.wantErr)
			}
			if strings.Contains(err.Error(), endpointSecret) {
				t.Fatalf("error leaks the endpoint URL: %v", err)
			}
		})
	}
}

// TestObjectStoreReportsAllProblems checks that several S3 problems are
// reported together, like every other configuration error.
func TestObjectStoreReportsAllProblems(t *testing.T) {
	_, err := config.Load(testutil.Env(prodEnv, prodS3(map[string]string{
		"S3_BUCKET": "", "S3_UPLOAD_PREFIX": "media", "S3_UPLOAD_URL_TTL_SECONDS": "5", "S3_UPLOAD_MAX_BYTES": "0",
		"S3_UPLOAD_CONTENT_TYPES": "image/png", "S3_ENDPOINT_URL": "http://localhost:9000",
	})))
	if err == nil {
		t.Fatal("expected error")
	}
	for _, want := range []string{"S3_BUCKET is required", "must not overlap", "S3_UPLOAD_URL_TTL_SECONDS", "S3_UPLOAD_MAX_BYTES", "image/png", "S3_ENDPOINT_URL"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not mention %q: %v", want, err)
		}
	}
}

// TestObjectStoreIndependentOfRepositoryStorage pins that the upload
// configuration neither depends on nor changes APP_STORAGE_DRIVER.
func TestObjectStoreIndependentOfRepositoryStorage(t *testing.T) {
	// Uploads never change the repository driver.
	cfg, err := config.Load(testutil.Env(prodEnv, prodS3(nil)))
	if err != nil || cfg.Storage.Driver != config.StoragePostgres || cfg.ObjectStore.Driver != config.ObjectStoreS3 {
		t.Fatalf("production: %v", err)
	}
	// Local development may combine uploads with the memory driver.
	cfg, err = config.Load(testutil.Env(localEnv, prodS3(map[string]string{"APP_STORAGE_DRIVER": "memory", "DATABASE_URL": ""})))
	if err != nil || cfg.Storage.Driver != config.StorageMemory {
		t.Fatalf("local memory with uploads: %v", err)
	}
	// The migrate command ignores upload settings entirely.
	mc, err := config.LoadMigrationConfig(testutil.Env(map[string]string{
		"APP_ENV": "production", "DATABASE_URL": prodDBURL, "OBJECT_STORE_DRIVER": "bogus", "S3_BUCKET": "Not Valid",
	}))
	if err != nil || mc.Storage.Driver != config.StoragePostgres {
		t.Fatalf("migrate config affected by upload settings: %v", err)
	}
}

// TestObjectStoreEnabledOnlyForS3 pins F1: only the known S3 driver enables
// uploads, so a configuration that never passed validation fails closed.
func TestObjectStoreEnabledOnlyForS3(t *testing.T) {
	for _, c := range []struct {
		driver string
		want   bool
	}{
		{"", false}, // zero value
		{config.ObjectStoreNone, false},
		{"gcs", false},
		{"S3", false}, // not normalized: Validate rejects it too
		{" s3", false},
		{config.ObjectStoreS3, true},
	} {
		if got := (config.ObjectStoreConfig{Driver: c.driver}).Enabled(); got != c.want {
			t.Errorf("Enabled() with driver %q = %v, want %v", c.driver, got, c.want)
		}
	}
	if (config.ObjectStoreConfig{}).Enabled() || (config.Config{}).ObjectStore.Enabled() {
		t.Error("zero-value configuration enables uploads")
	}
	// A programmatically introduced unknown driver is rejected by Validate
	// and does not enable uploads.
	cfg, err := config.Load(testutil.Env(prodEnv, prodS3(nil)))
	if err != nil {
		t.Fatal(err)
	}
	cfg.ObjectStore.Driver = "gcs"
	if cfg.ObjectStore.Enabled() {
		t.Error("unknown driver enables uploads")
	}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "OBJECT_STORE_DRIVER must be") {
		t.Errorf("Validate accepted an unknown driver: %v", err)
	}
}

// TestUploadContentTypesIsImmutable pins F6: callers get copies and cannot
// widen the canonical allow-list used by validation.
func TestUploadContentTypesIsImmutable(t *testing.T) {
	want := []string{"video/mp4", "video/quicktime", "video/webm"}
	got := config.UploadContentTypes()
	if !slices.Equal(got, want) {
		t.Fatalf("UploadContentTypes() = %v", got)
	}
	got[0] = "text/html"
	_ = append(got[:1], "application/x-sh") // write into the shared capacity, if any
	if again := config.UploadContentTypes(); !slices.Equal(again, want) {
		t.Fatalf("allow-list mutated through the accessor: %v", again)
	}
	_, err := config.Load(testutil.Env(prodEnv, prodS3(map[string]string{"S3_UPLOAD_CONTENT_TYPES": "text/html"})))
	if err == nil || !strings.Contains(err.Error(), `"text/html" is not supported`) {
		t.Fatalf("mutating a copy widened validation: %v", err)
	}
	// Each loaded configuration owns its list.
	a, _ := config.Load(testutil.Env(prodEnv, prodS3(nil)))
	b, _ := config.Load(testutil.Env(prodEnv, prodS3(nil)))
	a.ObjectStore.S3.AllowedContentTypes[0] = "text/html"
	if b.ObjectStore.S3.AllowedContentTypes[0] != "video/mp4" {
		t.Fatal("loaded configurations share their content-type list")
	}
}

// TestObjectStoreRegionValidation pins F7: the region is validated the same
// way whether it was loaded or set programmatically, AWS_REGION remains the
// fallback, and an invalid inherited AWS_REGION is reported only once.
func TestObjectStoreRegionValidation(t *testing.T) {
	load := func(over map[string]string) *config.Config {
		t.Helper()
		cfg, err := config.Load(testutil.Env(prodEnv, prodS3(over)))
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}

	if got := load(nil).ObjectStore.S3.Region; got != "eu-central-1" {
		t.Fatalf("AWS_REGION fallback = %q", got)
	}
	if got := load(map[string]string{"S3_REGION": "eu-west-1"}).ObjectStore.S3.Region; got != "eu-west-1" {
		t.Fatalf("explicit region = %q", got)
	}

	for _, c := range []struct {
		name, region, wantErr string
	}{
		{"programmatic invalid region", "bogus", `S3_REGION "bogus" is not a valid region name`},
		{"programmatic region with path", "eu-central-1/x", `S3_REGION "eu-central-1/x" is not a valid region name`},
		{"programmatic empty region", "", "S3_REGION (or AWS_REGION) is required"},
		{"programmatic valid region", "us-east-1", ""},
		{"programmatic region equal to AWS_REGION", "eu-central-1", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg := load(nil)
			cfg.ObjectStore.S3.Region = c.region
			err := cfg.Validate()
			if c.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("error %v does not mention %q", err, c.wantErr)
			}
		})
	}

	// An invalid AWS_REGION inherited by S3 is reported once, by AWS_REGION.
	_, err := config.Load(testutil.Env(prodEnv, prodS3(map[string]string{"AWS_REGION": "Frankfurt"})))
	if err == nil || strings.Count(err.Error(), "not a valid region name") != 1 || !strings.Contains(err.Error(), `AWS_REGION "Frankfurt"`) {
		t.Fatalf("inherited invalid region: %v", err)
	}
	// An explicit invalid S3_REGION is reported even when AWS_REGION is valid.
	_, err = config.Load(testutil.Env(prodEnv, prodS3(map[string]string{"S3_REGION": "Frankfurt"})))
	if err == nil || !strings.Contains(err.Error(), `S3_REGION "Frankfurt"`) || strings.Contains(err.Error(), "AWS_REGION \"") {
		t.Fatalf("explicit invalid region: %v", err)
	}
}

// TestObjectStoreRequiresContentTypes pins F8: an S3 configuration must allow
// at least one content type, including when built programmatically.
func TestObjectStoreRequiresContentTypes(t *testing.T) {
	for name, types := range map[string][]string{"nil": nil, "empty": {}} {
		t.Run(name, func(t *testing.T) {
			cfg, err := config.Load(testutil.Env(prodEnv, prodS3(nil)))
			if err != nil {
				t.Fatal(err)
			}
			cfg.ObjectStore.S3.AllowedContentTypes = types
			if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "S3_UPLOAD_CONTENT_TYPES must allow at least one content type") {
				t.Fatalf("Validate accepted %s content types: %v", name, err)
			}
		})
	}
	// Loading never produces an empty list: blank input selects the default.
	cfg, err := config.Load(testutil.Env(prodEnv, prodS3(map[string]string{"S3_UPLOAD_CONTENT_TYPES": " , "})))
	if err != nil || len(cfg.ObjectStore.S3.AllowedContentTypes) != 3 {
		t.Fatalf("blank list: %v %+v", err, cfg)
	}
	// Driver none needs no content types.
	none, err := config.Load(testutil.Env(prodEnv))
	if err != nil || none.ObjectStore.S3.AllowedContentTypes != nil {
		t.Fatalf("driver none: %v", err)
	}
	if err := none.Validate(); err != nil {
		t.Fatalf("driver none with no content types: %v", err)
	}
}

func TestObjectStoreExpectedBucketOwner(t *testing.T) {
	cfg, err := config.Load(testutil.Env(prodEnv, prodS3(nil)))
	if err != nil || cfg.ObjectStore.S3.ExpectedBucketOwner != "099989192901" {
		t.Fatalf("production owner: %v %+v", err, cfg)
	}
	// Leading zeros are significant and preserved.
	cfg, err = config.Load(testutil.Env(prodEnv, prodS3(map[string]string{"S3_EXPECTED_BUCKET_OWNER": " 000000000001 "})))
	if err != nil || cfg.ObjectStore.S3.ExpectedBucketOwner != "000000000001" {
		t.Fatalf("trimmed owner: %v", err)
	}
	// Local (for example against an emulator) may omit it, or set it.
	for _, owner := range []string{"", "123456789012"} {
		cfg, err := config.Load(testutil.Env(localEnv, prodS3(map[string]string{"S3_EXPECTED_BUCKET_OWNER": owner, "S3_ENDPOINT_URL": "http://localhost:9000"})))
		if err != nil || cfg.ObjectStore.S3.ExpectedBucketOwner != owner {
			t.Fatalf("local owner %q: %v", owner, err)
		}
	}
	// Validation also applies to programmatic changes.
	cfg, _ = config.Load(testutil.Env(prodEnv, prodS3(nil)))
	cfg.ObjectStore.S3.ExpectedBucketOwner = ""
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "S3_EXPECTED_BUCKET_OWNER is required") {
		t.Fatalf("programmatic removal: %v", err)
	}
	for _, id := range []string{"123456789012", "000000000000"} {
		if !config.ValidAccountID(id) {
			t.Errorf("ValidAccountID(%q) = false", id)
		}
	}
	for _, id := range []string{"", "12345678901", "1234567890123", "12345678901a", " 123456789012", "123456789012\n"} {
		if config.ValidAccountID(id) {
			t.Errorf("ValidAccountID(%q) = true", id)
		}
	}
}

func TestObjectStorePendingUploadCap(t *testing.T) {
	cfg, err := config.Load(testutil.Env(prodEnv, prodS3(nil)))
	if err != nil || cfg.ObjectStore.S3.MaxPendingUploads != config.DefaultMaxPendingUploads {
		t.Fatalf("default: %v %+v", err, cfg)
	}
	for _, v := range []string{"1", "1000"} {
		if _, err := config.Load(testutil.Env(prodEnv, prodS3(map[string]string{"S3_MAX_PENDING_UPLOADS": v}))); err != nil {
			t.Errorf("%s rejected: %v", v, err)
		}
	}
}

func TestObjectStorePendingCleanupSettings(t *testing.T) {
	cfg, err := config.Load(testutil.Env(prodEnv, prodS3(nil)))
	if err != nil {
		t.Fatal(err)
	}
	s := cfg.ObjectStore.S3
	if s.PendingUploadGrace != 12*time.Hour || s.PendingCleanupInterval != 5*time.Minute || s.PendingCleanupBatchSize != 100 {
		t.Fatalf("defaults = %v %v %d", s.PendingUploadGrace, s.PendingCleanupInterval, s.PendingCleanupBatchSize)
	}
	cfg, err = config.Load(testutil.Env(prodEnv, prodS3(map[string]string{
		"S3_PENDING_UPLOAD_GRACE_SECONDS": "3600", "S3_UPLOAD_URL_TTL_SECONDS": "3600",
		"S3_PENDING_CLEANUP_INTERVAL_SECONDS": "60", "S3_PENDING_CLEANUP_BATCH_SIZE": "1000",
	})))
	if err != nil || cfg.ObjectStore.S3.PendingUploadGrace != time.Hour {
		t.Fatalf("bounds: %v", err)
	}
	if _, err := config.Load(testutil.Env(prodEnv, prodS3(map[string]string{"S3_PENDING_UPLOAD_GRACE_SECONDS": "604800"}))); err != nil {
		t.Fatalf("7 days: %v", err)
	}
	// Never shorter than the URL lifetime, also when set programmatically.
	cfg, _ = config.Load(testutil.Env(prodEnv, prodS3(map[string]string{"S3_UPLOAD_URL_TTL_SECONDS": "3600"})))
	cfg.ObjectStore.S3.PendingUploadGrace = 59 * time.Minute
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "must not be shorter than S3_UPLOAD_URL_TTL_SECONDS") {
		t.Fatalf("grace below TTL: %v", err)
	}
}
