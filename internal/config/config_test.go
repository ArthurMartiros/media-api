package config_test

import (
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"media-api/internal/config"
	"media-api/internal/testutil"
)

// prodEnv is a complete, valid non-local configuration.
var prodEnv = map[string]string{
	"APP_ENV":                     "production",
	"APP_STORAGE_DRIVER":          "memory",
	"APP_DATA_FILE":               "/etc/media-api/data.json",
	"APP_ALLOWED_ORIGINS":         "https://app.example.com, https://admin.example.com",
	"JWT_ISSUER":                  "https://idp.example.com/",
	"JWT_AUDIENCE":                "media-api",
	"JWT_JWKS_URL":                "https://idp.example.com/.well-known/jwks.json",
	"CLOUDFRONT_DOMAIN":           "media.example.com",
	"CLOUDFRONT_PUBLIC_KEY_ID":    "K2JCJMDEHXQW5F",
	"CLOUDFRONT_PRIVATE_KEY_PATH": "/run/secrets/cloudfront_private_key",
	"CLOUDFRONT_COOKIE_DOMAIN":    "example.com",
}

var localEnv = map[string]string{
	"APP_ENV":                     "local",
	"JWT_ISSUER":                  "https://dev-idp.local/",
	"JWT_AUDIENCE":                "media-api",
	"JWT_JWKS_FILE":               ".local/jwks.json",
	"CLOUDFRONT_DOMAIN":           "d3afz8xjcbz2in.cloudfront.net",
	"CLOUDFRONT_PUBLIC_KEY_ID":    "K2JCJMDEHXQW5F",
	"CLOUDFRONT_PRIVATE_KEY_PATH": ".local/cloudfront-dev-private.pem",
	"CLOUDFRONT_COOKIE_SECURE":    "false",
	"APP_ALLOWED_ORIGINS":         "http://localhost:3000",
}

func TestLoadValidProduction(t *testing.T) {
	cfg, err := config.Load(testutil.Env(prodEnv))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.IsLocal() || cfg.App.Port != 8080 || cfg.App.LogLevel != slog.LevelInfo {
		t.Fatalf("unexpected app config: %+v", cfg.App)
	}
	cf := cfg.CloudFront
	if cf.HashAlgorithm != "SHA256" || cf.PolicyTTL != 5*time.Minute || cf.CookiePath != "/media/{mediaID}/" ||
		!cf.CookieSecure || !cf.CookieHTTPOnly || cf.CookieSameSite != http.SameSiteLaxMode || cf.PrivateKeySource != "file" {
		t.Fatalf("unexpected cloudfront defaults: %+v", cf)
	}
	if len(cfg.App.AllowedOrigins) != 2 || cfg.JWT.AllowedAlgorithms[0] != "RS256" || !cfg.JWT.RequireKID ||
		cfg.JWT.AudienceClaim != config.JWTAudienceClaimAud {
		t.Fatalf("unexpected parsing: %+v %+v", cfg.App.AllowedOrigins, cfg.JWT)
	}
}

func TestLoadAudienceClaim(t *testing.T) {
	for value, want := range map[string]string{
		"":            config.JWTAudienceClaimAud, // empty means the default
		"aud":         config.JWTAudienceClaimAud,
		" client_id ": config.JWTAudienceClaimClientID,
		"client_id":   config.JWTAudienceClaimClientID,
	} {
		cfg, err := config.Load(testutil.Env(prodEnv, map[string]string{"JWT_AUDIENCE_CLAIM": value}))
		if err != nil {
			t.Fatalf("%q: %v", value, err)
		}
		if cfg.JWT.AudienceClaim != want {
			t.Fatalf("%q: AudienceClaim = %q, want %q", value, cfg.JWT.AudienceClaim, want)
		}
	}
}

func TestLoadValidLocal(t *testing.T) {
	cfg, err := config.Load(testutil.Env(localEnv))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.IsLocal() || cfg.CloudFront.CookieSecure {
		t.Fatal("local config not applied")
	}
}

