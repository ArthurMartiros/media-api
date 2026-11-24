// Package tests contains black-box integration tests that exercise the
// fully wired application (config → server.Build → HTTP) against a real
// JWKS HTTP endpoint and a PEM key file on disk. No AWS access is needed.
package tests

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"media-api/internal/cloudfront"
	"media-api/internal/config"
	"media-api/internal/devauth"
	"media-api/internal/repository/memory"
	"media-api/internal/server"
	"media-api/internal/testutil"
)

type app struct {
	*httptest.Server
	jwks *testutil.JWKSServer
	cfg  *config.Config
}

func writeKeyFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cloudfront-test-private.pem")
	pemBytes, err := devauth.EncodePKCS8PEM(testutil.CloudFrontKey(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func newApp(t *testing.T, env map[string]string, ov server.Overrides) *app {
	t.Helper()
	return newAppLogging(t, env, ov, io.Discard)
}

// newAppLogging is newApp with the application logs written to logs.
func newAppLogging(t *testing.T, env map[string]string, ov server.Overrides, logs io.Writer) *app {
	t.Helper()
	jwks := testutil.NewJWKSServer(t, &testutil.JWTKey(t).PublicKey)
	base := map[string]string{
		"APP_ENV":                        "local",
		"APP_ALLOWED_ORIGINS":            "https://app.example.com",
		"JWT_ISSUER":                     testutil.Issuer,
		"JWT_AUDIENCE":                   testutil.Audience,
		"JWT_JWKS_URL":                   jwks.URL, // http://127.0.0.1:port, allowed only in local mode
		"CLOUDFRONT_DOMAIN":              testutil.CFDomain,
		"CLOUDFRONT_PUBLIC_KEY_ID":       testutil.CFKeyPairID,
		"CLOUDFRONT_PRIVATE_KEY_PATH":    writeKeyFile(t),
		"CLOUDFRONT_POLICY_TTL_SECONDS":  "300",
		"RATE_LIMIT_PLAYBACK_PER_MINUTE": "60",
		"RATE_LIMIT_PLAYBACK_BURST":      "5",
	}
	cfg, err := config.Load(testutil.Env(base, env))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	application, err := server.Build(ctx, cfg, slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})), ov)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(application.Handler)
	// Cleanups run in reverse: the server drains before resources close.
	t.Cleanup(func() {
		if err := application.Close(); err != nil {
			t.Errorf("close app: %v", err)
		}
	})
	t.Cleanup(srv.Close)
	return &app{Server: srv, jwks: jwks, cfg: cfg}
}

type envelope struct {
	Data       json.RawMessage `json:"data"`
	Pagination *struct {
		PageSize      int    `json:"pageSize"`
		NextPageToken string `json:"nextPageToken"`
	} `json:"pagination"`
	Error *struct {
		Code      string `json:"code"`
		Message   string `json:"message"`
		RequestID string `json:"requestId"`
	} `json:"error"`
}

func (a *app) do(t *testing.T, method, path, token string, body io.Reader, hdr ...string) (*http.Response, envelope) {
	t.Helper()
	req, err := http.NewRequest(method, a.URL+path, body)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var env envelope
	if len(raw) > 0 && strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		if err := json.Unmarshal(raw, &env); err != nil {
			t.Fatalf("invalid JSON %q: %v", raw, err)
		}
	}
	return resp, env
}

func expectError(t *testing.T, resp *http.Response, env envelope, status int, code string) {
	t.Helper()
	if resp.StatusCode != status {
		t.Fatalf("status = %d, want %d", resp.StatusCode, status)
	}
	if env.Error == nil || env.Error.Code != code || env.Error.RequestID == "" {
		t.Fatalf("error envelope = %+v, want code %q", env.Error, code)
	}
	if env.Error.RequestID != resp.Header.Get("X-Request-ID") {
		t.Fatal("error requestId does not match X-Request-ID header")
	}
}

func TestHealthAndReadiness(t *testing.T) {
	a := newApp(t, nil, server.Overrides{})
	resp, env := a.do(t, http.MethodGet, "/healthz", "", nil)
	if resp.StatusCode != http.StatusOK || string(env.Data) != `{"status":"ok"}` {
		t.Fatalf("healthz: %d %s", resp.StatusCode, env.Data)
	}
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatal("security headers missing")
	}
	resp, env = a.do(t, http.MethodGet, "/readyz", "", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(env.Data), `"jwks":"ok"`) {
		t.Fatalf("readyz: %d %s", resp.StatusCode, env.Data)
	}
	resp, env = a.do(t, http.MethodPost, "/healthz", "", nil)
	expectError(t, resp, env, http.StatusMethodNotAllowed, "method_not_allowed")
	resp, env = a.do(t, http.MethodGet, "/nope", "", nil)
	expectError(t, resp, env, http.StatusNotFound, "not_found")
}

