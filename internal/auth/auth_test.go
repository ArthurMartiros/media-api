package auth_test

import (
	"context"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MicahParks/keyfunc/v3"
	"github.com/golang-jwt/jwt/v5"

	"media-api/internal/auth"
	"media-api/internal/devauth"
	"media-api/internal/testutil"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func remoteKeySet(t *testing.T, srv *testutil.JWKSServer) keyfunc.Keyfunc {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	kf, err := auth.NewRemoteKeySet(ctx, auth.RemoteKeySetOptions{URL: srv.URL, RefreshInterval: time.Hour, Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	return kf
}

func newVerifier(t *testing.T, kf keyfunc.Keyfunc, mutate ...func(*auth.Options)) *auth.JWTVerifier {
	t.Helper()
	o := auth.Options{Issuer: testutil.Issuer, Audience: testutil.Audience, Algorithms: []string{"RS256"}, Leeway: 5 * time.Second, RequireKID: true}
	for _, m := range mutate {
		m(&o)
	}
	v, err := auth.NewJWTVerifier(kf, o)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestVerifyValidToken(t *testing.T) {
	srv := testutil.NewJWKSServer(t, &testutil.JWTKey(t).PublicKey)
	v := newVerifier(t, remoteKeySet(t, srv))
	tok := testutil.Token(t, "user-alice", func(p *devauth.TokenParams) { p.Email = "a@example.com"; p.Scope = "media:read media:play" })

	p, err := v.Verify(context.Background(), tok)
	if err != nil {
		t.Fatal(err)
	}
	if p.Subject != "user-alice" || p.Issuer != testutil.Issuer || p.Email != "a@example.com" {
		t.Fatalf("principal = %+v", p)
	}
	if len(p.Scopes) != 2 || p.ExpiresAt.IsZero() {
		t.Fatalf("scopes/expiry = %v %v", p.Scopes, p.ExpiresAt)
	}
	if err := v.Ready(context.Background()); err != nil {
		t.Fatalf("Ready: %v", err)
	}
}

func TestVerifyRejectsInvalidTokens(t *testing.T) {
	key := testutil.JWTKey(t)
	srv := testutil.NewJWKSServer(t, &key.PublicKey)
	v := newVerifier(t, remoteKeySet(t, srv))
	kid := devauth.KeyID(&key.PublicKey)

	// HS256 "algorithm confusion": HMAC-sign with the RSA public key bytes.
	pubDER, _ := x509.MarshalPKIXPublicKey(&key.PublicKey)
	hsTok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"iss": testutil.Issuer, "aud": testutil.Audience, "sub": "user-alice",
		"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(),
	})
	hsTok.Header["kid"] = kid
	hsSigned, _ := hsTok.SignedString(pubDER)

	// alg=none.
	noneTok := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{
		"iss": testutil.Issuer, "aud": testutil.Audience, "sub": "user-alice", "exp": time.Now().Add(time.Hour).Unix(),
	})
	noneTok.Header["kid"] = kid
	noneSigned, _ := noneTok.SignedString(jwt.UnsafeAllowNoneSignatureType)

	// Token without exp.
	noExp := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{"iss": testutil.Issuer, "aud": testutil.Audience, "sub": "user-alice"})
	noExp.Header["kid"] = kid
	noExpSigned, _ := noExp.SignedString(key)

	// Signed by an untrusted key but claiming the trusted kid.
	forged, _ := devauth.MintToken(testutil.AltKey(t), devauth.TokenParams{
		Issuer: testutil.Issuer, Audience: testutil.Audience, Subject: "user-alice", TTL: time.Hour, KID: kid,
	})

	valid := testutil.Token(t, "user-alice")
	parts := strings.Split(valid, ".")

	cases := map[string]string{
		"empty":             "",
		"malformed":         "not.a.jwt",
		"garbage":           "abc",
		"oversized":         strings.Repeat("a", auth.MaxTokenLength+1),
		"expired":           testutil.Token(t, "user-alice", func(p *devauth.TokenParams) { p.Now = time.Now().Add(-2 * time.Hour); p.TTL = time.Hour }),
		"not yet valid":     testutil.Token(t, "user-alice", func(p *devauth.TokenParams) { p.Now = time.Now().Add(time.Hour) }),
		"wrong issuer":      testutil.Token(t, "user-alice", func(p *devauth.TokenParams) { p.Issuer = "https://evil.example/" }),
		"wrong audience":    testutil.Token(t, "user-alice", func(p *devauth.TokenParams) { p.Audience = "other-api" }),
		"missing subject":   testutil.Token(t, ""),
		"missing kid":       testutil.Token(t, "user-alice", func(p *devauth.TokenParams) { p.OmitKID = true }),
		"unknown kid":       testutil.Token(t, "user-alice", func(p *devauth.TokenParams) { p.KID = "unknown-kid" }),
		"disallowed RS384":  testutil.Token(t, "user-alice", func(p *devauth.TokenParams) { p.Method = jwt.SigningMethodRS384 }),
		"forged signature":  forged,
		"tampered payload":  parts[0] + "." + strings.TrimRight(parts[1], "A") + "B." + parts[2],
		"stripped sig":      parts[0] + "." + parts[1] + ".",
		"HS256 confusion":   hsSigned,
		"alg none":          noneSigned,
		"missing exp claim": noExpSigned,
	}
	for name, tok := range cases {
		t.Run(name, func(t *testing.T) {
			p, err := v.Verify(context.Background(), tok)
			if err == nil {
				t.Fatalf("token accepted: %+v", p)
			}
			if !errors.Is(err, auth.ErrInvalidToken) {
				t.Fatalf("error %v does not wrap ErrInvalidToken", err)
			}
		})
	}
}

