// Package config loads and validates application configuration from
// environment variables.
//
// Validation is strict and fail-safe: any invalid or missing value aborts
// startup. Non-local environments enforce production-grade settings (HTTPS
// JWKS, Secure/HttpOnly cookies, HTTPS CORS origins, no dev JWKS file).
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Environment identifies the deployment environment.
type Environment string

// Supported environments. Only EnvLocal relaxes security constraints.
const (
	EnvLocal      Environment = "local"
	EnvDev        Environment = "dev"
	EnvStaging    Environment = "staging"
	EnvProduction Environment = "production"
)

// Private key sources.
const (
	KeySourceFile           = "file"
	KeySourceSecretsManager = "secretsmanager"
)

// MediaIDPlaceholder may appear in CLOUDFRONT_COOKIE_PATH and is replaced
// with the requested media ID when cookies are issued.
const MediaIDPlaceholder = "{mediaID}"

// Config is the fully validated application configuration.
type Config struct {
	App        AppConfig
	JWT        JWTConfig
	CloudFront CloudFrontConfig
	AWS        AWSConfig
	RateLimit  RateLimitConfig
	Storage    StorageConfig
	// ObjectStore configures media uploads (disabled by default). It is
	// separate from Storage, which configures the metadata repository.
	ObjectStore ObjectStoreConfig
}

// AppConfig holds HTTP server and general settings.
type AppConfig struct {
	Env               Environment
	Port              int
	LogLevel          slog.Level
	AllowedOrigins    []string
	TrustedProxies    []netip.Prefix
	DataFile          string
	MaxBodyBytes      int64
	RequestTimeout    time.Duration
	ReadHeaderTimeout time.Duration
	ShutdownTimeout   time.Duration
}

// Supported JWT_AUDIENCE_CLAIM values.
const (
	JWTAudienceClaimAud      = "aud"
	JWTAudienceClaimClientID = "client_id"
)

// JWTConfig holds access-token verification settings.
type JWTConfig struct {
	Issuer   string
	Audience string
	// AudienceClaim is the claim compared with Audience: "aud" (default)
	// or "client_id" (Amazon Cognito access tokens, which also require
	// token_use "access").
	AudienceClaim       string
	JWKSURL             string
	JWKSFile            string // local development only
	AllowedAlgorithms   []string
	Leeway              time.Duration
	JWKSRefreshInterval time.Duration
	RequireKID          bool
}

// CloudFrontConfig holds signed-cookie settings.
type CloudFrontConfig struct {
	Domain           string
	PublicKeyID      string
	PrivateKeySource string
	PrivateKeyPath   string
	MediaPathPrefix  string
	HashAlgorithm    string
	CookieDomain     string
	CookiePath       string
	CookieSecure     bool
	CookieHTTPOnly   bool
	CookieSameSite   http.SameSite
	PolicyTTL        time.Duration
}

// AWSConfig holds AWS integration settings.
type AWSConfig struct {
	Region     string
	SecretName string
}

// RateLimitConfig holds rate-limiting settings.
type RateLimitConfig struct {
	PlaybackPerMinute int
	PlaybackBurst     int
	IPPerSecond       float64
	IPBurst           int
}

// IsLocal reports whether the application runs in local development mode.
func (c *Config) IsLocal() bool { return c.App.Env == EnvLocal }

// LookupFunc matches os.LookupEnv.
type LookupFunc func(key string) (string, bool)

// LoadFromEnv loads configuration from the process environment.
func LoadFromEnv() (*Config, error) { return Load(os.LookupEnv) }

