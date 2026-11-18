// Package auth verifies JWT access tokens issued by an external OpenID
// Connect / OAuth 2.0 identity provider and exposes the authenticated
// principal.
//
// Cryptographic verification is delegated to github.com/golang-jwt/jwt/v5;
// signing keys are discovered and rotated from a JWKS endpoint via
// github.com/MicahParks/keyfunc/v3. No custom JWT cryptography is
// implemented here.
package auth

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/MicahParks/keyfunc/v3"
	"github.com/golang-jwt/jwt/v5"
)

// MaxTokenLength bounds the size of accepted bearer tokens.
const MaxTokenLength = 8 << 10

// ErrInvalidToken is returned for every token that fails verification.
// Callers must not expose the wrapped detail to clients.
var ErrInvalidToken = errors.New("invalid token")

// Principal is the authenticated identity derived exclusively from
// verified token claims.
type Principal struct {
	Subject   string
	Issuer    string
	Email     string
	Scopes    []string
	ExpiresAt time.Time
}

// Verifier validates raw bearer tokens.
type Verifier interface {
	Verify(ctx context.Context, rawToken string) (*Principal, error)
}

// Options configure JWTVerifier.
type Options struct {
	Issuer     string
	Audience   string
	Algorithms []string
	Leeway     time.Duration
	RequireKID bool
	// Now overrides the clock (tests only).
	Now func() time.Time
}

// JWTVerifier verifies JWTs against keys from a key set.
type JWTVerifier struct {
	keys       keyfunc.Keyfunc
	parser     *jwt.Parser
	requireKID bool
}

type tokenClaims struct {
	jwt.RegisteredClaims
	Email string `json:"email,omitempty"`
	Scope string `json:"scope,omitempty"`
}

// NewJWTVerifier builds a strict verifier: signature, algorithm allow-list,
// issuer, audience, expiration (required), not-before and issued-at are all
// enforced.
func NewJWTVerifier(keys keyfunc.Keyfunc, opts Options) (*JWTVerifier, error) {
	if keys == nil {
		return nil, errors.New("auth: key set is required")
	}
	if opts.Issuer == "" || opts.Audience == "" {
		return nil, errors.New("auth: issuer and audience are required")
	}
	if len(opts.Algorithms) == 0 {
		return nil, errors.New("auth: at least one signing algorithm is required")
	}
	for _, a := range opts.Algorithms {
		if a == "none" || strings.HasPrefix(a, "HS") {
			return nil, fmt.Errorf("auth: algorithm %q is not permitted", a)
		}
	}
	popts := []jwt.ParserOption{
		jwt.WithValidMethods(slices.Clone(opts.Algorithms)),
		jwt.WithIssuer(opts.Issuer),
		jwt.WithAudience(opts.Audience),
		jwt.WithExpirationRequired(),
		jwt.WithIssuedAt(),
		jwt.WithLeeway(opts.Leeway),
	}
	if opts.Now != nil {
		popts = append(popts, jwt.WithTimeFunc(opts.Now))
	}
	return &JWTVerifier{keys: keys, parser: jwt.NewParser(popts...), requireKID: opts.RequireKID}, nil
}

// Verify implements Verifier.
func (v *JWTVerifier) Verify(ctx context.Context, raw string) (*Principal, error) {
	if raw == "" || len(raw) > MaxTokenLength {
		return nil, fmt.Errorf("%w: empty or oversized token", ErrInvalidToken)
	}
	keyFn := v.keys.KeyfuncCtx(ctx)
	var claims tokenClaims
	_, err := v.parser.ParseWithClaims(raw, &claims, func(t *jwt.Token) (any, error) {
		if v.requireKID {
			if kid, _ := t.Header["kid"].(string); kid == "" {
				return nil, errors.New("token header has no kid")
			}
		}
		return keyFn(t)
	})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidToken, err)
	}
	sub := strings.TrimSpace(claims.Subject)
	if sub == "" || len(sub) > 255 {
		return nil, fmt.Errorf("%w: missing or invalid sub claim", ErrInvalidToken)
	}
	p := &Principal{
		Subject: sub,
		Issuer:  claims.Issuer,
		Email:   claims.Email,
		Scopes:  strings.Fields(claims.Scope),
	}
	if claims.ExpiresAt != nil {
		p.ExpiresAt = claims.ExpiresAt.Time
	}
	return p, nil
}

// Ready reports whether at least one verification key is available. It is
// used by the readiness probe so traffic is not routed to an instance that
// cannot authenticate anyone.
func (v *JWTVerifier) Ready(ctx context.Context) error {
	keys, err := v.keys.Storage().KeyReadAll(ctx)
	if err != nil {
		return fmt.Errorf("read JWKS: %w", err)
	}
	if len(keys) == 0 {
		return errors.New("no JWKS keys loaded")
	}
	return nil
}

type ctxKey struct{}

// WithPrincipal stores p in ctx.
func WithPrincipal(ctx context.Context, p *Principal) context.Context {
	return context.WithValue(ctx, ctxKey{}, p)
}

// PrincipalFrom returns the authenticated principal, or nil.
func PrincipalFrom(ctx context.Context) *Principal {
	p, _ := ctx.Value(ctxKey{}).(*Principal)
	return p
}
