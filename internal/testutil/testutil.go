// Package testutil provides test-only helpers: freshly generated RSA keys,
// a JWKS HTTP server and token minting. Keys are generated per test run and
// are never real production keys.
package testutil

import (
	"context"
	"crypto/rsa"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"media-api/internal/devauth"
)

// Defaults used across tests.
const (
	Issuer      = "https://idp.test.example/"
	Audience    = "media-api-test"
	CFDomain    = "d3afz8xjcbz2in.cloudfront.net"
	CFKeyPairID = "K2JCJMDEHXQW5F"
)

var (
	keyOnce sync.Once
	keys    [3]*rsa.PrivateKey
)

func genKeys(t testing.TB) {
	keyOnce.Do(func() {
		for i := range keys {
			k, err := devauth.GenerateRSAKey(2048)
			if err != nil {
				panic(err)
			}
			keys[i] = k
		}
	})
}

// JWTKey returns the primary test JWT signing key.
func JWTKey(t testing.TB) *rsa.PrivateKey { genKeys(t); return keys[0] }

// AltKey returns a second, untrusted key (for wrong-signature tests and
// key rotation).
func AltKey(t testing.TB) *rsa.PrivateKey { genKeys(t); return keys[1] }

// CloudFrontKey returns the test CloudFront signing key.
func CloudFrontKey(t testing.TB) *rsa.PrivateKey { genKeys(t); return keys[2] }

// Token mints a valid token for subject signed with JWTKey.
func Token(t testing.TB, subject string, mutate ...func(*devauth.TokenParams)) string {
	t.Helper()
	p := devauth.TokenParams{Issuer: Issuer, Audience: Audience, Subject: subject, TTL: 10 * time.Minute}
	key := JWTKey(t)
	for _, m := range mutate {
		m(&p)
	}
	tok, err := devauth.MintToken(key, p)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// JWKSServer serves a mutable JWKS document.
type JWKSServer struct {
	*httptest.Server
	body     atomic.Value // []byte
	down     atomic.Bool
	Requests atomic.Int64
}

// NewJWKSServer starts a JWKS server publishing pubs.
func NewJWKSServer(t testing.TB, pubs ...*rsa.PublicKey) *JWKSServer {
	t.Helper()
	s := &JWKSServer{}
	s.SetKeys(t, pubs...)
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		s.Requests.Add(1)
		if s.down.Load() {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(s.body.Load().([]byte))
	}))
	t.Cleanup(s.Close)
	return s
}

// SetKeys replaces the published keys (simulates IdP key rotation).
func (s *JWKSServer) SetKeys(t testing.TB, pubs ...*rsa.PublicKey) {
	t.Helper()
	b, err := devauth.JWKSJSON("RS256", pubs...)
	if err != nil {
		t.Fatal(err)
	}
	s.body.Store(b)
}

// SetDown makes the server return 503.
func (s *JWKSServer) SetDown(down bool) { s.down.Store(down) }

// StaticKeyProvider returns a fixed key.
type StaticKeyProvider struct{ Key *rsa.PrivateKey }

// PrivateKey implements security.PrivateKeyProvider.
func (p StaticKeyProvider) PrivateKey(context.Context) (*rsa.PrivateKey, error) { return p.Key, nil }

// Env builds a config lookup function from a map, overlaying overrides.
func Env(base map[string]string, overrides ...map[string]string) func(string) (string, bool) {
	m := make(map[string]string, len(base))
	for k, v := range base {
		m[k] = v
	}
	for _, o := range overrides {
		for k, v := range o {
			m[k] = v
		}
	}
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}