func TestReadinessFailsWhenJWKSUnavailable(t *testing.T) {
	// Start an app whose IdP is down from the beginning.
	jwks := testutil.NewJWKSServer(t, &testutil.JWTKey(t).PublicKey)
	jwks.SetDown(true)
	a := newApp(t, map[string]string{"JWT_JWKS_URL": jwks.URL}, server.Overrides{})

	resp, env := a.do(t, http.MethodGet, "/readyz", "", nil)
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(env.Data), `"jwks":"unavailable"`) {
		t.Fatalf("readyz: %d %s", resp.StatusCode, env.Data)
	}
	if strings.Contains(string(env.Data), "503") || strings.Contains(string(env.Data), "127.0.0.1") {
		t.Fatal("readiness leaks infrastructure details")
	}
	// Liveness stays green; authentication fails closed.
	if resp, _ := a.do(t, http.MethodGet, "/healthz", "", nil); resp.StatusCode != http.StatusOK {
		t.Fatal("healthz should not depend on JWKS")
	}
	resp, env = a.do(t, http.MethodGet, "/v1/me", testutil.Token(t, "user-alice"), nil)
	expectError(t, resp, env, http.StatusUnauthorized, "unauthorized")
}

func TestAuthenticationMiddleware(t *testing.T) {
	a := newApp(t, nil, server.Overrides{})
	expired := testutil.Token(t, "user-alice", func(p *devauth.TokenParams) { p.Now = time.Now().Add(-time.Hour); p.TTL = time.Minute })
	forged, _ := devauth.MintToken(testutil.AltKey(t), devauth.TokenParams{Issuer: testutil.Issuer, Audience: testutil.Audience, Subject: "user-alice", TTL: time.Minute, KID: devauth.KeyID(&testutil.JWTKey(t).PublicKey)})
	wrongAud := testutil.Token(t, "user-alice", func(p *devauth.TokenParams) { p.Audience = "someone-else" })

	for name, tok := range map[string]string{"missing": "", "expired": expired, "forged": forged, "wrong audience": wrongAud, "garbage": "x.y.z"} {
		t.Run(name, func(t *testing.T) {
			for _, path := range []string{"/v1/me", "/v1/media", "/v1/media/vid-alice-001"} {
				resp, env := a.do(t, http.MethodGet, path, tok, nil)
				expectError(t, resp, env, http.StatusUnauthorized, "unauthorized")
				if resp.Header.Get("WWW-Authenticate") == "" {
					t.Fatal("missing WWW-Authenticate")
				}
			}
			resp, env := a.do(t, http.MethodPost, "/v1/media/vid-alice-001/playback-session", tok, nil)
			expectError(t, resp, env, http.StatusUnauthorized, "unauthorized")
			if len(resp.Cookies()) != 0 {
				t.Fatal("cookies issued to unauthenticated request")
			}
		})
	}

	// Identity in query parameters or headers other than Authorization is ignored.
	resp, env := a.do(t, http.MethodGet, "/v1/me?sub=user-alice&access_token="+testutil.Token(t, "user-alice"), "", nil, "X-User-ID", "user-alice")
	expectError(t, resp, env, http.StatusUnauthorized, "unauthorized")
}

func TestMeEndpoint(t *testing.T) {
	a := newApp(t, nil, server.Overrides{})
	resp, env := a.do(t, http.MethodGet, "/v1/me", testutil.Token(t, "user-alice"), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatal(resp.StatusCode)
	}
	var me map[string]any
	_ = json.Unmarshal(env.Data, &me)
	if me["subject"] != "user-alice" || me["displayName"] != "Alice" || me["registered"] != true {
		t.Fatalf("me = %v", me)
	}
	_, env = a.do(t, http.MethodGet, "/v1/me", testutil.Token(t, "user-stranger"), nil)
	_ = json.Unmarshal(env.Data, &me)
	if me["subject"] != "user-stranger" || me["registered"] != false {
		t.Fatalf("unregistered me = %v", me)
	}
}

