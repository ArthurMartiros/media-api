package tests

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"media-api/internal/devauth"
	"media-api/internal/server"
	"media-api/internal/testutil"
)

// cognitoAccessToken signs an Amazon Cognito-shaped token with the trusted
// test key. Claims set to nil are left out.
func cognitoAccessToken(t *testing.T, sub string, claims map[string]any) string {
	t.Helper()
	key := testutil.JWTKey(t)
	now := time.Now()
	c := jwt.MapClaims{
		"iss": testutil.Issuer, "sub": sub, "token_use": "access", "client_id": testutil.Audience,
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

// TestCognitoAccessTokens checks that JWT_AUDIENCE_CLAIM reaches the
// verifier through server.Build.
func TestCognitoAccessTokens(t *testing.T) {
	a := newApp(t, map[string]string{"JWT_AUDIENCE_CLAIM": "client_id"}, server.Overrides{})

	resp, env := a.do(t, http.MethodGet, "/v1/me", cognitoAccessToken(t, "user-alice", nil), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("access token: status %d", resp.StatusCode)
	}
	var me map[string]any
	_ = json.Unmarshal(env.Data, &me)
	if me["subject"] != "user-alice" || me["registered"] != true {
		t.Fatalf("me = %v", me)
	}

	for name, tok := range map[string]string{
		"ID token":          cognitoAccessToken(t, "user-alice", map[string]any{"token_use": "id", "aud": testutil.Audience, "client_id": nil}),
		"wrong client_id":   cognitoAccessToken(t, "user-alice", map[string]any{"client_id": "other-client"}),
		"missing token_use": cognitoAccessToken(t, "user-alice", map[string]any{"token_use": nil}),
		"aud-only token":    testutil.Token(t, "user-alice"),
	} {
		t.Run(name, func(t *testing.T) {
			resp, env := a.do(t, http.MethodGet, "/v1/me", tok, nil)
			expectError(t, resp, env, http.StatusUnauthorized, "unauthorized")
		})
	}

	// The default (aud) rejects Cognito access tokens, which have no aud.
	def := newApp(t, nil, server.Overrides{})
	resp, env = def.do(t, http.MethodGet, "/v1/me", cognitoAccessToken(t, "user-alice", nil), nil)
	expectError(t, resp, env, http.StatusUnauthorized, "unauthorized")
}
