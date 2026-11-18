// Package security contains private-key loading and input-validation
// primitives shared across the application.
package security

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
)

// MinRSAKeyBits is the smallest RSA modulus accepted for CloudFront signing.
// CloudFront requires 2048-bit SSH-2 RSA keys.
const MinRSAKeyBits = 2048

// maxKeyFileBytes bounds how much is read from a key source.
const maxKeyFileBytes = 64 << 10

// ErrInvalidPrivateKey is returned for unusable key material. Error messages
// derived from it never include key bytes.
var ErrInvalidPrivateKey = errors.New("invalid RSA private key")

// PrivateKeyProvider supplies the RSA private key used for CloudFront
// signing. Implementations must never log or expose the key material.
type PrivateKeyProvider interface {
	PrivateKey(ctx context.Context) (*rsa.PrivateKey, error)
}

// ParseRSAPrivateKeyPEM parses a PEM encoded RSA private key in PKCS#1
// ("RSA PRIVATE KEY") or PKCS#8 ("PRIVATE KEY") form. Encrypted PEM blocks,
// non-RSA keys and keys smaller than MinRSAKeyBits are rejected.
func ParseRSAPrivateKeyPEM(data []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, fmt.Errorf("%w: no PEM block found", ErrInvalidPrivateKey)
	}
	if _, encrypted := block.Headers["Proc-Type"]; encrypted || block.Type == "ENCRYPTED PRIVATE KEY" {
		return nil, fmt.Errorf("%w: encrypted PEM keys are not supported", ErrInvalidPrivateKey)
	}

	var key *rsa.PrivateKey
	switch block.Type {
	case "RSA PRIVATE KEY":
		k, err := x509.ParsePKCS1PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("%w: malformed PKCS#1 key", ErrInvalidPrivateKey)
		}
		key = k
	case "PRIVATE KEY":
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("%w: malformed PKCS#8 key", ErrInvalidPrivateKey)
		}
		k, ok := parsed.(*rsa.PrivateKey)
		if !ok {
			return nil, fmt.Errorf("%w: PKCS#8 key is not RSA", ErrInvalidPrivateKey)
		}
		key = k
	default:
		return nil, fmt.Errorf("%w: unsupported PEM block type %q", ErrInvalidPrivateKey, block.Type)
	}

	if err := key.Validate(); err != nil {
		return nil, fmt.Errorf("%w: key validation failed", ErrInvalidPrivateKey)
	}
	if bits := key.N.BitLen(); bits < MinRSAKeyBits {
		return nil, fmt.Errorf("%w: key is %d bits, minimum is %d", ErrInvalidPrivateKey, bits, MinRSAKeyBits)
	}
	key.Precompute()
	return key, nil
}

// FileKeyProvider reads a PEM private key from the local filesystem, e.g. a
// read-only secret mounted into the container at runtime.
type FileKeyProvider struct {
	Path string
}

// PrivateKey implements PrivateKeyProvider.
func (p FileKeyProvider) PrivateKey(_ context.Context) (*rsa.PrivateKey, error) {
	// #nosec G304 -- the path is operator configuration, never request input.
	f, err := os.Open(filepath.Clean(p.Path))
	if err != nil {
		return nil, fmt.Errorf("open private key file: %w", err)
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, maxKeyFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read private key file: %w", err)
	}
	if len(data) > maxKeyFileBytes {
		return nil, fmt.Errorf("%w: key file too large", ErrInvalidPrivateKey)
	}
	return ParseRSAPrivateKeyPEM(data)
}

// SecretsManagerAPI is the subset of the AWS Secrets Manager client used by
// SecretsManagerKeyProvider. It allows tests to run without AWS access.
type SecretsManagerAPI interface {
	GetSecretValue(ctx context.Context, in *secretsmanager.GetSecretValueInput, optFns ...func(*secretsmanager.Options)) (*secretsmanager.GetSecretValueOutput, error)
}

// SecretsManagerKeyProvider retrieves a PEM private key stored as the
// SecretString (or SecretBinary) of an AWS Secrets Manager secret.
type SecretsManagerKeyProvider struct {
	Client   SecretsManagerAPI
	SecretID string
}

// PrivateKey implements PrivateKeyProvider.
func (p SecretsManagerKeyProvider) PrivateKey(ctx context.Context) (*rsa.PrivateKey, error) {
	if p.Client == nil || strings.TrimSpace(p.SecretID) == "" {
		return nil, errors.New("secrets manager key provider is not configured")
	}
	out, err := p.Client.GetSecretValue(ctx, &secretsmanager.GetSecretValueInput{SecretId: &p.SecretID})
	if err != nil {
		// The AWS error is safe to wrap: it never contains the secret value.
		return nil, fmt.Errorf("get secret value: %w", err)
	}
	var data []byte
	switch {
	case out.SecretString != nil:
		data = []byte(*out.SecretString)
	case len(out.SecretBinary) > 0:
		data = out.SecretBinary
	default:
		return nil, fmt.Errorf("%w: secret has no value", ErrInvalidPrivateKey)
	}
	if len(data) > maxKeyFileBytes {
		return nil, fmt.Errorf("%w: secret too large", ErrInvalidPrivateKey)
	}
	return ParseRSAPrivateKeyPEM(data)
}