func TestMediaEndpoints(t *testing.T) {
	a := newApp(t, nil, server.Overrides{})
	alice, bob, carol := testutil.Token(t, "user-alice"), testutil.Token(t, "user-bob"), testutil.Token(t, "user-carol")

	// Pagination over Alice's three items.
	var got []string
	path := "/v1/media?page_size=2"
	for range 4 {
		resp, env := a.do(t, http.MethodGet, path, alice, nil)
		if resp.StatusCode != http.StatusOK || env.Pagination == nil || env.Pagination.PageSize != 2 {
			t.Fatalf("list: %d %+v", resp.StatusCode, env)
		}
		var items []struct{ ID string }
		_ = json.Unmarshal(env.Data, &items)
		for _, it := range items {
			got = append(got, it.ID)
		}
		if env.Pagination.NextPageToken == "" {
			break
		}
		path = "/v1/media?page_size=2&page_token=" + env.Pagination.NextPageToken
	}
	if strings.Join(got, ",") != "vid-alice-001,vid-alice-002,vid-alice-003" {
		t.Fatalf("alice listing = %v", got)
	}

	// Carol is authenticated but has no access to anything.
	_, env := a.do(t, http.MethodGet, "/v1/media", carol, nil)
	if string(env.Data) != "[]" {
		t.Fatalf("carol listing = %s", env.Data)
	}

	// Get: owner ok; other user gets the same 404 as a nonexistent ID.
	resp, env := a.do(t, http.MethodGet, "/v1/media/vid-alice-001", alice, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(env.Data), `"access":"owner"`) {
		t.Fatalf("owner get: %d %s", resp.StatusCode, env.Data)
	}
	if strings.Contains(string(env.Data), "ownerId") || strings.Contains(string(env.Data), "manifestPath") {
		t.Fatal("internal fields exposed")
	}
	r1, e1 := a.do(t, http.MethodGet, "/v1/media/vid-alice-001", bob, nil)
	r2, e2 := a.do(t, http.MethodGet, "/v1/media/vid-missing-999", bob, nil)
	expectError(t, r1, e1, http.StatusNotFound, "not_found")
	expectError(t, r2, e2, http.StatusNotFound, "not_found")
	if e1.Error.Message != e2.Error.Message {
		t.Fatal("forbidden vs missing distinguishable")
	}

	// Input validation.
	for _, p := range []string{"/v1/media/bad%2Fid", "/v1/media/a*", "/v1/media/" + strings.Repeat("a", 65)} {
		resp, env := a.do(t, http.MethodGet, p, alice, nil)
		expectError(t, resp, env, http.StatusBadRequest, "invalid_request")
	}
	for _, q := range []string{"page_size=0", "page_size=101", "page_size=abc", "page_token=%21%21", "page_size=1&page_size=2"} {
		resp, env := a.do(t, http.MethodGet, "/v1/media?"+q, alice, nil)
		expectError(t, resp, env, http.StatusBadRequest, "invalid_request")
	}
	resp, env = a.do(t, http.MethodDelete, "/v1/media/vid-alice-001", alice, nil)
	expectError(t, resp, env, http.StatusMethodNotAllowed, "method_not_allowed")
}

func cookieMap(resp *http.Response) map[string]*http.Cookie {
	m := map[string]*http.Cookie{}
	for _, c := range resp.Cookies() {
		m[c.Name] = c
	}
	return m
}

func TestPlaybackSessionIssuance(t *testing.T) {
	a := newApp(t, nil, server.Overrides{})
	resp, env := a.do(t, http.MethodPost, "/v1/media/vid-alice-002/playback-session", testutil.Token(t, "user-bob"), nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status = %d %+v", resp.StatusCode, env.Error)
	}
	var body struct {
		MediaID     string    `json:"mediaId"`
		PlaybackURL string    `json:"playbackUrl"`
		Resource    string    `json:"resource"`
		ExpiresAt   time.Time `json:"expiresAt"`
	}
	_ = json.Unmarshal(env.Data, &body)
	if body.PlaybackURL != "https://d3afz8xjcbz2in.cloudfront.net/media/vid-alice-002/master.m3u8" ||
		body.Resource != "https://d3afz8xjcbz2in.cloudfront.net/media/vid-alice-002/*" {
		t.Fatalf("body = %+v", body)
	}
	if remaining := time.Until(body.ExpiresAt); remaining < 290*time.Second || remaining > 301*time.Second {
		t.Fatalf("expiry %v not ~5 minutes away", remaining)
	}
	for _, secret := range []string{"PRIVATE KEY", "CloudFront-Signature="} {
		if strings.Contains(string(env.Data), secret) {
			t.Fatalf("response body contains %q", secret)
		}
	}

	cookies := cookieMap(resp)
	for _, name := range []string{"CloudFront-Policy", "CloudFront-Signature", "CloudFront-Key-Pair-Id", "CloudFront-Hash-Algorithm"} {
		c, ok := cookies[name]
		if !ok {
			t.Fatalf("missing cookie %s", name)
		}
		if !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Path != "/media/vid-alice-002/" {
			t.Fatalf("cookie %s attributes: %+v", name, c)
		}
		if c.MaxAge < 290 || c.MaxAge > 300 {
			t.Fatalf("cookie %s Max-Age = %d", name, c.MaxAge)
		}
	}
	if cookies["CloudFront-Key-Pair-Id"].Value != testutil.CFKeyPairID {
		t.Fatal("Key-Pair-Id must be the CloudFront public key ID")
	}

	// Independently verify the signature with the public key only.
	policy, err := cloudfront.Verify(&testutil.CloudFrontKey(t).PublicKey, cloudfront.SignedCookies{
		Policy:        cookies["CloudFront-Policy"].Value,
		Signature:     cookies["CloudFront-Signature"].Value,
		HashAlgorithm: cookies["CloudFront-Hash-Algorithm"].Value,
	})
	if err != nil {
		t.Fatalf("signature verification: %v", err)
	}
	st := policy.Statement[0]
	if st.Resource != body.Resource || st.Condition.DateLessThan.EpochTime != body.ExpiresAt.Unix() {
		t.Fatalf("policy %+v does not match response", st)
	}
}

