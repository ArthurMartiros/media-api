package cloudfront

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"media-api/internal/security"
)

// Session is an issued playback session.
type Session struct {
	MediaID     string
	Resource    string // policy resource, e.g. https://d.../media/{id}/*
	PlaybackURL string // master playlist URL
	ExpiresAt   time.Time
	Cookies     SignedCookies
}

// IssuerOptions configure an Issuer.
type IssuerOptions struct {
	Domain     string // CloudFront hostname, e.g. d3afz8xjcbz2in.cloudfront.net
	PathPrefix string // S3/CloudFront key prefix, e.g. "media"
	TTL        time.Duration
	Now        func() time.Time
}

// Issuer creates path-scoped playback sessions. The policy resource is
// derived exclusively from server configuration and a validated media ID;
// clients can never supply a resource path.
type Issuer struct {
	signer *Signer
	opts   IssuerOptions
}

// NewIssuer validates opts and returns an Issuer.
func NewIssuer(signer *Signer, opts IssuerOptions) (*Issuer, error) {
	if signer == nil {
		return nil, errors.New("cloudfront: signer is required")
	}
	if opts.Domain == "" || strings.ContainsAny(opts.Domain, "/:*?") {
		return nil, errors.New("cloudfront: invalid domain")
	}
	opts.PathPrefix = strings.Trim(opts.PathPrefix, "/")
	if opts.PathPrefix == "" || strings.ContainsAny(opts.PathPrefix, "*?.") {
		return nil, errors.New("cloudfront: invalid path prefix")
	}
	if opts.TTL < time.Minute {
		return nil, errors.New("cloudfront: TTL must be at least one minute")
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Issuer{signer: signer, opts: opts}, nil
}

// MediaResource returns the policy resource for a media item:
// https://{domain}/{prefix}/{mediaID}/*
//
// The trailing "/*" covers every HLS child object under the media directory
// (master and variant playlists, .ts/.m4s segments, init segments,
// subtitles), including nested rendition folders, because CloudFront's '*'
// matches any sequence of characters including '/'. The '/' before '*'
// prevents "vid-1" from matching "vid-10".
func (i *Issuer) MediaResource(mediaID string) (string, error) {
	if !security.ValidMediaID(mediaID) {
		return "", errors.New("cloudfront: invalid media ID")
	}
	return "https://" + i.opts.Domain + "/" + i.opts.PathPrefix + "/" + mediaID + "/*", nil
}

// Issue signs a session for mediaID. Authorization must already have been
// performed by the caller.
func (i *Issuer) Issue(mediaID, manifestPath string) (Session, error) {
	if !security.ValidManifestPath(manifestPath) {
		return Session{}, errors.New("cloudfront: invalid manifest path")
	}
	resource, err := i.MediaResource(mediaID)
	if err != nil {
		return Session{}, err
	}
	// Truncate to whole seconds: AWS:EpochTime has second precision and the
	// cookie expiry must match the policy exactly.
	expires := i.opts.Now().Add(i.opts.TTL).UTC().Truncate(time.Second)
	policy, err := NewPolicy(resource, expires)
	if err != nil {
		return Session{}, err
	}
	cookies, err := i.signer.Sign(policy)
	if err != nil {
		return Session{}, err
	}
	return Session{
		MediaID:     mediaID,
		Resource:    resource,
		PlaybackURL: "https://" + i.opts.Domain + "/" + i.opts.PathPrefix + "/" + mediaID + "/" + manifestPath,
		ExpiresAt:   expires,
		Cookies:     cookies,
	}, nil
}

// CookieOptions controls Set-Cookie attributes.
type CookieOptions struct {
	// Domain is optional. Empty means a host-only cookie for the host that
	// served the response.
	Domain string
	// PathTemplate may contain "{mediaID}".
	PathTemplate string
	Secure       bool
	HTTPOnly     bool
	SameSite     http.SameSite
}

// HTTPCookies converts a session into Set-Cookie values. Expires and
// Max-Age match the policy expiry so the browser discards the cookies when
// CloudFront would reject them anyway.
func (o CookieOptions) HTTPCookies(s Session, now time.Time) []*http.Cookie {
	path := strings.ReplaceAll(o.PathTemplate, "{mediaID}", s.MediaID)
	if path == "" {
		path = "/"
	}
	maxAge := max(int(s.ExpiresAt.Sub(now).Seconds()), 1)
	mk := func(name, value string) *http.Cookie {
		// #nosec G124 -- Secure/HttpOnly/SameSite come from configuration, which
		// rejects Secure=false or HttpOnly=false outside APP_ENV=local.
		return &http.Cookie{
			Name:     name,
			Value:    value,
			Domain:   o.Domain,
			Path:     path,
			Expires:  s.ExpiresAt,
			MaxAge:   maxAge,
			Secure:   o.Secure,
			HttpOnly: o.HTTPOnly,
			SameSite: o.SameSite,
		}
	}
	out := []*http.Cookie{
		mk(CookiePolicy, s.Cookies.Policy),
		mk(CookieSignature, s.Cookies.Signature),
		mk(CookieKeyPairID, s.Cookies.KeyPairID),
	}
	if s.Cookies.HashAlgorithm != "" {
		out = append(out, mk(CookieHashAlgorithm, s.Cookies.HashAlgorithm))
	}
	return out
}

func decodeStrict(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("cloudfront: decode policy JSON: %w", err)
	}
	return nil
}
