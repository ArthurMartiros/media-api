package cloudfront

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	// #nosec G505 -- SHA-1 is CloudFront's default signed-cookie hash and is
	// only used when explicitly configured; SHA-256 is the default here.
	"crypto/sha1"
	"crypto/sha256"
	"errors"
	"fmt"
	"regexp"
	"time"
)

// HashAlgorithm selects the digest signed by RSA PKCS#1 v1.5.
type HashAlgorithm string

// Supported hash algorithms.
const (
	HashSHA1   HashAlgorithm = "SHA1"
	HashSHA256 HashAlgorithm = "SHA256"
)

// Cookie names defined by CloudFront.
const (
	CookiePolicy        = "CloudFront-Policy"
	CookieSignature     = "CloudFront-Signature"
	CookieKeyPairID     = "CloudFront-Key-Pair-Id"
	CookieHashAlgorithm = "CloudFront-Hash-Algorithm"
)

var keyPairIDPattern = regexp.MustCompile(`^[A-Z0-9]{8,64}$`)

// SignedCookies holds the values of the CloudFront signed cookies.
type SignedCookies struct {
	Policy    string // CloudFront-Policy
	Signature string // CloudFront-Signature
	KeyPairID string // CloudFront-Key-Pair-Id
	// HashAlgorithm is "SHA256" when CloudFront-Hash-Algorithm must be sent;
	// empty for SHA-1 (CloudFront's default, no cookie needed).
	HashAlgorithm string
	Expires       time.Time
}

// Signer signs CloudFront custom policies. It holds the private key in
// memory only and never exposes it.
type Signer struct {
	keyPairID string
	key       *rsa.PrivateKey
	hash      HashAlgorithm
}

// NewSigner validates its inputs and returns a Signer.
func NewSigner(keyPairID string, key *rsa.PrivateKey, hash HashAlgorithm) (*Signer, error) {
	if !keyPairIDPattern.MatchString(keyPairID) {
		return nil, errors.New("cloudfront: invalid public key ID")
	}
	if key == nil {
		return nil, errors.New("cloudfront: private key is required")
	}
	if key.N.BitLen() < 2048 {
		return nil, errors.New("cloudfront: RSA key must be at least 2048 bits")
	}
	if hash != HashSHA1 && hash != HashSHA256 {
		return nil, fmt.Errorf("cloudfront: unsupported hash algorithm %q", hash)
	}
	return &Signer{keyPairID: keyPairID, key: key, hash: hash}, nil
}

// PublicKey returns the public half of the signing key.
func (s *Signer) PublicKey() *rsa.PublicKey { return &s.key.PublicKey }

// Sign serializes, signs and encodes p.
func (s *Signer) Sign(p *Policy) (SignedCookies, error) {
	if p == nil || len(p.Statement) != 1 {
		return SignedCookies{}, errors.New("cloudfront: policy must contain exactly one statement")
	}
	raw, err := p.Marshal()
	if err != nil {
		return SignedCookies{}, err
	}
	digest, h := digestOf(raw, s.hash)
	sig, err := rsa.SignPKCS1v15(rand.Reader, s.key, h, digest)
	if err != nil {
		return SignedCookies{}, fmt.Errorf("cloudfront: sign policy: %w", err)
	}
	out := SignedCookies{
		Policy:    EncodeBase64(raw),
		Signature: EncodeBase64(sig),
		KeyPairID: s.keyPairID,
		Expires:   time.Unix(p.Statement[0].Condition.DateLessThan.EpochTime, 0).UTC(),
	}
	if s.hash == HashSHA256 {
		out.HashAlgorithm = string(HashSHA256)
	}
	return out, nil
}

// Verify checks signed cookie values against pub exactly as CloudFront
// does: decode the policy and signature, hash the policy bytes and verify
// the RSA PKCS#1 v1.5 signature. It returns the decoded policy.
func Verify(pub *rsa.PublicKey, c SignedCookies) (*Policy, error) {
	raw, err := DecodeBase64(c.Policy)
	if err != nil {
		return nil, fmt.Errorf("cloudfront: decode policy: %w", err)
	}
	sig, err := DecodeBase64(c.Signature)
	if err != nil {
		return nil, fmt.Errorf("cloudfront: decode signature: %w", err)
	}
	alg := HashSHA1
	if c.HashAlgorithm == string(HashSHA256) {
		alg = HashSHA256
	}
	digest, h := digestOf(raw, alg)
	if err := rsa.VerifyPKCS1v15(pub, h, digest, sig); err != nil {
		return nil, fmt.Errorf("cloudfront: signature verification failed: %w", err)
	}
	var p Policy
	if err := decodeStrict(raw, &p); err != nil {
		return nil, err
	}
	return &p, nil
}

func digestOf(data []byte, alg HashAlgorithm) ([]byte, crypto.Hash) {
	if alg == HashSHA256 {
		d := sha256.Sum256(data)
		return d[:], crypto.SHA256
	}
	d := sha1.Sum(data) // #nosec G401 -- CloudFront protocol requirement when SHA1 is configured.
	return d[:], crypto.SHA1
}