func TestPlaybackSessionRejections(t *testing.T) {
	a := newApp(t, map[string]string{"RATE_LIMIT_PLAYBACK_BURST": "100"}, server.Overrides{})
	alice, bob, carol := testutil.Token(t, "user-alice"), testutil.Token(t, "user-bob"), testutil.Token(t, "user-carol")
	cases := []struct {
		name, token, mediaID string
		status               int
		code                 string
	}{
		{"other user's media (IDOR)", bob, "vid-alice-001", http.StatusNotFound, "not_found"},
		{"no grants at all", carol, "vid-alice-002", http.StatusNotFound, "not_found"},
		{"expired grant", alice, "vid-bob-001", http.StatusNotFound, "not_found"},
		{"nonexistent media", alice, "vid-nope", http.StatusNotFound, "not_found"},
		{"disabled user", testutil.Token(t, "user-dave"), "vid-dave-001", http.StatusNotFound, "not_found"},
		{"not ready", alice, "vid-alice-003", http.StatusConflict, "conflict"},
		{"wildcard id", alice, "*", http.StatusBadRequest, "invalid_request"},
		{"encoded traversal", alice, "..%2Fvid-bob-001", http.StatusBadRequest, "invalid_request"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			resp, env := a.do(t, http.MethodPost, "/v1/media/"+c.mediaID+"/playback-session", c.token, nil)
			expectError(t, resp, env, c.status, c.code)
			if len(resp.Cookies()) != 0 {
				t.Fatal("cookies issued on rejected request")
			}
		})
	}

	// Body handling: clients cannot supply resource paths or other fields.
	ct := []string{"Content-Type", "application/json"}
	resp, env := a.do(t, http.MethodPost, "/v1/media/vid-alice-001/playback-session", alice, strings.NewReader(`{"resource":"https://d3afz8xjcbz2in.cloudfront.net/*"}`), ct...)
	expectError(t, resp, env, http.StatusBadRequest, "invalid_request")
	resp, env = a.do(t, http.MethodPost, "/v1/media/vid-alice-001/playback-session", alice, strings.NewReader(`resource=*`), "Content-Type", "text/plain")
	expectError(t, resp, env, http.StatusUnsupportedMediaType, "unsupported_media_type")
	resp, env = a.do(t, http.MethodPost, "/v1/media/vid-alice-001/playback-session", alice, strings.NewReader(`{"a":"`+strings.Repeat("x", 20<<10)+`"}`), ct...)
	expectError(t, resp, env, http.StatusRequestEntityTooLarge, "payload_too_large")
	resp, _ = a.do(t, http.MethodPost, "/v1/media/vid-alice-001/playback-session", alice, strings.NewReader(`{}`), ct...)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("empty JSON object: %d", resp.StatusCode)
	}
	resp, env = a.do(t, http.MethodGet, "/v1/media/vid-alice-001/playback-session", alice, nil)
	expectError(t, resp, env, http.StatusMethodNotAllowed, "method_not_allowed")
}

