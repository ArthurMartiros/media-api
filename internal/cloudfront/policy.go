// Package cloudfront implements Amazon CloudFront custom-policy signed
// cookies.
//
// The format follows the CloudFront Developer Guide, "Set signed cookies
// using a custom policy":
//
//  1. Build the policy JSON {"Statement":[{"Resource":...,"Condition":
//     {"DateLessThan":{"AWS:EpochTime":N}}}]} with all whitespace removed.
//  2. CloudFront-Policy = Base64(policy) with '+'→'-', '='→'_', '/'→'~'.
//  3. CloudFront-Signature = the same encoding of an RSA PKCS#1 v1.5
//     signature over the SHA-1 (default) or SHA-256 digest of the policy
//     bytes. SHA-256 requires the CloudFront-Hash-Algorithm=SHA256 cookie.
//  4. CloudFront-Key-Pair-Id = the CloudFront *public key ID* (not the key
//     group ID).
//
// Output is cross-checked byte-for-byte against the official
// github.com/aws/aws-sdk-go-v2/feature/cloudfront/sign package in tests.
package cloudfront

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
)

// Policy is a CloudFront custom policy. CloudFront accepts exactly one
// statement.
type Policy struct {
	Statement []Statement `json:"Statement"`
}

// Statement grants access to Resource until DateLessThan.
type Statement struct {
	Resource  string    `json:"Resource"`
	Condition Condition `json:"Condition"`
}

// Condition holds the policy conditions. Only DateLessThan is used: the
// expiry is the security boundary, and IP pinning (IpAddress) is avoided
// because it breaks IPv6 viewers and mobile network changes.
type Condition struct {
	DateLessThan EpochTime `json:"DateLessThan"`
}

// EpochTime serializes as {"AWS:EpochTime":<unix seconds>}.
type EpochTime struct {
	EpochTime int64 `json:"AWS:EpochTime"`
}

// NewPolicy builds a single-statement custom policy. resource must be an
// absolute http(s) URL using only ASCII characters.
func NewPolicy(resource string, expires time.Time) (*Policy, error) {
	if err := validateResource(resource); err != nil {
		return nil, err
	}
	if expires.Unix() <= 0 {
		return nil, errors.New("cloudfront: policy expiry must be set")
	}
	return &Policy{Statement: []Statement{{
		Resource:  resource,
		Condition: Condition{DateLessThan: EpochTime{EpochTime: expires.UTC().Unix()}},
	}}}, nil
}

// Marshal returns the canonical policy bytes that are both Base64-encoded
// into CloudFront-Policy and signed. encoding/json emits no insignificant
// whitespace; HTML escaping is disabled so '&' in query strings is not
// rewritten to &.
func (p *Policy) Marshal() ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(p); err != nil {
		return nil, fmt.Errorf("cloudfront: encode policy: %w", err)
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

func validateResource(r string) error {
	if !strings.HasPrefix(r, "https://") && !strings.HasPrefix(r, "http://") {
		return errors.New("cloudfront: resource must start with http:// or https://")
	}
	for _, c := range r {
		if c > unicode.MaxASCII || unicode.IsSpace(c) || unicode.IsControl(c) {
			return errors.New("cloudfront: resource must be printable ASCII without whitespace")
		}
	}
	return nil
}
