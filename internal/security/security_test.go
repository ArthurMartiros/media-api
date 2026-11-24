package security_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"

	"media-api/internal/devauth"
	"media-api/internal/security"
	"media-api/internal/testutil"
)

func TestParseRSAPrivateKeyPEMFormats(t *testing.T) {
	key := testutil.CloudFrontKey(t)
	pkcs8, err := devauth.EncodePKCS8PEM(key)
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{"PKCS1": devauth.EncodePKCS1PEM(key), "PKCS8": pkcs8} {
		got, err := security.ParseRSAPrivateKeyPEM(data)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !got.Equal(key) {
			t.Fatalf("%s: parsed key differs", name)
		}
	}
}

func TestParseRSAPrivateKeyPEMRejects(t *testing.T) {
	ec, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ecDER, _ := x509.MarshalPKCS8PrivateKey(ec)
	pub, _ := devauth.EncodePublicPEM(&testutil.CloudFrontKey(t).PublicKey)
	cases := map[string][]byte{
		"empty":           nil,
		"garbage":         []byte("not a pem"),
		"public key":      pub,
		"ec key":          pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: ecDER}),
		"corrupt pkcs1":   pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: []byte{1, 2, 3}}),
		"corrupt pkcs8":   pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte{1, 2, 3}}),
		"encrypted pkcs8": pem.EncodeToMemory(&pem.Block{Type: "ENCRYPTED PRIVATE KEY", Bytes: []byte{1}}),
		"legacy encrypted": pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Headers: map[string]string{
			"Proc-Type": "4,ENCRYPTED", "DEK-Info": "AES-128-CBC,00"}, Bytes: []byte{1}}),
	}
	for name, data := range cases {
		_, err := security.ParseRSAPrivateKeyPEM(data)
		if !errors.Is(err, security.ErrInvalidPrivateKey) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestParseRejectsSmallKeys(t *testing.T) {
	// Construct a PKCS#1 block from a 1024-bit key (generated on demand).
	small, err := devauth.GenerateRSAKey(1024)
	if err != nil {
		t.Skip("1024-bit key generation unsupported:", err)
	}
	_, err = security.ParseRSAPrivateKeyPEM(devauth.EncodePKCS1PEM(small))
	if err == nil || !strings.Contains(err.Error(), "minimum") {
		t.Fatalf("small key accepted: %v", err)
	}
}

func TestErrorsNeverContainKeyMaterial(t *testing.T) {
	data := devauth.EncodePKCS1PEM(testutil.CloudFrontKey(t))
	broken := append([]byte{}, data...)
	broken[100] ^= 0xff // corrupt base64 body
	_, err := security.ParseRSAPrivateKeyPEM(broken)
	if err == nil {
		t.Skip("corruption did not break parsing")
	}
	body := strings.Split(string(data), "\n")[1]
	if strings.Contains(err.Error(), body[:20]) {
		t.Fatal("error message contains key material")
	}
}

func TestFileKeyProvider(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "key.pem")
	if err := os.WriteFile(path, devauth.EncodePKCS1PEM(testutil.CloudFrontKey(t)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (security.FileKeyProvider{Path: path}).PrivateKey(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := (security.FileKeyProvider{Path: filepath.Join(dir, "missing.pem")}).PrivateKey(context.Background()); err == nil {
		t.Fatal("missing file accepted")
	}
	big := filepath.Join(dir, "big.pem")
	_ = os.WriteFile(big, make([]byte, 70<<10), 0o600)
	if _, err := (security.FileKeyProvider{Path: big}).PrivateKey(context.Background()); !errors.Is(err, security.ErrInvalidPrivateKey) {
		t.Fatalf("oversized file: %v", err)
	}
}

type fakeSecrets struct {
	out *secretsmanager.GetSecretValueOutput
	err error
	id  string
}

func (f *fakeSecrets) GetSecretValue(_ context.Context, in *secretsmanager.GetSecretValueInput, _ ...func(*secretsmanager.Options)) (*secretsmanager.GetSecretValueOutput, error) {
	f.id = *in.SecretId
	return f.out, f.err
}

func TestSecretsManagerKeyProvider(t *testing.T) {
	pemStr := string(devauth.EncodePKCS1PEM(testutil.CloudFrontKey(t)))
	ctx := context.Background()

	f := &fakeSecrets{out: &secretsmanager.GetSecretValueOutput{SecretString: &pemStr}}
	if _, err := (security.SecretsManagerKeyProvider{Client: f, SecretID: "cf-key"}).PrivateKey(ctx); err != nil {
		t.Fatal(err)
	}
	if f.id != "cf-key" {
		t.Fatalf("secret id = %q", f.id)
	}
	fb := &fakeSecrets{out: &secretsmanager.GetSecretValueOutput{SecretBinary: []byte(pemStr)}}
	if _, err := (security.SecretsManagerKeyProvider{Client: fb, SecretID: "cf-key"}).PrivateKey(ctx); err != nil {
		t.Fatal("binary secret:", err)
	}
	for name, p := range map[string]security.SecretsManagerKeyProvider{
		"unconfigured": {},
		"aws error":    {Client: &fakeSecrets{err: errors.New("AccessDenied")}, SecretID: "x"},
		"empty secret": {Client: &fakeSecrets{out: &secretsmanager.GetSecretValueOutput{}}, SecretID: "x"},
		"too large":    {Client: &fakeSecrets{out: &secretsmanager.GetSecretValueOutput{SecretBinary: make([]byte, 70<<10)}}, SecretID: "x"},
	} {
		if _, err := p.PrivateKey(ctx); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestValidMediaID(t *testing.T) {
	good := []string{"a", "vid-alice-001", "ABC_123", strings.Repeat("a", 64)}
	bad := []string{"", "-a", "_a", "a.b", "a/b", "../a", "a*", "a?", "a%2F", "a b", "a;b", "ä", strings.Repeat("a", 65), "a\n"}
	for _, id := range good {
		if !security.ValidMediaID(id) {
			t.Errorf("%q rejected", id)
		}
	}
	for _, id := range bad {
		if security.ValidMediaID(id) {
			t.Errorf("%q accepted", id)
		}
	}
}

func TestValidManifestPath(t *testing.T) {
	good := []string{"master.m3u8", "hls/master.m3u8", "a/b/c.m3u8"}
	bad := []string{"", "master.ts", "/master.m3u8", "../master.m3u8", "a/../master.m3u8", "./master.m3u8", "a//master.m3u8", "*.m3u8", "a b.m3u8", "..m3u8"}
	for _, p := range good {
		if !security.ValidManifestPath(p) {
			t.Errorf("%q rejected", p)
		}
	}
	for _, p := range bad {
		if security.ValidManifestPath(p) {
			t.Errorf("%q accepted", p)
		}
	}
}

func TestValidObjectKey(t *testing.T) {
	good := []string{"uploads/vid-1/source.mp4", "source.mov", "a/b/c_d-e.f", strings.Repeat("a", 255)}
	bad := []string{
		"", "/uploads/x.mp4", "uploads/", "uploads//x.mp4", "uploads/../x.mp4", "uploads/a..b",
		"./x", "uploads/.hidden", "uploads/*", "uploads/x?y", "up loads/x", "uploads/%2e", `uploads\x`,
		"uploads/é.mp4", strings.Repeat("a", 256), strings.Repeat("a/", 512) + "a",
	}
	for _, k := range good {
		if !security.ValidObjectKey(k) {
			t.Errorf("%q rejected", k)
		}
	}
	for _, k := range bad {
		if security.ValidObjectKey(k) {
			t.Errorf("%q accepted", k)
		}
	}
}
