package cloudfront

import (
	"crypto"
	"crypto/rsa"
	"crypto/sha1" // #nosec G505 -- test verification of the SHA1 mode
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	awssign "github.com/aws/aws-sdk-go-v2/feature/cloudfront/sign"

	"media-api/internal/testutil"
)

const testDomain = testutil.CFDomain

func newTestSigner(t *testing.T, hash HashAlgorithm) *Signer {
	t.Helper()
	s, err := NewSigner(testutil.CFKeyPairID, testutil.CloudFrontKey(t), hash)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func newTestIssuer(t *testing.T, hash HashAlgorithm, now time.Time) *Issuer {
	t.Helper()
	i, err := NewIssuer(newTestSigner(t, hash), IssuerOptions{Domain: testDomain, PathPrefix: "media", TTL: 5 * time.Minute, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	return i
}

func TestEncodeBase64Substitutions(t *testing.T) {
	// 0xfb 0xff produces "+/8=" in standard Base64: covers all three
	// substituted characters.
	got := EncodeBase64([]byte{0xfb, 0xff})
	if want := base64.StdEncoding.EncodeToString([]byte{0xfb, 0xff}); want != "+/8=" {
		t.Fatalf("test vector assumption broken: %q", want)
	}
	if got != "-~8_" {
		t.Fatalf("EncodeBase64 = %q, want %q", got, "-~8_")
	}
	if strings.ContainsAny(EncodeBase64([]byte("any?>>?string~~with//bytes\xff\xfe")), "+/=") {
		t.Fatal("encoded output must not contain + / =")
	}
	dec, err := DecodeBase64(got)
	if err != nil || string(dec) != "\xfb\xff" {
		t.Fatalf("round trip failed: %v %x", err, dec)
	}
}

// The example CloudFront-Policy value from the AWS CloudFront Developer
// Guide ("Set signed cookies using a custom policy", example 1) must
// round-trip through our decoder and encoder unchanged.
func TestBase64MatchesAWSDocumentationExample(t *testing.T) {
	const docPolicy = "eyJTdGF0ZW1lbnQiOlt7IlJlc291cmNlIjoiaHR0cDovL2QxMTExMTFhYmNkZWY4LmNsb3VkZnJvbnQubmV0L2dhbWVfZG93bmxvYWQuemlwIiwiQ29uZGl0aW9uIjp7IklwQWRkcmVzcyI6eyJBV1M6U291cmNlSXAiOiIxOTIuMC4yLjAvMjQifSwiRGF0ZUxlc3NUaGFuIjp7IkFXUzpFcG9jaFRpbWUiOjE0MjY1MDAwMDB9fX1dfQ__"
	raw, err := DecodeBase64(docPolicy)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"Statement":[{"Resource":"http://d111111abcdef8.cloudfront.net/game_download.zip","Condition":{"IpAddress":{"AWS:SourceIp":"192.0.2.0/24"},"DateLessThan":{"AWS:EpochTime":1426500000}}}]}`
	if string(raw) != want {
		t.Fatalf("decoded doc policy = %s", raw)
	}
	if EncodeBase64(raw) != docPolicy {
		t.Fatal("re-encoding the AWS documentation example did not reproduce it")
	}
}

func TestPolicyCanonicalJSON(t *testing.T) {
	exp := time.Unix(1767290400, 0)
	p, err := NewPolicy("https://"+testDomain+"/media/vid-1/*", exp)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := p.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	want := `{"Statement":[{"Resource":"https://d3afz8xjcbz2in.cloudfront.net/media/vid-1/*","Condition":{"DateLessThan":{"AWS:EpochTime":1767290400}}}]}`
	if string(raw) != want {
		t.Fatalf("policy JSON\n got: %s\nwant: %s", raw, want)
	}
	if regexp.MustCompile(`\s`).Match(raw) {
		t.Fatal("policy must contain no whitespace")
	}
	// '&' must not be HTML-escaped.
	p2, _ := NewPolicy("https://"+testDomain+"/a?x=1&y=2", exp)
	raw2, _ := p2.Marshal()
	if !strings.Contains(string(raw2), "x=1&y=2") {
		t.Fatalf("query string escaped: %s", raw2)
	}
}

func TestNewPolicyValidation(t *testing.T) {
	exp := time.Now().Add(time.Hour)
	for _, r := range []string{"", "ftp://x/y", "d3afz8xjcbz2in.cloudfront.net/media/*", "https://host/ä", "https://host/a b", "https://host/\n"} {
		if _, err := NewPolicy(r, exp); err == nil {
			t.Errorf("NewPolicy(%q) accepted", r)
		}
	}
	if _, err := NewPolicy("https://h/x", time.Unix(0, 0)); err == nil {
		t.Error("zero expiry accepted")
	}
}

func TestSignAndVerify(t *testing.T) {
	for _, alg := range []HashAlgorithm{HashSHA1, HashSHA256} {
		t.Run(string(alg), func(t *testing.T) {
			s := newTestSigner(t, alg)
			exp := time.Unix(1900000000, 0)
			p, _ := NewPolicy("https://"+testDomain+"/media/vid-1/*", exp)
			c, err := s.Sign(p)
			if err != nil {
				t.Fatal(err)
			}
			if c.KeyPairID != testutil.CFKeyPairID {
				t.Fatalf("key pair id = %q", c.KeyPairID)
			}
			if !c.Expires.Equal(exp) {
				t.Fatalf("expires = %v", c.Expires)
			}
			wantHashCookie := ""
			if alg == HashSHA256 {
				wantHashCookie = "SHA256"
			}
			if c.HashAlgorithm != wantHashCookie {
				t.Fatalf("hash algorithm cookie = %q, want %q", c.HashAlgorithm, wantHashCookie)
			}
			for _, v := range []string{c.Policy, c.Signature} {
				if strings.ContainsAny(v, "+/=") {
					t.Fatalf("value contains unsubstituted base64 characters: %s", v)
				}
			}

			// Independent verification using only crypto/rsa and the
			// public key, mirroring what CloudFront does.
			rawPolicy, _ := DecodeBase64(c.Policy)
			sig, _ := DecodeBase64(c.Signature)
			var digest []byte
			var h crypto.Hash
			if alg == HashSHA256 {
				d := sha256.Sum256(rawPolicy)
				digest, h = d[:], crypto.SHA256
			} else {
				d := sha1.Sum(rawPolicy) // #nosec G401 -- verifying SHA1 mode
				digest, h = d[:], crypto.SHA1
			}
			if err := rsa.VerifyPKCS1v15(&testutil.CloudFrontKey(t).PublicKey, h, digest, sig); err != nil {
				t.Fatalf("independent verification failed: %v", err)
			}

			got, err := Verify(s.PublicKey(), c)
			if err != nil {
				t.Fatal(err)
			}
			if got.Statement[0].Resource != p.Statement[0].Resource {
				t.Fatal("verified policy resource mismatch")
			}
		})
	}
}

func TestVerifyRejectsTampering(t *testing.T) {
	s := newTestSigner(t, HashSHA256)
	p, _ := NewPolicy("https://"+testDomain+"/media/vid-1/*", time.Unix(1900000000, 0))
	c, _ := s.Sign(p)

	// Swap in a policy for a different media path, keep old signature.
	p2, _ := NewPolicy("https://"+testDomain+"/media/vid-2/*", time.Unix(1900000000, 0))
	raw2, _ := p2.Marshal()
	tampered := c
	tampered.Policy = EncodeBase64(raw2)
	if _, err := Verify(s.PublicKey(), tampered); err == nil {
		t.Fatal("tampered policy verified")
	}
	// Wrong public key.
	if _, err := Verify(&testutil.AltKey(t).PublicKey, c); err == nil {
		t.Fatal("verified with wrong key")
	}
	// Wrong hash algorithm declaration.
	wrongAlg := c
	wrongAlg.HashAlgorithm = ""
	if _, err := Verify(s.PublicKey(), wrongAlg); err == nil {
		t.Fatal("verified with wrong hash algorithm")
	}
	// Garbage encodings.
	if _, err := Verify(s.PublicKey(), SignedCookies{Policy: "!!", Signature: c.Signature}); err == nil {
		t.Fatal("garbage policy accepted")
	}
	if _, err := Verify(s.PublicKey(), SignedCookies{Policy: c.Policy, Signature: "!!"}); err == nil {
		t.Fatal("garbage signature accepted")
	}
}

// Cross-check against the official AWS SDK for Go v2 CloudFront signer.
// RSA PKCS#1 v1.5 signatures are deterministic, so for the same key,
// policy and hash the outputs must be byte-identical.
func TestMatchesOfficialAWSSDKSigner(t *testing.T) {
	key := testutil.CloudFrontKey(t)
	exp := time.Unix(1900000000, 0)
	resource := "https://" + testDomain + "/media/vid-alice-001/*"

	for _, tc := range []struct {
		ours HashAlgorithm
		sdk  awssign.HashAlgorithm
	}{{HashSHA1, awssign.HashSHA1}, {HashSHA256, awssign.HashSHA256}} {
		t.Run(string(tc.ours), func(t *testing.T) {
			p, _ := NewPolicy(resource, exp)
			ours, err := newTestSigner(t, tc.ours).Sign(p)
			if err != nil {
				t.Fatal(err)
			}

			sdkSigner := awssign.NewCookieSigner(testutil.CFKeyPairID, key)
			sdkSigner.HashAlg = tc.sdk
			sdkCookies, err := sdkSigner.SignWithPolicy(&awssign.Policy{Statements: []awssign.Statement{{
				Resource:  resource,
				Condition: awssign.Condition{DateLessThan: awssign.NewAWSEpochTime(exp)},
			}}})
			if err != nil {
				t.Fatal(err)
			}
			sdk := map[string]string{}
			for _, c := range sdkCookies {
				sdk[c.Name] = c.Value
			}
			if sdk[CookiePolicy] != ours.Policy {
				t.Errorf("policy mismatch\n ours: %s\n  sdk: %s", ours.Policy, sdk[CookiePolicy])
			}
			if sdk[CookieSignature] != ours.Signature {
				t.Errorf("signature mismatch")
			}
			if sdk[CookieKeyPairID] != ours.KeyPairID {
				t.Errorf("key pair id mismatch")
			}
			if sdk[CookieHashAlgorithm] != ours.HashAlgorithm && !(tc.ours == HashSHA1 && sdk[CookieHashAlgorithm] == "SHA1") {
				t.Errorf("hash algorithm cookie mismatch: ours %q sdk %q", ours.HashAlgorithm, sdk[CookieHashAlgorithm])
			}
		})
	}
}

func TestNewSignerValidation(t *testing.T) {
	key := testutil.CloudFrontKey(t)
	small, err := rsa.GenerateKey(testReader{}, 1024)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		id   string
		key  *rsa.PrivateKey
		hash HashAlgorithm
	}{
		{"bad id", "lowercase", key, HashSHA1},
		{"key group uuid", "6f4c3c1e-1111-2222-3333-444455556666", key, HashSHA1},
		{"nil key", testutil.CFKeyPairID, nil, HashSHA1},
		{"small key", testutil.CFKeyPairID, small, HashSHA1},
		{"bad hash", testutil.CFKeyPairID, key, "MD5"},
	}
	for _, c := range cases {
		if _, err := NewSigner(c.id, c.key, c.hash); err == nil {
			t.Errorf("%s: accepted", c.name)
		}
	}
	if _, err := newTestSigner(t, HashSHA1).Sign(&Policy{}); err == nil {
		t.Error("empty policy signed")
	}
}

// cloudFrontMatch implements CloudFront's documented wildcard semantics
// ('*' = zero or more characters, '?' = exactly one) to demonstrate which
// URLs a policy resource authorizes.
func cloudFrontMatch(pattern, url string) bool {
	re := "^" + strings.NewReplacer(`\*`, ".*", `\?`, ".").Replace(regexp.QuoteMeta(pattern)) + "$"
	return regexp.MustCompile(re).MatchString(url)
}

func TestPolicyResourceCoversHLSChildrenOnly(t *testing.T) {
	iss := newTestIssuer(t, HashSHA256, time.Now())
	res, err := iss.MediaResource("vid-alice-001")
	if err != nil {
		t.Fatal(err)
	}
	if res != "https://d3afz8xjcbz2in.cloudfront.net/media/vid-alice-001/*" {
		t.Fatalf("resource = %s", res)
	}
	base := "https://" + testDomain + "/media/"
	allowed := []string{
		"vid-alice-001/master.m3u8",
		"vid-alice-001/720p/index.m3u8",
		"vid-alice-001/720p/segment-0001.ts",
		"vid-alice-001/1080p/index.m3u8",
		"vid-alice-001/1080p/segment-0001.ts",
		"vid-alice-001/1080p/init.mp4",
		"vid-alice-001/1080p/segment-0001.m4s",
		"vid-alice-001/subtitles/en.vtt",
		"vid-alice-001/subtitles/en/index.m3u8",
	}
	denied := []string{
		"vid-alice-0010/master.m3u8", // sibling with shared prefix
		"vid-alice-002/master.m3u8",
		"vid-bob-001/720p/segment-0001.ts",
		"vid-alice-001", // directory itself without trailing slash
	}
	for _, u := range allowed {
		if !cloudFrontMatch(res, base+u) {
			t.Errorf("policy should cover %s", u)
		}
	}
	for _, u := range denied {
		if cloudFrontMatch(res, base+u) {
			t.Errorf("policy must not cover %s", u)
		}
	}
	if cloudFrontMatch(res, "https://other.cloudfront.net/media/vid-alice-001/master.m3u8") {
		t.Error("policy must not cover another distribution")
	}
}

func TestIssuerRejectsUnsafeMediaIDs(t *testing.T) {
	iss := newTestIssuer(t, HashSHA256, time.Now())
	for _, id := range []string{"", "*", "a*", "a?", "../x", "a/b", "a.b", "a%2F", "a b", strings.Repeat("a", 65), "-lead"} {
		if _, err := iss.MediaResource(id); err == nil {
			t.Errorf("MediaResource(%q) accepted", id)
		}
		if _, err := iss.Issue(id, "master.m3u8"); err == nil {
			t.Errorf("Issue(%q) accepted", id)
		}
	}
	for _, mp := range []string{"", "../master.m3u8", "/master.m3u8", "master.txt", "a/../master.m3u8", "*.m3u8"} {
		if _, err := iss.Issue("vid-1", mp); err == nil {
			t.Errorf("Issue manifest %q accepted", mp)
		}
	}
}

func TestIssuerSessionAndExpiry(t *testing.T) {
	now := time.Date(2026, 11, 18, 12, 0, 0, 750_000_000, time.UTC)
	iss := newTestIssuer(t, HashSHA256, now)
	s, err := iss.Issue("vid-1", "hls/master.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	wantExp := time.Date(2026, 11, 18, 12, 5, 0, 0, time.UTC)
	if !s.ExpiresAt.Equal(wantExp) || !s.Cookies.Expires.Equal(wantExp) {
		t.Fatalf("expiry = %v / %v, want %v", s.ExpiresAt, s.Cookies.Expires, wantExp)
	}
	if s.PlaybackURL != "https://"+testDomain+"/media/vid-1/hls/master.m3u8" {
		t.Fatalf("playback url = %s", s.PlaybackURL)
	}
	p, err := Verify(&testutil.CloudFrontKey(t).PublicKey, s.Cookies)
	if err != nil {
		t.Fatal(err)
	}
	if p.Statement[0].Condition.DateLessThan.EpochTime != wantExp.Unix() {
		t.Fatal("policy epoch does not match session expiry")
	}
}

func TestNewIssuerValidation(t *testing.T) {
	s := newTestSigner(t, HashSHA1)
	bad := []IssuerOptions{
		{Domain: "", PathPrefix: "media", TTL: time.Hour},
		{Domain: "https://x", PathPrefix: "media", TTL: time.Hour},
		{Domain: testDomain, PathPrefix: "", TTL: time.Hour},
		{Domain: testDomain, PathPrefix: "me*dia", TTL: time.Hour},
		{Domain: testDomain, PathPrefix: "media", TTL: time.Second},
	}
	for i, o := range bad {
		if _, err := NewIssuer(s, o); err == nil {
			t.Errorf("case %d accepted", i)
		}
	}
	if _, err := NewIssuer(nil, IssuerOptions{Domain: testDomain, PathPrefix: "media", TTL: time.Hour}); err == nil {
		t.Error("nil signer accepted")
	}
}

func TestHTTPCookiesAttributes(t *testing.T) {
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	iss := newTestIssuer(t, HashSHA256, now)
	sess, _ := iss.Issue("vid-1", "master.m3u8")

	opts := CookieOptions{Domain: "example.com", PathTemplate: "/media/{mediaID}/", Secure: true, HTTPOnly: true, SameSite: http.SameSiteLaxMode}
	cookies := opts.HTTPCookies(sess, now)
	if len(cookies) != 4 {
		t.Fatalf("got %d cookies, want 4", len(cookies))
	}
	names := []string{CookiePolicy, CookieSignature, CookieKeyPairID, CookieHashAlgorithm}
	for i, c := range cookies {
		if c.Name != names[i] {
			t.Errorf("cookie %d name = %s", i, c.Name)
		}
		if c.Path != "/media/vid-1/" || c.Domain != "example.com" || !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode {
			t.Errorf("cookie %s attributes wrong: %+v", c.Name, c)
		}
		if !c.Expires.Equal(sess.ExpiresAt) || c.MaxAge != 300 {
			t.Errorf("cookie %s expiry wrong: %v maxAge=%d", c.Name, c.Expires, c.MaxAge)
		}
		if err := c.Valid(); err != nil {
			t.Errorf("cookie %s invalid: %v", c.Name, err)
		}
	}
	if cookies[2].Value != testutil.CFKeyPairID {
		t.Error("Key-Pair-Id cookie must be the public key ID")
	}
	hdr := cookies[0].String()
	for _, want := range []string{"Secure", "HttpOnly", "SameSite=Lax", "Domain=example.com", "Path=/media/vid-1/", "Max-Age=300"} {
		if !strings.Contains(hdr, want) {
			t.Errorf("Set-Cookie %q missing %q", hdr, want)
		}
	}

	// SHA-1 mode emits exactly the three classic cookies; empty path
	// template falls back to "/".
	sess1, _ := newTestIssuer(t, HashSHA1, now).Issue("vid-1", "master.m3u8")
	c1 := CookieOptions{}.HTTPCookies(sess1, now)
	if len(c1) != 3 || c1[0].Path != "/" {
		t.Fatalf("SHA1 cookies = %d, path %q", len(c1), c1[0].Path)
	}
}

// testReader is a deterministic (insecure) reader used only to generate a
// throwaway 1024-bit key for the "too small" test case quickly.
type testReader struct{}

func (testReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(i*31 + 7)
	}
	return len(p), nil
}