func TestLoadParsesOptionalValues(t *testing.T) {
	cfg, err := config.Load(testutil.Env(prodEnv, map[string]string{
		"APP_PORT":                       "9090",
		"APP_LOG_LEVEL":                  "debug",
		"APP_TRUSTED_PROXIES":            "10.20.0.0/16, 10.0.0.1",
		"JWT_ALLOWED_ALGORITHMS":         "RS256,ES256",
		"CLOUDFRONT_HASH_ALGORITHM":      "sha1",
		"CLOUDFRONT_COOKIE_SAME_SITE":    "Strict",
		"CLOUDFRONT_COOKIE_PATH":         "/",
		"CLOUDFRONT_POLICY_TTL_SECONDS":  "900",
		"CLOUDFRONT_PRIVATE_KEY_SOURCE":  "secretsmanager",
		"AWS_REGION":                     "eu-central-1",
		"AWS_SECRET_NAME":                "media-ops-platform/dev/cloudfront-signing-key",
		"RATE_LIMIT_IP_PER_SECOND":       "2.5",
		"RATE_LIMIT_PLAYBACK_PER_MINUTE": "5",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.App.Port != 9090 || cfg.App.LogLevel != slog.LevelDebug || len(cfg.App.TrustedProxies) != 2 {
		t.Fatalf("app: %+v", cfg.App)
	}
	if cfg.App.TrustedProxies[1].String() != "10.0.0.1/32" {
		t.Fatalf("single IP not converted to /32: %v", cfg.App.TrustedProxies[1])
	}
	if cfg.CloudFront.HashAlgorithm != "SHA1" || cfg.CloudFront.CookieSameSite != http.SameSiteStrictMode || cfg.CloudFront.PolicyTTL != 15*time.Minute {
		t.Fatalf("cloudfront: %+v", cfg.CloudFront)
	}
	if cfg.RateLimit.IPPerSecond != 2.5 || cfg.RateLimit.PlaybackPerMinute != 5 {
		t.Fatalf("rate: %+v", cfg.RateLimit)
	}
}

func TestLoadRejectsInvalidConfiguration(t *testing.T) {
	cases := []struct {
		name    string
		base    map[string]string
		over    map[string]string
		wantErr string
	}{
		{"missing APP_ENV", prodEnv, map[string]string{"APP_ENV": ""}, "APP_ENV is required"},
		{"bad APP_ENV", prodEnv, map[string]string{"APP_ENV": "prod"}, "APP_ENV"},
		{"bad port", prodEnv, map[string]string{"APP_PORT": "70000"}, "APP_PORT"},
		{"non-integer port", prodEnv, map[string]string{"APP_PORT": "abc"}, "APP_PORT must be an integer"},
		{"bad log level", prodEnv, map[string]string{"APP_LOG_LEVEL": "loud"}, "APP_LOG_LEVEL"},
		{"wildcard origin", prodEnv, map[string]string{"APP_ALLOWED_ORIGINS": "*"}, "wildcard"},
		{"subdomain wildcard origin", prodEnv, map[string]string{"APP_ALLOWED_ORIGINS": "https://*.example.com"}, "wildcard"},
		{"http origin in prod", prodEnv, map[string]string{"APP_ALLOWED_ORIGINS": "http://app.example.com"}, "https"},
		{"origin with path", prodEnv, map[string]string{"APP_ALLOWED_ORIGINS": "https://app.example.com/path"}, "not a valid origin"},
		{"bad proxy", prodEnv, map[string]string{"APP_TRUSTED_PROXIES": "nope"}, "APP_TRUSTED_PROXIES"},
		{"sample data in prod", prodEnv, map[string]string{"APP_DATA_FILE": ""}, "APP_DATA_FILE"},
		{"missing issuer", prodEnv, map[string]string{"JWT_ISSUER": ""}, "JWT_ISSUER"},
		{"missing audience", prodEnv, map[string]string{"JWT_AUDIENCE": ""}, "JWT_AUDIENCE"},
		{"missing JWKS", prodEnv, map[string]string{"JWT_JWKS_URL": ""}, "JWT_JWKS_URL is required"},
		{"http JWKS in prod", prodEnv, map[string]string{"JWT_JWKS_URL": "http://idp.example.com/jwks"}, "https"},
		{"http non-loopback JWKS locally", localEnv, map[string]string{"JWT_JWKS_FILE": "", "JWT_JWKS_URL": "http://idp.example.com/jwks"}, "https"},
		{"dev JWKS file in prod", prodEnv, map[string]string{"JWT_JWKS_URL": "", "JWT_JWKS_FILE": "/tmp/jwks.json"}, "development-only"},
		{"dev JWKS file in dev env", prodEnv, map[string]string{"APP_ENV": "dev", "JWT_JWKS_URL": "", "JWT_JWKS_FILE": "/tmp/jwks.json"}, "development-only"},
		{"both JWKS sources", localEnv, map[string]string{"JWT_JWKS_URL": "https://idp/jwks"}, "only one"},
		{"HS256 allowed", prodEnv, map[string]string{"JWT_ALLOWED_ALGORITHMS": "HS256"}, "HS256"},
		{"none allowed", prodEnv, map[string]string{"JWT_ALLOWED_ALGORITHMS": "RS256,none"}, "none"},
		{"huge leeway", prodEnv, map[string]string{"JWT_LEEWAY_SECONDS": "3600"}, "JWT_LEEWAY_SECONDS"},
		{"bad bool", prodEnv, map[string]string{"JWT_REQUIRE_KID": "maybe"}, "JWT_REQUIRE_KID"},
		{"unsupported audience claim", prodEnv, map[string]string{"JWT_AUDIENCE_CLAIM": "azp"}, "JWT_AUDIENCE_CLAIM"},
		{"audience claim case", prodEnv, map[string]string{"JWT_AUDIENCE_CLAIM": "CLIENT_ID"}, "JWT_AUDIENCE_CLAIM"},
		{"audience claim spelling", prodEnv, map[string]string{"JWT_AUDIENCE_CLAIM": "client-id"}, "JWT_AUDIENCE_CLAIM"},
		{"client_id mode without audience", prodEnv, map[string]string{"JWT_AUDIENCE_CLAIM": "client_id", "JWT_AUDIENCE": ""}, "JWT_AUDIENCE is required"},
		{"domain with scheme", prodEnv, map[string]string{"CLOUDFRONT_DOMAIN": "https://media.example.com"}, "CLOUDFRONT_DOMAIN"},
		{"missing key id", prodEnv, map[string]string{"CLOUDFRONT_PUBLIC_KEY_ID": ""}, "CLOUDFRONT_PUBLIC_KEY_ID is required"},
		{"key group id instead of key id", prodEnv, map[string]string{"CLOUDFRONT_PUBLIC_KEY_ID": "0e7a6b7c-1d2e-4f3a-9b8c-7d6e5f4a3b2c"}, "key group ID"},
		{"lowercase key id", prodEnv, map[string]string{"CLOUDFRONT_PUBLIC_KEY_ID": "k2jcjmdehxqw5f"}, "uppercase"},
		{"missing key path", prodEnv, map[string]string{"CLOUDFRONT_PRIVATE_KEY_PATH": ""}, "CLOUDFRONT_PRIVATE_KEY_PATH"},
		{"secrets manager without secret", prodEnv, map[string]string{"CLOUDFRONT_PRIVATE_KEY_SOURCE": "secretsmanager"}, "AWS_SECRET_NAME"},
		{"secrets manager without region", prodEnv, map[string]string{"CLOUDFRONT_PRIVATE_KEY_SOURCE": "secretsmanager", "AWS_SECRET_NAME": "x"}, "AWS_REGION is required"},
		{"bad key source", prodEnv, map[string]string{"CLOUDFRONT_PRIVATE_KEY_SOURCE": "vault"}, "CLOUDFRONT_PRIVATE_KEY_SOURCE"},
		{"bad region", prodEnv, map[string]string{"AWS_REGION": "europe"}, "AWS_REGION"},
		{"bad prefix", prodEnv, map[string]string{"CLOUDFRONT_MEDIA_PATH_PREFIX": "Media/*"}, "CLOUDFRONT_MEDIA_PATH_PREFIX"},
		{"bad hash", prodEnv, map[string]string{"CLOUDFRONT_HASH_ALGORITHM": "MD5"}, "CLOUDFRONT_HASH_ALGORITHM"},
		{"cookie domain cloudfront.net", prodEnv, map[string]string{"CLOUDFRONT_DOMAIN": "d3afz8xjcbz2in.cloudfront.net", "CLOUDFRONT_COOKIE_DOMAIN": "cloudfront.net"}, "public suffix"},
		{"cookie domain mismatch", prodEnv, map[string]string{"CLOUDFRONT_DOMAIN": "d3afz8xjcbz2in.cloudfront.net", "CLOUDFRONT_COOKIE_DOMAIN": "example.com"}, "not within cookie domain"},
		{"cookie path not covering media", prodEnv, map[string]string{"CLOUDFRONT_COOKIE_PATH": "/videos/"}, "does not cover"},
		{"cookie path two placeholders", prodEnv, map[string]string{"CLOUDFRONT_COOKIE_PATH": "/media/{mediaID}/{mediaID}/"}, "placeholder"},
		{"cookie path invalid chars", prodEnv, map[string]string{"CLOUDFRONT_COOKIE_PATH": "/media; Domain=evil"}, "URL-safe"},
		{"insecure cookie in prod", prodEnv, map[string]string{"CLOUDFRONT_COOKIE_SECURE": "false"}, "CLOUDFRONT_COOKIE_SECURE"},
		{"non-httponly cookie in prod", prodEnv, map[string]string{"CLOUDFRONT_COOKIE_HTTP_ONLY": "false"}, "CLOUDFRONT_COOKIE_HTTP_ONLY"},
		{"samesite none insecure", localEnv, map[string]string{"CLOUDFRONT_COOKIE_SAME_SITE": "None"}, "requires CLOUDFRONT_COOKIE_SECURE"},
		{"bad samesite", prodEnv, map[string]string{"CLOUDFRONT_COOKIE_SAME_SITE": "sometimes"}, "CLOUDFRONT_COOKIE_SAME_SITE"},
		{"ttl too short", prodEnv, map[string]string{"CLOUDFRONT_POLICY_TTL_SECONDS": "10"}, "CLOUDFRONT_POLICY_TTL_SECONDS"},
		{"ttl too long", prodEnv, map[string]string{"CLOUDFRONT_POLICY_TTL_SECONDS": "604800"}, "CLOUDFRONT_POLICY_TTL_SECONDS"},
		{"zero rate", prodEnv, map[string]string{"RATE_LIMIT_PLAYBACK_PER_MINUTE": "0"}, "RATE_LIMIT_PLAYBACK"},
		{"bad float", prodEnv, map[string]string{"RATE_LIMIT_IP_PER_SECOND": "fast"}, "RATE_LIMIT_IP_PER_SECOND must be a number"},
		{"body limit", prodEnv, map[string]string{"APP_MAX_BODY_BYTES": "10"}, "APP_MAX_BODY_BYTES"},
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
		})
	}
}

func TestErrorsDoNotLeakValues(t *testing.T) {
	_, err := config.Load(testutil.Env(prodEnv, map[string]string{"APP_PORT": "s3cr3t-value", "JWT_REQUIRE_KID": "another-s3cr3t"}))
	if err == nil || strings.Contains(err.Error(), "s3cr3t") {
		t.Fatalf("error leaks raw values: %v", err)
	}
}

func TestLocalAllowsLoopbackHTTPJWKS(t *testing.T) {
	for _, u := range []string{"http://localhost:8081/jwks.json", "http://127.0.0.1:9000/jwks", "http://host.docker.internal:8081/jwks"} {
		if _, err := config.Load(testutil.Env(localEnv, map[string]string{"JWT_JWKS_FILE": "", "JWT_JWKS_URL": u})); err != nil {
			t.Errorf("%s: %v", u, err)
		}
	}
}
