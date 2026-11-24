package objectstore_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"media-api/internal/config"
	"media-api/internal/objectstore"
)

func policy(t *testing.T, types ...string) objectstore.Policy {
	t.Helper()
	if len(types) == 0 {
		types = config.UploadContentTypes()
	}
	p, err := objectstore.NewPolicy("uploads", "media", 2<<30, types, 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestNewPolicyValidation(t *testing.T) {
	all := config.UploadContentTypes()
	ok := func(prefix string, maxBytes int64, types []string, ttl time.Duration) error {
		_, err := objectstore.NewPolicy(prefix, "media", maxBytes, types, ttl)
		return err
	}
	for name, prefix := range map[string]string{"single": "uploads", "nested": "ingest/raw", "max depth": "a/b/c/d/e", "digits and marks": "up_loads-2"} {
		if err := ok(prefix, 2<<30, all, 15*time.Minute); err != nil {
			t.Errorf("valid prefix %s (%q): %v", name, prefix, err)
		}
	}
	bad := map[string]error{
		"empty prefix":        ok("", 2<<30, all, 15*time.Minute),
		"leading slash":       ok("/uploads", 2<<30, all, 15*time.Minute),
		"trailing slash":      ok("uploads/", 2<<30, all, 15*time.Minute),
		"double slash":        ok("up//loads", 2<<30, all, 15*time.Minute),
		"traversal":           ok("uploads/../media", 2<<30, all, 15*time.Minute),
		"dot segment":         ok("./uploads", 2<<30, all, 15*time.Minute),
		"uppercase":           ok("Uploads", 2<<30, all, 15*time.Minute),
		"wildcard":            ok("uploads*", 2<<30, all, 15*time.Minute),
		"space":               ok("up loads", 2<<30, all, 15*time.Minute),
		"encoded":             ok("uploads%2f", 2<<30, all, 15*time.Minute),
		"too deep":            ok("a/b/c/d/e/f", 2<<30, all, 15*time.Minute),
		"size zero":           ok("uploads", 0, all, 15*time.Minute),
		"size below 1 MiB":    ok("uploads", config.MinUploadMaxBytes-1, all, 15*time.Minute),
		"size above 5 GiB":    ok("uploads", config.MaxUploadMaxBytes+1, all, 15*time.Minute),
		"ttl too short":       ok("uploads", 2<<30, all, 59*time.Second),
		"ttl too long":        ok("uploads", 2<<30, all, time.Hour+time.Second),
		"no content types":    ok("uploads", 2<<30, nil, 15*time.Minute),
		"empty content types": ok("uploads", 2<<30, []string{}, 15*time.Minute),
		"unsupported type":    ok("uploads", 2<<30, []string{"text/html"}, 15*time.Minute),
		"uppercase type":      ok("uploads", 2<<30, []string{"VIDEO/MP4"}, 15*time.Minute),
		"type with params":    ok("uploads", 2<<30, []string{"video/mp4; codecs=avc1"}, 15*time.Minute),
		"duplicate type":      ok("uploads", 2<<30, []string{"video/mp4", "video/mp4"}, 15*time.Minute),
	}
	for name, err := range bad {
		if !errors.Is(err, objectstore.ErrInvalidPolicy) {
			t.Errorf("%s: err = %v, want ErrInvalidPolicy", name, err)
		}
	}
	if err := ok("uploads", config.MaxUploadMaxBytes, all, objectstore.MaxURLTTL); err != nil {
		t.Errorf("upper bounds rejected: %v", err)
	}
	if err := ok("uploads", config.MinUploadMaxBytes, []string{"video/webm"}, objectstore.MinURLTTL); err != nil {
		t.Errorf("lower bounds rejected: %v", err)
	}
}

func loadConfig(t *testing.T, over map[string]string) *config.Config {
	t.Helper()
	base := parityEnv("uploads", "media")
	cfg, err := config.Load(func(k string) (string, bool) {
		if v, ok := over[k]; ok {
			return v, true
		}
		return base(k)
	})
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestPolicyFromConfigAndImmutability(t *testing.T) {
	cfg := loadConfig(t, map[string]string{"S3_UPLOAD_MAX_BYTES": "1073741824", "S3_UPLOAD_CONTENT_TYPES": "video/mp4,video/webm"})
	p, err := objectstore.PolicyFromConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if p.Prefix() != "uploads" || p.MaxBytes() != 1<<30 || p.URLTTL() != 15*time.Minute ||
		!slices.Equal(p.ContentTypes(), []string{"video/mp4", "video/webm"}) {
		t.Fatalf("policy = %v %v %v %v", p.Prefix(), p.MaxBytes(), p.URLTTL(), p.ContentTypes())
	}
	// Neither the source slice nor the returned copy can change the policy.
	cfg.ObjectStore.S3.AllowedContentTypes[0] = "video/quicktime"
	got := p.ContentTypes()
	got[1] = "text/html"
	if !slices.Equal(p.ContentTypes(), []string{"video/mp4", "video/webm"}) || p.Allows("text/html") || p.Allows("video/quicktime") {
		t.Fatalf("policy content types were mutated: %v", p.ContentTypes())
	}
}

// TestPolicyFromConfigRequiresValidEnabledConfig pins that the production
// constructor only accepts a complete, valid configuration with uploads
// enabled, and takes the media prefix from that configuration.
func TestPolicyFromConfigRequiresValidEnabledConfig(t *testing.T) {
	if _, err := objectstore.PolicyFromConfig(nil); !errors.Is(err, objectstore.ErrInvalidPolicy) {
		t.Errorf("nil config: %v", err)
	}
	if _, err := objectstore.PolicyFromConfig(&config.Config{}); !errors.Is(err, objectstore.ErrInvalidPolicy) {
		t.Errorf("zero (unvalidated) config: %v", err)
	}
	disabled := loadConfig(t, nil)
	disabled.ObjectStore = config.ObjectStoreConfig{Driver: config.ObjectStoreNone}
	if _, err := objectstore.PolicyFromConfig(disabled); !errors.Is(err, objectstore.ErrUploadsDisabled) {
		t.Errorf("disabled uploads: %v", err)
	}
	// Changes made after loading are re-validated.
	for name, c := range map[string]struct {
		mutate  func(*config.Config)
		wantErr string
	}{
		"overlapping prefix":   {func(c *config.Config) { c.ObjectStore.S3.UploadPrefix = "media/raw" }, "S3_UPLOAD_PREFIX must not overlap"},
		"media prefix changed": {func(c *config.Config) { c.CloudFront.MediaPathPrefix = "uploads" }, "S3_UPLOAD_PREFIX must not overlap"},
		"no bucket":            {func(c *config.Config) { c.ObjectStore.S3.Bucket = "" }, "S3_BUCKET is required"},
		"no content types":     {func(c *config.Config) { c.ObjectStore.S3.AllowedContentTypes = nil }, "S3_UPLOAD_CONTENT_TYPES must allow"},
		"unknown driver":       {func(c *config.Config) { c.ObjectStore.Driver = "gcs" }, "OBJECT_STORE_DRIVER must be"},
		"owner dropped outside local": {func(c *config.Config) {
			c.App.Env = config.EnvDev
			c.ObjectStore.S3.ExpectedBucketOwner = ""
		}, "S3_EXPECTED_BUCKET_OWNER is required"},
	} {
		cfg := loadConfig(t, nil)
		c.mutate(cfg)
		if _, err := objectstore.PolicyFromConfig(cfg); err == nil || !strings.Contains(err.Error(), c.wantErr) {
			t.Errorf("%s: err = %v, want %q", name, err, c.wantErr)
		}
	}
	p, err := objectstore.PolicyFromConfig(loadConfig(t, nil))
	if err != nil || p.Prefix() != "uploads" {
		t.Fatalf("valid config: %v", err)
	}
}

func TestEveryConfiguredContentTypeHasAKey(t *testing.T) {
	p := policy(t)
	for _, ct := range config.UploadContentTypes() {
		key, err := p.SourceKey("vid-1", ct)
		if err != nil {
			t.Errorf("%s: %v", ct, err)
			continue
		}
		if _, got, err := p.ParseSourceKey(key); err != nil || got != ct {
			t.Errorf("%s: round trip gave %q %v", ct, got, err)
		}
	}
}

func TestSourceKey(t *testing.T) {
	p := policy(t)
	for _, c := range []struct{ id, ct, want string }{
		{"vid-alice-001", "video/mp4", "uploads/vid-alice-001/source.mp4"},
		{"A1", "video/quicktime", "uploads/A1/source.mov"},
		{"x_y-z", "video/webm", "uploads/x_y-z/source.webm"},
		{strings.Repeat("a", 64), "video/mp4", "uploads/" + strings.Repeat("a", 64) + "/source.mp4"},
	} {
		got, err := p.SourceKey(c.id, c.ct)
		if err != nil || got != c.want {
			t.Errorf("SourceKey(%q, %q) = %q, %v; want %q", c.id, c.ct, got, err, c.want)
		}
	}
	nested, _ := objectstore.NewPolicy("ingest/raw", "media", 2<<30, []string{"video/mp4"}, 15*time.Minute)
	if got, _ := nested.SourceKey("m1", "video/mp4"); got != "ingest/raw/m1/source.mp4" {
		t.Errorf("nested prefix key = %q", got)
	}
	// Deterministic: the same inputs always give the same key.
	a, _ := p.SourceKey("vid-1", "video/mp4")
	b, _ := p.SourceKey("vid-1", "video/mp4")
	if a != b {
		t.Fatal("SourceKey is not deterministic")
	}

	badIDs := []string{"", "../x", "..", ".", "a/b", "a\\b", "*", "a*", "a?b", "a b", "-leading", "_leading",
		"a.b", "%2e%2e", "é", strings.Repeat("a", 65), "a\x00b", "a#b"}
	for _, id := range badIDs {
		if _, err := p.SourceKey(id, "video/mp4"); !errors.Is(err, objectstore.ErrInvalidKey) {
			t.Errorf("SourceKey(%q): err = %v, want ErrInvalidKey", id, err)
		}
	}
	for _, ct := range []string{"", "text/html", "VIDEO/MP4", "video/mp4; codecs=x", "video/*"} {
		if _, err := p.SourceKey("vid-1", ct); !errors.Is(err, objectstore.ErrInvalidRequest) {
			t.Errorf("SourceKey content type %q: err = %v", ct, err)
		}
	}
	narrow := policy(t, "video/mp4")
	if _, err := narrow.SourceKey("vid-1", "video/webm"); !errors.Is(err, objectstore.ErrInvalidRequest) {
		t.Errorf("narrowed policy accepted video/webm: %v", err)
	}
	var zero objectstore.Policy
	if _, err := zero.SourceKey("vid-1", "video/mp4"); !errors.Is(err, objectstore.ErrInvalidPolicy) {
		t.Errorf("zero policy: %v", err)
	}
}

func TestParseSourceKey(t *testing.T) {
	p := policy(t)
	id, ct, err := p.ParseSourceKey("uploads/vid-1/source.webm")
	if err != nil || id != "vid-1" || ct != "video/webm" {
		t.Fatalf("parse = %q %q %v", id, ct, err)
	}
	// Narrowing the allow-list does not make existing keys unparseable.
	if _, ct, err := policy(t, "video/mp4").ParseSourceKey("uploads/vid-1/source.mov"); err != nil || ct != "video/quicktime" {
		t.Fatalf("narrowed parse = %q %v", ct, err)
	}
	for _, key := range []string{
		"", "/uploads/vid-1/source.mp4", "uploads/vid-1/source.mp4/", "uploads//vid-1/source.mp4",
		"media/vid-1/source.mp4",         // other prefix
		"uploadsx/vid-1/source.mp4",      // shares characters with the prefix
		"uploads/source.mp4",             // no media ID
		"uploads/vid-1",                  // no object name
		"uploads/vid-1/extra/source.mp4", // extra segment
		"uploads/../vid-1/source.mp4",    // traversal
		"uploads/vid-1/../vid-2/source.mp4",
		"uploads/a.b/source.mp4",       // invalid media ID
		"uploads/vid-1/src.mp4",        // wrong object name
		"uploads/vid-1/source",         // no extension
		"uploads/vid-1/source.MP4",     // extension case
		"uploads/vid-1/source.mkv",     // unsupported extension
		"uploads/vid-1/source.mp4.exe", // double extension
		"uploads/vid-1/source.mp4?x=1", // query
		"uploads/vid-1/source.mp4#x",   // fragment
		"uploads/vid-1/source.m p4",    // space
		"uploads/vid-1/source.mp4\x00", // control character
	} {
		if _, _, err := p.ParseSourceKey(key); !errors.Is(err, objectstore.ErrInvalidKey) {
			t.Errorf("ParseSourceKey(%q): err = %v, want ErrInvalidKey", key, err)
		}
	}
}

func TestCheckPut(t *testing.T) {
	p := policy(t)
	key, _ := p.SourceKey("vid-1", "video/mp4")
	good := []objectstore.PutRequest{
		{Key: key, ContentType: "video/mp4", ContentLength: 1},
		{Key: key, ContentType: "video/mp4", ContentLength: p.MaxBytes()},
	}
	for _, r := range good {
		if err := p.CheckPut(r); err != nil {
			t.Errorf("%+v: %v", r, err)
		}
	}
	bad := map[string]struct {
		req  objectstore.PutRequest
		want error
	}{
		"zero length":        {objectstore.PutRequest{Key: key, ContentType: "video/mp4", ContentLength: 0}, objectstore.ErrInvalidRequest},
		"negative length":    {objectstore.PutRequest{Key: key, ContentType: "video/mp4", ContentLength: -1}, objectstore.ErrInvalidRequest},
		"over limit":         {objectstore.PutRequest{Key: key, ContentType: "video/mp4", ContentLength: p.MaxBytes() + 1}, objectstore.ErrInvalidRequest},
		"type not allowed":   {objectstore.PutRequest{Key: key, ContentType: "text/html", ContentLength: 10}, objectstore.ErrInvalidRequest},
		"type differs":       {objectstore.PutRequest{Key: key, ContentType: "video/webm", ContentLength: 10}, objectstore.ErrInvalidRequest},
		"type with params":   {objectstore.PutRequest{Key: key, ContentType: "video/mp4;x=1", ContentLength: 10}, objectstore.ErrInvalidRequest},
		"arbitrary key":      {objectstore.PutRequest{Key: "uploads/anything.mp4", ContentType: "video/mp4", ContentLength: 10}, objectstore.ErrInvalidKey},
		"served media key":   {objectstore.PutRequest{Key: "media/vid-1/master.m3u8", ContentType: "video/mp4", ContentLength: 10}, objectstore.ErrInvalidKey},
		"empty key":          {objectstore.PutRequest{ContentType: "video/mp4", ContentLength: 10}, objectstore.ErrInvalidKey},
		"narrowed-away type": {objectstore.PutRequest{Key: "uploads/vid-1/source.mov", ContentType: "video/quicktime", ContentLength: 10}, nil},
	}
	narrow := policy(t, "video/mp4")
	for name, c := range bad {
		pol := p
		want := c.want
		if name == "narrowed-away type" {
			pol, want = narrow, objectstore.ErrInvalidRequest
		}
		if err := pol.CheckPut(c.req); !errors.Is(err, want) {
			t.Errorf("%s: err = %v, want %v", name, err, want)
		}
	}
}

func TestPresignedPutRedactsURL(t *testing.T) {
	const secretish = "X-Amz-Signature=deadbeefcafef00d"
	p := objectstore.PresignedPut{
		URL: "https://bucket.s3.eu-central-1.amazonaws.com/uploads/vid-1/source.mp4?" + secretish, Method: "PUT",
		Headers: map[string]string{"Content-Type": "video/mp4"}, ContentLength: 10, ExpiresAt: time.Unix(1_800_000_000, 0),
	}
	var buf strings.Builder
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("presigned", slog.Any("put", p))
	js, _ := json.Marshal(struct{ P objectstore.PresignedPut }{p})
	for name, out := range map[string]string{
		"%v": fmt.Sprintf("%v", p), "%+v": fmt.Sprintf("%+v", p), "%#v": fmt.Sprintf("%#v", p), "Sprint": fmt.Sprint(p),
		"pointer %v": fmt.Sprintf("%v", &p), "slog": buf.String(), "error wrap": fmt.Errorf("failed: %v", p).Error(),
		"json": string(js),
	} {
		if strings.Contains(out, secretish) || strings.Contains(out, "amazonaws.com") {
			t.Errorf("%s leaks the URL: %s", name, out)
		}
		if !strings.Contains(out, "[REDACTED]") {
			t.Errorf("%s has no redaction marker: %s", name, out)
		}
	}
}

func TestPolicyRejectsMediaPrefixOverlap(t *testing.T) {
	types := config.UploadContentTypes()
	for _, c := range []struct{ upload, media string }{
		{"media", "media"},           // equal
		{"media/uploads", "media"},   // upload under media
		{"content", "content/media"}, // media under upload
		{"a/b/c", "a/b"},             // deeper nesting
		{"a/b", "a/b/c/d/e"},         // media deeper under upload
	} {
		_, err := objectstore.NewPolicy(c.upload, c.media, 2<<30, types, 15*time.Minute)
		if !errors.Is(err, objectstore.ErrInvalidPolicy) || !strings.Contains(err.Error(), "overlap") {
			t.Errorf("upload %q / media %q: err = %v", c.upload, c.media, err)
		}
	}
	for _, c := range []struct{ upload, media string }{
		{"uploads", "media"}, {"media-uploads", "media"}, {"media", "media2"},
		{"content/uploads", "content/media"}, {"mediauploads", "media"},
	} {
		if _, err := objectstore.NewPolicy(c.upload, c.media, 2<<30, types, 15*time.Minute); err != nil {
			t.Errorf("upload %q / media %q rejected: %v", c.upload, c.media, err)
		}
	}
	for _, media := range []string{"", "/media", "media/", "Media", "me dia", "../media", "a/b/c/d/e/f"} {
		if _, err := objectstore.NewPolicy("uploads", media, 2<<30, types, 15*time.Minute); !errors.Is(err, objectstore.ErrInvalidPolicy) {
			t.Errorf("invalid media prefix %q accepted: %v", media, err)
		}
	}
	// PolicyFromConfig applies the same rule (configuration changed after
	// loading is re-validated).
	cfg := loadConfig(t, nil)
	cfg.ObjectStore.S3.UploadPrefix = "media/raw"
	if _, err := objectstore.PolicyFromConfig(cfg); !errors.Is(err, objectstore.ErrInvalidPolicy) {
		t.Errorf("PolicyFromConfig accepted an overlapping prefix: %v", err)
	}
}

// parityEnv is a minimal valid local configuration with S3 uploads.
func parityEnv(uploadPrefix, mediaPrefix string) func(string) (string, bool) {
	env := map[string]string{
		"APP_ENV": "local", "JWT_ISSUER": "https://idp.local/", "JWT_AUDIENCE": "media-api", "JWT_JWKS_FILE": "jwks.json",
		"CLOUDFRONT_DOMAIN": "d3afz8xjcbz2in.cloudfront.net", "CLOUDFRONT_PUBLIC_KEY_ID": "K2JCJMDEHXQW5F",
		"CLOUDFRONT_PRIVATE_KEY_PATH": "key.pem", "CLOUDFRONT_COOKIE_SECURE": "false",
		"CLOUDFRONT_MEDIA_PATH_PREFIX": mediaPrefix,
		"OBJECT_STORE_DRIVER":          "s3", "S3_BUCKET": "media-bucket", "S3_REGION": "eu-central-1",
		"S3_UPLOAD_PREFIX": uploadPrefix,
	}
	return func(k string) (string, bool) { v, ok := env[k]; return v, ok }
}

// TestPrefixValidationParityWithConfig proves that configuration and the
// upload policy accept and reject exactly the same prefixes (configuration
// additionally trims surrounding slashes before validating), and that a
// validated configuration always yields a valid policy.
func TestPrefixValidationParityWithConfig(t *testing.T) {
	uploads := []string{
		"uploads", "ingest/raw", "a/b/c/d/e", "up_loads-2", "0", strings.Repeat("a", 64),
		"/uploads/", "/uploads", "uploads/", // trimmed by configuration only
		"Uploads", "up loads", "uploads*", "uploads%2f", "up.loads", "uploads/../x", "./uploads", "up//loads",
		"a/b/c/d/e/f", strings.Repeat("a", 65), "-uploads", "_uploads", "uploads/-x", "é", "uploads\x00",
		"media", "media/raw", "content", // overlap with some media prefixes below
	}
	medias := []string{"media", "content/media", "m"}
	for _, media := range medias {
		for _, raw := range uploads {
			cfg, cfgErr := config.Load(parityEnv(raw, media))
			trimmed := strings.Trim(raw, "/")
			_, polErr := objectstore.NewPolicy(trimmed, media, 2<<30, config.UploadContentTypes(), 15*time.Minute)
			if (cfgErr == nil) != (polErr == nil) {
				t.Errorf("upload %q / media %q: config err = %v, policy err = %v", raw, media, cfgErr, polErr)
				continue
			}
			// Without normalization, the policy additionally refuses slashes
			// at either end.
			if _, err := objectstore.NewPolicy(raw, media, 2<<30, config.UploadContentTypes(), 15*time.Minute); (err == nil) != (cfgErr == nil && raw == trimmed) {
				t.Errorf("raw upload %q / media %q: policy err = %v", raw, media, err)
			}
			if cfgErr != nil {
				continue
			}
			p, err := objectstore.PolicyFromConfig(cfg)
			if err != nil || p.Prefix() != cfg.ObjectStore.S3.UploadPrefix {
				t.Errorf("validated config %q/%q produced no policy: %v", raw, media, err)
			}
		}
	}
	// The media prefix itself follows the same shared rule.
	for _, media := range []string{"Media", "me dia", "a/b/c/d/e/f", "media/../x"} {
		_, cfgErr := config.Load(parityEnv("uploads", media))
		_, polErr := objectstore.NewPolicy("uploads", media, 2<<30, config.UploadContentTypes(), 15*time.Minute)
		if cfgErr == nil || polErr == nil {
			t.Errorf("media prefix %q: config err = %v, policy err = %v", media, cfgErr, polErr)
		}
	}
}