// Load parses and validates configuration using lookup. All problems are
// reported together so operators can fix them in one pass.
func Load(lookup LookupFunc) (*Config, error) {
	p := &parser{lookup: lookup}
	cfg := &Config{}

	cfg.App.Env = Environment(strings.ToLower(p.str("APP_ENV", "")))
	cfg.App.Port = p.integer("APP_PORT", 8080)
	cfg.App.LogLevel = p.logLevel("APP_LOG_LEVEL", slog.LevelInfo)
	cfg.App.AllowedOrigins = p.list("APP_ALLOWED_ORIGINS")
	cfg.App.TrustedProxies = p.prefixes("APP_TRUSTED_PROXIES")
	cfg.App.DataFile = p.str("APP_DATA_FILE", "")
	cfg.App.MaxBodyBytes = int64(p.integer("APP_MAX_BODY_BYTES", 16<<10))
	cfg.App.RequestTimeout = p.seconds("APP_REQUEST_TIMEOUT_SECONDS", 15)
	cfg.App.ReadHeaderTimeout = p.seconds("APP_READ_HEADER_TIMEOUT_SECONDS", 5)
	cfg.App.ShutdownTimeout = p.seconds("APP_SHUTDOWN_TIMEOUT_SECONDS", 20)

	cfg.JWT.Issuer = p.str("JWT_ISSUER", "")
	cfg.JWT.Audience = p.str("JWT_AUDIENCE", "")
	cfg.JWT.AudienceClaim = p.str("JWT_AUDIENCE_CLAIM", JWTAudienceClaimAud)
	cfg.JWT.JWKSURL = p.str("JWT_JWKS_URL", "")
	cfg.JWT.JWKSFile = p.str("JWT_JWKS_FILE", "")
	cfg.JWT.AllowedAlgorithms = p.list("JWT_ALLOWED_ALGORITHMS")
	if len(cfg.JWT.AllowedAlgorithms) == 0 {
		cfg.JWT.AllowedAlgorithms = []string{"RS256"}
	}
	cfg.JWT.Leeway = p.seconds("JWT_LEEWAY_SECONDS", 30)
	cfg.JWT.JWKSRefreshInterval = p.seconds("JWT_JWKS_REFRESH_INTERVAL_SECONDS", 3600)
	cfg.JWT.RequireKID = p.boolean("JWT_REQUIRE_KID", true)

	cfg.CloudFront.Domain = strings.ToLower(p.str("CLOUDFRONT_DOMAIN", ""))
	cfg.CloudFront.PublicKeyID = p.str("CLOUDFRONT_PUBLIC_KEY_ID", "")
	cfg.CloudFront.PrivateKeySource = strings.ToLower(p.str("CLOUDFRONT_PRIVATE_KEY_SOURCE", KeySourceFile))
	cfg.CloudFront.PrivateKeyPath = p.str("CLOUDFRONT_PRIVATE_KEY_PATH", "")
	cfg.CloudFront.MediaPathPrefix = strings.Trim(p.str("CLOUDFRONT_MEDIA_PATH_PREFIX", "media"), "/")
	cfg.CloudFront.HashAlgorithm = strings.ToUpper(p.str("CLOUDFRONT_HASH_ALGORITHM", "SHA256"))
	cfg.CloudFront.CookieDomain = strings.TrimPrefix(strings.ToLower(p.str("CLOUDFRONT_COOKIE_DOMAIN", "")), ".")
	cfg.CloudFront.CookiePath = p.str("CLOUDFRONT_COOKIE_PATH", "/"+cfg.CloudFront.MediaPathPrefix+"/"+MediaIDPlaceholder+"/")
	cfg.CloudFront.CookieSecure = p.boolean("CLOUDFRONT_COOKIE_SECURE", true)
	cfg.CloudFront.CookieHTTPOnly = p.boolean("CLOUDFRONT_COOKIE_HTTP_ONLY", true)
	cfg.CloudFront.CookieSameSite = p.sameSite("CLOUDFRONT_COOKIE_SAME_SITE", http.SameSiteLaxMode)
	cfg.CloudFront.PolicyTTL = p.seconds("CLOUDFRONT_POLICY_TTL_SECONDS", 300)

	cfg.AWS.Region = p.str("AWS_REGION", "")
	cfg.AWS.SecretName = p.str("AWS_SECRET_NAME", "")

	cfg.RateLimit.PlaybackPerMinute = p.integer("RATE_LIMIT_PLAYBACK_PER_MINUTE", 30)
	cfg.RateLimit.PlaybackBurst = p.integer("RATE_LIMIT_PLAYBACK_BURST", 10)
	cfg.RateLimit.IPPerSecond = p.float("RATE_LIMIT_IP_PER_SECOND", 20)
	cfg.RateLimit.IPBurst = p.integer("RATE_LIMIT_IP_BURST", 40)

	cfg.Storage = parseStorage(p, cfg.App.Env)
	cfg.ObjectStore = parseObjectStore(p, cfg.AWS.Region)

	if err := errors.Join(append(p.errs, cfg.Validate())...); err != nil {
		return nil, err
	}
	return cfg, nil
}