func TestKeyRotationRefreshesOnUnknownKID(t *testing.T) {
	oldKey, newKey := testutil.JWTKey(t), testutil.AltKey(t)
	srv := testutil.NewJWKSServer(t, &oldKey.PublicKey)
	v := newVerifier(t, remoteKeySet(t, srv))

	// IdP rotates: publishes the new key and starts signing with it.
	srv.SetKeys(t, &oldKey.PublicKey, &newKey.PublicKey)
	tok, _ := devauth.MintToken(newKey, devauth.TokenParams{Issuer: testutil.Issuer, Audience: testutil.Audience, Subject: "user-bob", TTL: time.Minute})
	p, err := v.Verify(context.Background(), tok)
	if err != nil {
		t.Fatalf("token signed with rotated key rejected: %v", err)
	}
	if p.Subject != "user-bob" {
		t.Fatal("wrong subject")
	}
}

func TestJWKSUnavailableFailsClosed(t *testing.T) {
	srv := testutil.NewJWKSServer(t, &testutil.JWTKey(t).PublicKey)
	srv.SetDown(true)
	v := newVerifier(t, remoteKeySet(t, srv))

	if err := v.Ready(context.Background()); err == nil {
		t.Fatal("Ready must fail when no JWKS keys could be loaded")
	}
	if _, err := v.Verify(context.Background(), testutil.Token(t, "user-alice")); err == nil {
		t.Fatal("token accepted without any verification keys")
	}
}

func TestFileKeySet(t *testing.T) {
	dir := t.TempDir()
	jwks, _ := devauth.JWKSJSON("RS256", &testutil.JWTKey(t).PublicKey)
	path := filepath.Join(dir, "jwks.json")
	if err := os.WriteFile(path, jwks, 0o600); err != nil {
		t.Fatal(err)
	}
	kf, err := auth.NewFileKeySet(path)
	if err != nil {
		t.Fatal(err)
	}
	v := newVerifier(t, kf)
	if _, err := v.Verify(context.Background(), testutil.Token(t, "user-alice")); err != nil {
		t.Fatal(err)
	}
	if _, err := auth.NewFileKeySet(filepath.Join(dir, "missing.json")); err == nil {
		t.Fatal("missing file accepted")
	}
	bad := filepath.Join(dir, "bad.json")
	_ = os.WriteFile(bad, []byte("{not json"), 0o600)
	if _, err := auth.NewFileKeySet(bad); err == nil {
		t.Fatal("invalid JWKS accepted")
	}
}