func TestPlaybackRateLimit(t *testing.T) {
	a := newApp(t, map[string]string{"RATE_LIMIT_PLAYBACK_PER_MINUTE": "1", "RATE_LIMIT_PLAYBACK_BURST": "2"}, server.Overrides{})
	alice := testutil.Token(t, "user-alice")
	for i := range 2 {
		if resp, _ := a.do(t, http.MethodPost, "/v1/media/vid-alice-001/playback-session", alice, nil); resp.StatusCode != http.StatusCreated {
			t.Fatalf("request %d: %d", i, resp.StatusCode)
		}
	}
	resp, env := a.do(t, http.MethodPost, "/v1/media/vid-alice-001/playback-session", alice, nil)
	expectError(t, resp, env, http.StatusTooManyRequests, "rate_limited")
	if resp.Header.Get("Retry-After") == "" {
		t.Fatal("missing Retry-After")
	}
	// Per-subject: another user is unaffected.
	if resp, _ := a.do(t, http.MethodPost, "/v1/media/vid-bob-001/playback-session", testutil.Token(t, "user-bob"), nil); resp.StatusCode != http.StatusCreated {
		t.Fatalf("bob limited: %d", resp.StatusCode)
	}
}

func TestCORSIntegration(t *testing.T) {
	a := newApp(t, nil, server.Overrides{})
	resp, _ := a.do(t, http.MethodOptions, "/v1/media/vid-alice-001/playback-session", "", nil,
		"Origin", "https://app.example.com", "Access-Control-Request-Method", "POST", "Access-Control-Request-Headers", "authorization")
	if resp.StatusCode != http.StatusNoContent || resp.Header.Get("Access-Control-Allow-Origin") != "https://app.example.com" || resp.Header.Get("Access-Control-Allow-Credentials") != "true" {
		t.Fatalf("preflight: %d %v", resp.StatusCode, resp.Header)
	}
	resp, _ = a.do(t, http.MethodGet, "/v1/me", testutil.Token(t, "user-alice"), nil, "Origin", "https://evil.example.com")
	if resp.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("untrusted origin allowed")
	}
}

func TestProductionModeCookiesAndHeaders(t *testing.T) {
	// Production-like deployment with a custom domain arrangement:
	// api.example.com issues cookies for media.example.com via Domain=example.com.
	dataFile := filepath.Join(t.TempDir(), "data.json")
	b, _ := json.Marshal(memory.SampleDataset())
	_ = os.WriteFile(dataFile, b, 0o600)

	jwks := testutil.NewJWKSServer(t, &testutil.JWTKey(t).PublicKey)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ks, err := remoteKeySet(ctx, jwks.URL)
	if err != nil {
		t.Fatal(err)
	}
	a := newApp(t, map[string]string{
		"APP_ENV":                  "production",
		"APP_STORAGE_DRIVER":       "memory",
		"APP_DATA_FILE":            dataFile,
		"JWT_JWKS_URL":             "https://idp.example.com/.well-known/jwks.json", // validated; KeySet injected below
		"CLOUDFRONT_DOMAIN":        "media.example.com",
		"CLOUDFRONT_COOKIE_DOMAIN": "example.com",
	}, server.Overrides{KeySet: ks})

	resp, _ := a.do(t, http.MethodPost, "/v1/media/vid-alice-001/playback-session", testutil.Token(t, "user-alice"), nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatal(resp.StatusCode)
	}
	if resp.Header.Get("Strict-Transport-Security") == "" {
		t.Fatal("HSTS missing in production")
	}
	for _, raw := range resp.Header.Values("Set-Cookie") {
		for _, want := range []string{"Domain=example.com", "Secure", "HttpOnly", "SameSite=Lax"} {
			if !strings.Contains(raw, want) {
				t.Fatalf("Set-Cookie %q missing %q", raw, want)
			}
		}
	}
}

func TestStartupFailsWithoutSigningKey(t *testing.T) {
	jwks := testutil.NewJWKSServer(t, &testutil.JWTKey(t).PublicKey)
	cfg, err := config.Load(testutil.Env(map[string]string{
		"APP_ENV": "local", "JWT_ISSUER": testutil.Issuer, "JWT_AUDIENCE": testutil.Audience, "JWT_JWKS_URL": jwks.URL,
		"CLOUDFRONT_DOMAIN": testutil.CFDomain, "CLOUDFRONT_PUBLIC_KEY_ID": testutil.CFKeyPairID,
		"CLOUDFRONT_PRIVATE_KEY_PATH": filepath.Join(t.TempDir(), "missing.pem"),
	}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := server.Build(context.Background(), cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), server.Overrides{}); err == nil {
		t.Fatal("startup succeeded without a signing key")
	}
}