var (
	publicKeyIDPattern = regexp.MustCompile(`^[A-Z0-9]{8,64}$`)
	uuidPattern        = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	hostnamePattern    = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$`)
	prefixPattern      = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}(/[a-z0-9][a-z0-9_-]{0,63}){0,4}$`)
	cookiePathPattern  = regexp.MustCompile(`^/[A-Za-z0-9/_{}.-]*$`)
	regionPattern      = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]$`)
)

// allowedJWTAlgorithms lists the asymmetric algorithms suitable for JWKS
// verification. Symmetric (HS*) algorithms and "none" are never accepted:
// they would enable algorithm-confusion attacks against public JWKS keys.
var allowedJWTAlgorithms = []string{"RS256", "RS384", "RS512", "PS256", "PS384", "PS512", "ES256", "ES384", "ES512", "EdDSA"}

// Validate checks semantic constraints. It is called by Load and may be
// called again after programmatic changes in tests.
func (c *Config) Validate() error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	local := c.App.Env == EnvLocal

	switch c.App.Env {
	case EnvLocal, EnvDev, EnvStaging, EnvProduction:
	case "":
		add("APP_ENV is required (local, dev, staging, production)")
	default:
		add("APP_ENV %q is invalid (local, dev, staging, production)", c.App.Env)
	}
	if c.App.Port < 1 || c.App.Port > 65535 {
		add("APP_PORT must be between 1 and 65535")
	}
	for _, o := range c.App.AllowedOrigins {
		if err := validateOrigin(o, local); err != nil {
			add("APP_ALLOWED_ORIGINS: %w", err)
		}
	}
	if c.App.MaxBodyBytes < 1024 || c.App.MaxBodyBytes > 1<<20 {
		add("APP_MAX_BODY_BYTES must be between 1024 and 1048576")
	}
	checkRange(&errs, "APP_REQUEST_TIMEOUT_SECONDS", c.App.RequestTimeout, time.Second, 2*time.Minute)
	checkRange(&errs, "APP_READ_HEADER_TIMEOUT_SECONDS", c.App.ReadHeaderTimeout, time.Second, time.Minute)
	checkRange(&errs, "APP_SHUTDOWN_TIMEOUT_SECONDS", c.App.ShutdownTimeout, time.Second, 5*time.Minute)
	validateStorage(c.Storage, c.App.Env, c.App.DataFile, add, &errs)

	// JWT
	if c.JWT.Issuer == "" {
		add("JWT_ISSUER is required")
	}
	if c.JWT.Audience == "" {
		add("JWT_AUDIENCE is required")
	}
	switch c.JWT.AudienceClaim {
	case JWTAudienceClaimAud, JWTAudienceClaimClientID:
	default:
		add("JWT_AUDIENCE_CLAIM must be %q or %q", JWTAudienceClaimAud, JWTAudienceClaimClientID)
	}
	switch {
	case c.JWT.JWKSURL != "" && c.JWT.JWKSFile != "":
		add("set only one of JWT_JWKS_URL or JWT_JWKS_FILE")
	case c.JWT.JWKSFile != "" && !local:
		add("JWT_JWKS_FILE is a development-only option and is rejected when APP_ENV is not local")
	case c.JWT.JWKSURL == "" && c.JWT.JWKSFile == "":
		add("JWT_JWKS_URL is required")
	case c.JWT.JWKSURL != "":
		if err := validateJWKSURL(c.JWT.JWKSURL, local); err != nil {
			add("JWT_JWKS_URL: %w", err)
		}
	}
	for _, alg := range c.JWT.AllowedAlgorithms {
		if !slices.Contains(allowedJWTAlgorithms, alg) {
			add("JWT_ALLOWED_ALGORITHMS: %q is not allowed (allowed: %s)", alg, strings.Join(allowedJWTAlgorithms, ", "))
		}
	}
	checkRange(&errs, "JWT_LEEWAY_SECONDS", c.JWT.Leeway, 0, 2*time.Minute)
	checkRange(&errs, "JWT_JWKS_REFRESH_INTERVAL_SECONDS", c.JWT.JWKSRefreshInterval, time.Minute, 24*time.Hour)

	// CloudFront
	cf := c.CloudFront
	if !hostnamePattern.MatchString(cf.Domain) {
		add("CLOUDFRONT_DOMAIN must be a bare hostname such as d111111abcdef8.cloudfront.net (no scheme or path)")
	}
	switch {
	case cf.PublicKeyID == "":
		add("CLOUDFRONT_PUBLIC_KEY_ID is required")
	case uuidPattern.MatchString(cf.PublicKeyID):
		add("CLOUDFRONT_PUBLIC_KEY_ID looks like a key group ID; use the CloudFront public key ID (e.g. K2JCJMDEHXQW5F)")
	case !publicKeyIDPattern.MatchString(cf.PublicKeyID):
		add("CLOUDFRONT_PUBLIC_KEY_ID must be an uppercase alphanumeric CloudFront public key ID")
	}
	switch cf.PrivateKeySource {
	case KeySourceFile:
		if cf.PrivateKeyPath == "" {
			add("CLOUDFRONT_PRIVATE_KEY_PATH is required when CLOUDFRONT_PRIVATE_KEY_SOURCE=file")
		}
	case KeySourceSecretsManager:
		if c.AWS.SecretName == "" {
			add("AWS_SECRET_NAME is required when CLOUDFRONT_PRIVATE_KEY_SOURCE=secretsmanager")
		}
		if c.AWS.Region == "" {
			add("AWS_REGION is required when CLOUDFRONT_PRIVATE_KEY_SOURCE=secretsmanager")
		}
	default:
		add("CLOUDFRONT_PRIVATE_KEY_SOURCE must be %q or %q", KeySourceFile, KeySourceSecretsManager)
	}
	if !prefixPattern.MatchString(cf.MediaPathPrefix) {
		add("CLOUDFRONT_MEDIA_PATH_PREFIX must be lowercase path segments such as \"media\"")
	}
	if cf.HashAlgorithm != "SHA1" && cf.HashAlgorithm != "SHA256" {
		add("CLOUDFRONT_HASH_ALGORITHM must be SHA1 or SHA256")
	}
	if err := validateCookieDomain(cf.CookieDomain, cf.Domain); err != nil {
		add("CLOUDFRONT_COOKIE_DOMAIN: %w", err)
	}
	if err := validateCookiePath(cf.CookiePath, cf.MediaPathPrefix); err != nil {
		add("CLOUDFRONT_COOKIE_PATH: %w", err)
	}
	if !local && !cf.CookieSecure {
		add("CLOUDFRONT_COOKIE_SECURE must be true outside local development")
	}
	if !local && !cf.CookieHTTPOnly {
		add("CLOUDFRONT_COOKIE_HTTP_ONLY must be true outside local development")
	}
	if cf.CookieSameSite == http.SameSiteNoneMode && !cf.CookieSecure {
		add("CLOUDFRONT_COOKIE_SAME_SITE=None requires CLOUDFRONT_COOKIE_SECURE=true")
	}
	checkRange(&errs, "CLOUDFRONT_POLICY_TTL_SECONDS", cf.PolicyTTL, time.Minute, 12*time.Hour)

	if c.AWS.Region != "" && !regionPattern.MatchString(c.AWS.Region) {
		add("AWS_REGION %q is not a valid region name", c.AWS.Region)
	}

	validateObjectStore(c.ObjectStore, c.App.Env, c.Storage.Driver, cf.MediaPathPrefix, c.AWS.Region, add, &errs)

	if c.RateLimit.PlaybackPerMinute < 1 || c.RateLimit.PlaybackBurst < 1 {
		add("RATE_LIMIT_PLAYBACK_PER_MINUTE and RATE_LIMIT_PLAYBACK_BURST must be positive")
	}
	if c.RateLimit.IPPerSecond <= 0 || c.RateLimit.IPBurst < 1 {
		add("RATE_LIMIT_IP_PER_SECOND and RATE_LIMIT_IP_BURST must be positive")
	}
	return errors.Join(errs...)
}

func checkRange(errs *[]error, key string, v, lo, hi time.Duration) {
	if v < lo || v > hi {
		*errs = append(*errs, fmt.Errorf("%s must be between %d and %d seconds", key, int(lo.Seconds()), int(hi.Seconds())))
	}
}

func validateOrigin(o string, local bool) error {
	if o == "*" || strings.Contains(o, "*") {
		return errors.New("wildcard origins are not allowed with credentialed CORS")
	}
	u, err := url.Parse(o)
	if err != nil || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("%q is not a valid origin (scheme://host[:port])", o)
	}
	if u.Scheme != "https" && (u.Scheme != "http" || !local) {
		return fmt.Errorf("%q must use https outside local development", o)
	}
	return nil
}

func validateJWKSURL(raw string, local bool) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return errors.New("must be an absolute URL")
	}
	if u.Scheme == "https" {
		return nil
	}
	if u.Scheme == "http" && local && isLoopbackOrDevHost(u.Hostname()) {
		return nil
	}
	return errors.New("must use https (plain http is only accepted for local loopback hosts in local mode)")
}

func isLoopbackOrDevHost(host string) bool {
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || host == "host.docker.internal" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// validateCookieDomain ensures that, when set, the cookie domain covers the
// CloudFront hostname. Browsers only send a cookie to hosts that
// domain-match its Domain attribute, so a mismatch would silently break
// playback. Public-suffix domains such as cloudfront.net are rejected.
func validateCookieDomain(cookieDomain, cfDomain string) error {
	if cookieDomain == "" {
		return nil
	}
	if !hostnamePattern.MatchString(cookieDomain) {
		return fmt.Errorf("%q is not a valid hostname", cookieDomain)
	}
	if cookieDomain == "cloudfront.net" || cookieDomain == "amazonaws.com" {
		return fmt.Errorf("%q is a public suffix and cannot hold cookies", cookieDomain)
	}
	if cfDomain != cookieDomain && !strings.HasSuffix(cfDomain, "."+cookieDomain) {
		return fmt.Errorf("CLOUDFRONT_DOMAIN %q is not within cookie domain %q, so browsers would never send the cookies to CloudFront", cfDomain, cookieDomain)
	}
	return nil
}

// validateCookiePath ensures cookies will be sent with requests for the
// media path: the cookie path must be a prefix of /{prefix}/{mediaID}/.
func validateCookiePath(path, prefix string) error {
	if !cookiePathPattern.MatchString(path) {
		return errors.New("must start with '/' and contain only URL-safe path characters")
	}
	if strings.Count(path, "{") != strings.Count(path, MediaIDPlaceholder) || strings.Count(path, MediaIDPlaceholder) > 1 {
		return fmt.Errorf("only a single %s placeholder is supported", MediaIDPlaceholder)
	}
	const probe = "probe-id"
	resolved := strings.ReplaceAll(path, MediaIDPlaceholder, probe)
	mediaDir := "/" + prefix + "/" + probe + "/"
	if !strings.HasPrefix(mediaDir, resolved) {
		return fmt.Errorf("%q does not cover media paths such as /%s/{mediaID}/master.m3u8", path, prefix)
	}
	return nil
}

// parser accumulates parse errors while reading environment variables.
type parser struct {
	lookup LookupFunc
	errs   []error
}

func (p *parser) str(key, def string) string {
	if v, ok := p.lookup(key); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return def
}

func (p *parser) integer(key string, def int) int {
	v := p.str(key, "")
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		p.errs = append(p.errs, fmt.Errorf("%s must be an integer", key))
		return def
	}
	return n
}

func (p *parser) int64(key string, def int64) int64 {
	v := p.str(key, "")
	if v == "" {
		return def
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		p.errs = append(p.errs, fmt.Errorf("%s must be an integer", key))
		return def
	}
	return n
}

func (p *parser) float(key string, def float64) float64 {
	v := p.str(key, "")
	if v == "" {
		return def
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		p.errs = append(p.errs, fmt.Errorf("%s must be a number", key))
		return def
	}
	return f
}

func (p *parser) seconds(key string, def int) time.Duration {
	return time.Duration(p.integer(key, def)) * time.Second
}

func (p *parser) boolean(key string, def bool) bool {
	v := p.str(key, "")
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		p.errs = append(p.errs, fmt.Errorf("%s must be true or false", key))
		return def
	}
	return b
}

func (p *parser) list(key string) []string {
	var out []string
	for _, item := range strings.Split(p.str(key, ""), ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

func (p *parser) prefixes(key string) []netip.Prefix {
	var out []netip.Prefix
	for _, item := range p.list(key) {
		pfx, err := netip.ParsePrefix(item)
		if err != nil {
			addr, aerr := netip.ParseAddr(item)
			if aerr != nil {
				p.errs = append(p.errs, fmt.Errorf("%s: %q is not a CIDR or IP address", key, item))
				continue
			}
			pfx = netip.PrefixFrom(addr, addr.BitLen())
		}
		out = append(out, pfx.Masked())
	}
	return out
}

func (p *parser) logLevel(key string, def slog.Level) slog.Level {
	v := p.str(key, "")
	if v == "" {
		return def
	}
	var l slog.Level
	if err := l.UnmarshalText([]byte(v)); err != nil {
		p.errs = append(p.errs, fmt.Errorf("%s must be debug, info, warn or error", key))
		return def
	}
	return l
}

func (p *parser) sameSite(key string, def http.SameSite) http.SameSite {
	switch strings.ToLower(p.str(key, "")) {
	case "":
		return def
	case "lax":
		return http.SameSiteLaxMode
	case "strict":
		return http.SameSiteStrictMode
	case "none":
		return http.SameSiteNoneMode
	default:
		p.errs = append(p.errs, fmt.Errorf("%s must be Lax, Strict or None", key))
		return def
	}
}