func TestNewJWTVerifierValidation(t *testing.T) {
	kf, _ := keyfunc.NewJWKSetJSON([]byte(`{"keys":[]}`))
	base := auth.Options{Issuer: "i", Audience: "a", Algorithms: []string{"RS256"}}
	cases := map[string]func(*auth.Options){
		"no issuer":   func(o *auth.Options) { o.Issuer = "" },
		"no audience": func(o *auth.Options) { o.Audience = "" },
		"no algs":     func(o *auth.Options) { o.Algorithms = nil },
		"HS256":       func(o *auth.Options) { o.Algorithms = []string{"HS256"} },
		"none":        func(o *auth.Options) { o.Algorithms = []string{"none"} },
	}
	for name, m := range cases {
		o := base
		m(&o)
		if _, err := auth.NewJWTVerifier(kf, o); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := auth.NewJWTVerifier(nil, base); err == nil {
		t.Error("nil keyset accepted")
	}
	if _, err := auth.NewRemoteKeySet(context.Background(), auth.RemoteKeySetOptions{}); err == nil {
		t.Error("empty JWKS URL accepted")
	}
}

func TestLeewayAndClock(t *testing.T) {
	srv := testutil.NewJWKSServer(t, &testutil.JWTKey(t).PublicKey)
	issued := time.Now().Add(-time.Hour)
	tok := testutil.Token(t, "user-alice", func(p *devauth.TokenParams) { p.Now = issued; p.TTL = time.Minute })

	// With the clock moved back to the issue time, the token is valid.
	v := newVerifier(t, remoteKeySet(t, srv), func(o *auth.Options) { o.Now = func() time.Time { return issued.Add(30 * time.Second) } })
	if _, err := v.Verify(context.Background(), tok); err != nil {
		t.Fatalf("expected valid at issue time: %v", err)
	}
	// 3s past expiry is inside the 5s leeway; 10s past is not.
	v = newVerifier(t, remoteKeySet(t, srv), func(o *auth.Options) { o.Now = func() time.Time { return issued.Add(63 * time.Second) } })
	if _, err := v.Verify(context.Background(), tok); err != nil {
		t.Fatalf("expected valid within leeway: %v", err)
	}
	v = newVerifier(t, remoteKeySet(t, srv), func(o *auth.Options) { o.Now = func() time.Time { return issued.Add(70 * time.Second) } })
	if _, err := v.Verify(context.Background(), tok); err == nil {
		t.Fatal("expected expiry beyond leeway")
	}
}

func TestPrincipalContext(t *testing.T) {
	if auth.PrincipalFrom(context.Background()) != nil {
		t.Fatal("expected nil principal")
	}
	p := &auth.Principal{Subject: "s"}
	if auth.PrincipalFrom(auth.WithPrincipal(context.Background(), p)) != p {
		t.Fatal("principal round trip failed")
	}
}

// cognitoToken signs an Amazon Cognito-shaped token with the trusted test
// key. Claims set to nil are left out.
func cognitoToken(t *testing.T, claims map[string]any) string {
	t.Helper()
	key := testutil.JWTKey(t)
	now := time.Now()
	c := jwt.MapClaims{
		"iss": testutil.Issuer, "sub": "user-alice", "token_use": "access", "client_id": testutil.Audience,
		"scope": "media:read", "iat": now.Unix(), "exp": now.Add(10 * time.Minute).Unix(),
	}
	for k, v := range claims {
		if v == nil {
			delete(c, k)
		} else {
			c[k] = v
		}
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, c)
	tok.Header["kid"] = devauth.KeyID(&key.PublicKey)
	s, err := tok.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func clientIDMode(o *auth.Options) { o.AudienceClaim = auth.AudienceClaimClientID }

func TestClientIDModeAcceptsCognitoAccessToken(t *testing.T) {
	srv := testutil.NewJWKSServer(t, &testutil.JWTKey(t).PublicKey)
	v := newVerifier(t, remoteKeySet(t, srv), clientIDMode)

	p, err := v.Verify(context.Background(), cognitoToken(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	if p.Subject != "user-alice" || p.Issuer != testutil.Issuer || len(p.Scopes) != 1 || p.ExpiresAt.IsZero() {
		t.Fatalf("principal = %+v", p)
	}
	// An unrelated aud claim is neither required nor checked in this mode.
	if _, err := v.Verify(context.Background(), cognitoToken(t, map[string]any{"aud": "something-else"})); err != nil {
		t.Fatalf("access token with unrelated aud rejected: %v", err)
	}
}

func TestClientIDModeRejectsInvalidTokens(t *testing.T) {
	key := testutil.JWTKey(t)
	srv := testutil.NewJWKSServer(t, &key.PublicKey)
	v := newVerifier(t, remoteKeySet(t, srv), clientIDMode)
	now := time.Now()

	forged, _ := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss": testutil.Issuer, "sub": "user-alice", "token_use": "access", "client_id": testutil.Audience,
		"iat": now.Unix(), "exp": now.Add(time.Minute).Unix(),
	}).SignedString(testutil.AltKey(t))

	cases := map[string]string{
		// A Cognito ID token: aud carries the client ID, token_use is id.
		"ID token":                cognitoToken(t, map[string]any{"token_use": "id", "aud": testutil.Audience, "client_id": nil}),
		"ID token with client_id": cognitoToken(t, map[string]any{"token_use": "id"}),
		"missing token_use":       cognitoToken(t, map[string]any{"token_use": nil}),
		"wrong token_use":         cognitoToken(t, map[string]any{"token_use": "refresh"}),
		"token_use case":          cognitoToken(t, map[string]any{"token_use": "Access"}),
		"non-string token_use":    cognitoToken(t, map[string]any{"token_use": true}),
		"missing client_id":       cognitoToken(t, map[string]any{"client_id": nil}),
		"wrong client_id":         cognitoToken(t, map[string]any{"client_id": "other-client"}),
		"client_id only in aud":   cognitoToken(t, map[string]any{"client_id": nil, "aud": testutil.Audience}),
		"non-string client_id":    cognitoToken(t, map[string]any{"client_id": 42}),
		"wrong issuer":            cognitoToken(t, map[string]any{"iss": "https://evil.example/"}),
		"expired":                 cognitoToken(t, map[string]any{"iat": now.Add(-time.Hour).Unix(), "exp": now.Add(-30 * time.Minute).Unix()}),
		"missing exp":             cognitoToken(t, map[string]any{"exp": nil}),
		"missing sub":             cognitoToken(t, map[string]any{"sub": nil}),
		"forged signature":        forged,
		// The ordinary aud-mode token (aud set, no Cognito claims).
		"aud-mode token": testutil.Token(t, "user-alice"),
	}
	for name, tok := range cases {
		t.Run(name, func(t *testing.T) {
			p, err := v.Verify(context.Background(), tok)
			if err == nil {
				t.Fatalf("token accepted: %+v", p)
			}
			if !errors.Is(err, auth.ErrInvalidToken) {
				t.Fatalf("error %v does not wrap ErrInvalidToken", err)
			}
		})
	}

	// kid checks are unchanged: a missing or unknown kid is rejected.
	for name, kid := range map[string]any{"missing kid": nil, "unknown kid": "unknown-kid"} {
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
			"iss": testutil.Issuer, "sub": "user-alice", "token_use": "access", "client_id": testutil.Audience,
			"iat": now.Unix(), "exp": now.Add(time.Minute).Unix(),
		})
		if kid != nil {
			tok.Header["kid"] = kid
		}
		s, _ := tok.SignedString(key)
		if _, err := v.Verify(context.Background(), s); err == nil {
			t.Errorf("%s: token accepted", name)
		}
	}
}

