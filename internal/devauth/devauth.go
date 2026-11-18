// Package devauth generates local development key material and tokens.
//
// It is used by cmd/devtoken and by tests. The API binary (cmd/api) never
// imports it: the server only ever verifies tokens, it never mints them.
package devauth

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// GenerateRSAKey creates a new RSA private key of the given size.
func GenerateRSAKey(bits int) (*rsa.PrivateKey, error) {
	return rsa.GenerateKey(rand.Reader, bits)
}

// KeyID derives a stable key ID from the public key (truncated SHA-256 of
// the PKIX DER encoding).
func KeyID(pub *rsa.PublicKey) string {
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		panic(err) // cannot fail for a valid *rsa.PublicKey
	}
	sum := sha256.Sum256(der)
	return base64.RawURLEncoding.EncodeToString(sum[:12])
}

// JWK is an RSA public JSON Web Key.
type JWK struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	N   string `json:"n"`
	E   string `json:"e"`
}

// JWKSJSON returns a JWKS document containing the given public keys.
func JWKSJSON(alg string, pubs ...*rsa.PublicKey) ([]byte, error) {
	keys := make([]JWK, 0, len(pubs))
	for _, p := range pubs {
		keys = append(keys, JWK{
			Kty: "RSA",
			Kid: KeyID(p),
			Use: "sig",
			Alg: alg,
			N:   base64.RawURLEncoding.EncodeToString(p.N.Bytes()),
			E:   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(p.E)).Bytes()),
		})
	}
	return json.MarshalIndent(map[string]any{"keys": keys}, "", "  ")
}

// TokenParams describes a token to mint.
type TokenParams struct {
	Issuer   string
	Audience string
	Subject  string
	Email    string
	Scope    string
	TTL      time.Duration
	Now      time.Time
	// KID overrides the key ID header; empty derives it from the key.
	KID string
	// OmitKID leaves out the kid header.
	OmitKID bool
	// Method defaults to RS256.
	Method jwt.SigningMethod
}

// MintToken signs an access token with key.
func MintToken(key *rsa.PrivateKey, p TokenParams) (string, error) {
	now := p.Now
	if now.IsZero() {
		now = time.Now()
	}
	method := p.Method
	if method == nil {
		method = jwt.SigningMethodRS256
	}
	claims := jwt.MapClaims{
		"iss": p.Issuer,
		"aud": p.Audience,
		"sub": p.Subject,
		"iat": now.Unix(),
		"nbf": now.Unix(),
		"exp": now.Add(p.TTL).Unix(),
	}
	if p.Email != "" {
		claims["email"] = p.Email
	}
	if p.Scope != "" {
		claims["scope"] = p.Scope
	}
	t := jwt.NewWithClaims(method, claims)
	if !p.OmitKID {
		kid := p.KID
		if kid == "" {
			kid = KeyID(&key.PublicKey)
		}
		t.Header["kid"] = kid
	}
	s, err := t.SignedString(key)
	if err != nil {
		return "", fmt.Errorf("sign token: %w", err)
	}
	return s, nil
}

// EncodePKCS8PEM encodes key as a PKCS#8 "PRIVATE KEY" PEM block.
func EncodePKCS8PEM(key *rsa.PrivateKey) ([]byte, error) {
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}

// EncodePKCS1PEM encodes key as a PKCS#1 "RSA PRIVATE KEY" PEM block.
func EncodePKCS1PEM(key *rsa.PrivateKey) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
}

// EncodePublicPEM encodes pub as a PKIX "PUBLIC KEY" PEM block, the format
// CloudFront expects when uploading a public key.
func EncodePublicPEM(pub *rsa.PublicKey) ([]byte, error) {
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), nil
}
