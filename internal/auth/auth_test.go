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