// TestAudModeUnchanged pins the default: aud is enforced, Cognito access
// tokens (no aud) are rejected, and Cognito claims are ignored, even when
// they are not strings.
func TestAudModeUnchanged(t *testing.T) {
	srv := testutil.NewJWKSServer(t, &testutil.JWTKey(t).PublicKey)
	for _, claim := range []string{"", auth.AudienceClaimAud} {
		v := newVerifier(t, remoteKeySet(t, srv), func(o *auth.Options) { o.AudienceClaim = claim })
		if _, err := v.Verify(context.Background(), testutil.Token(t, "user-alice")); err != nil {
			t.Fatalf("%q: aud token rejected: %v", claim, err)
		}
		if _, err := v.Verify(context.Background(), cognitoToken(t, nil)); err == nil {
			t.Fatalf("%q: token without aud accepted", claim)
		}
		withOddClaims := cognitoToken(t, map[string]any{"aud": testutil.Audience, "token_use": 7, "client_id": false})
		if _, err := v.Verify(context.Background(), withOddClaims); err != nil {
			t.Fatalf("%q: Cognito claims affected aud mode: %v", claim, err)
		}
		if _, err := v.Verify(context.Background(), cognitoToken(t, map[string]any{"aud": "other-api"})); err == nil {
			t.Fatalf("%q: wrong aud accepted", claim)
		}
	}
}

func TestNewJWTVerifierRejectsUnsupportedAudienceClaim(t *testing.T) {
	kf, _ := keyfunc.NewJWKSetJSON([]byte(`{"keys":[]}`))
	for _, claim := range []string{"azp", "AUD", "Client_ID", "client-id", " aud"} {
		o := auth.Options{Issuer: "i", Audience: "a", Algorithms: []string{"RS256"}, AudienceClaim: claim}
		if _, err := auth.NewJWTVerifier(kf, o); err == nil {
			t.Errorf("audience claim %q accepted", claim)
		}
	}
	// client_id mode still needs an expected client ID.
	if _, err := auth.NewJWTVerifier(kf, auth.Options{Issuer: "i", Algorithms: []string{"RS256"}, AudienceClaim: auth.AudienceClaimClientID}); err == nil {
		t.Error("client_id mode without audience accepted")
	}
}
