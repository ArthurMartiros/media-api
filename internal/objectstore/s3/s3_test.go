package s3

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"media-api/internal/config"
	"media-api/internal/objectstore"
)

// Fake credential values. None of them is a real AWS credential.
const (
	staticKeyID   = "STATICTESTKEYID"
	staticSecret  = "static-test-secret"
	envKeyID      = "ENVCHAINFAKEKEYID"
	envSecret     = "env-chain-fake-secret"
	envToken      = "env-chain-fake-session-token"
	processKeyID  = "PROCESSFAKEKEYID"
	profileKeyID  = "PROFILEFAKEKEYID"
	testBucket    = "media-bucket"
	testRegion    = "eu-central-1"
	testKey       = "uploads/vid-1/source.mp4"
	testLength    = int64(1234)
	testMediaType = "video/mp4"
)

// testNew builds a Store from S3 settings and a media prefix through the
// same path as New, without a full application configuration.
func testNew(ctx context.Context, c config.S3Config, mediaPrefix string) (*Store, error) {
	policy, err := objectstore.NewPolicy(c.UploadPrefix, mediaPrefix, c.UploadMaxBytes, c.AllowedContentTypes, c.UploadURLTTL)
	if err != nil {
		return nil, err
	}
	return newStore(ctx, c, policy)
}

func testS3Config(endpoint string) config.S3Config {
	return config.S3Config{
		Bucket: testBucket, Region: testRegion, UploadPrefix: "uploads", UploadURLTTL: 15 * time.Minute,
		UploadMaxBytes: 2 << 30, AllowedContentTypes: config.UploadContentTypes(), EndpointURL: endpoint,
	}
}

func testPolicy(t *testing.T) objectstore.Policy {
	t.Helper()
	c := testS3Config("")
	p, err := objectstore.NewPolicy(c.UploadPrefix, "media", c.UploadMaxBytes, c.AllowedContentTypes, c.UploadURLTTL)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// isolateAWSEnv removes every ambient AWS setting (including the
// developer's ~/.aws files) and returns a directory for test files.
func isolateAWSEnv(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, k := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_PROFILE",
		"AWS_DEFAULT_PROFILE", "AWS_REGION", "AWS_DEFAULT_REGION", "AWS_ENDPOINT_URL", "AWS_ENDPOINT_URL_S3",
		"AWS_WEB_IDENTITY_TOKEN_FILE", "AWS_ROLE_ARN", "AWS_CONTAINER_CREDENTIALS_RELATIVE_URI",
		"AWS_CONTAINER_CREDENTIALS_FULL_URI", "AWS_IGNORE_CONFIGURED_ENDPOINT_URLS"} {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(dir, "config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(dir, "credentials"))
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	return dir
}

func setEnvCredentials(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", envKeyID)
	t.Setenv("AWS_SECRET_ACCESS_KEY", envSecret)
	t.Setenv("AWS_SESSION_TOKEN", envToken)
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// staticStore is a Store on a real SDK client with static credentials and
// the default AWS endpoint resolution. Presigning is offline.
func staticStore(t *testing.T) *Store {
	t.Helper()
	cfg := aws.Config{Region: testRegion, Credentials: credentials.NewStaticCredentialsProvider(staticKeyID, staticSecret, "")}
	client := awss3.NewFromConfig(cfg, func(o *awss3.Options) {
		o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
	})
	s, err := NewWithClients(client, awss3.NewPresignClient(client), Bucket{Name: testBucket}, testPolicy(t))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func putRequest() objectstore.PutRequest {
	return objectstore.PutRequest{Key: testKey, ContentType: testMediaType, ContentLength: testLength}
}

func TestPresignPut(t *testing.T) {
	s := staticStore(t)
	before := time.Now().UTC().Truncate(time.Second)
	put, err := s.PresignPut(context.Background(), putRequest())
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(put.URL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if put.Method != http.MethodPut || u.Scheme != "https" || u.Host != testBucket+".s3."+testRegion+".amazonaws.com" || u.Path != "/"+testKey {
		t.Fatalf("method/URL = %s %s://%s%s", put.Method, u.Scheme, u.Host, u.Path)
	}
	if q.Get("X-Amz-Algorithm") != "AWS4-HMAC-SHA256" || q.Get("X-Amz-Expires") != "900" ||
		q.Get("X-Amz-SignedHeaders") != "content-length;content-type;host" || q.Get("X-Amz-Signature") == "" ||
		!strings.HasPrefix(q.Get("X-Amz-Credential"), staticKeyID+"/") || !strings.Contains(q.Get("X-Amz-Credential"), "/"+testRegion+"/s3/aws4_request") {
		t.Fatalf("query = %v", q)
	}
	for k := range q {
		lk := strings.ToLower(k)
		if strings.Contains(lk, "checksum") || lk == "x-amz-security-token" {
			t.Errorf("unexpected query parameter %s", k)
		}
	}
	if strings.Contains(put.URL, staticSecret) {
		t.Fatal("URL contains the secret access key")
	}
	if len(put.Headers) != 1 || put.Headers["Content-Type"] != testMediaType || put.ContentLength != testLength {
		t.Fatalf("headers = %v length = %d", put.Headers, put.ContentLength)
	}
	signedAt, _ := time.Parse("20060102T150405Z", q.Get("X-Amz-Date"))
	if !put.ExpiresAt.Equal(signedAt.Add(15*time.Minute)) || put.ExpiresAt.Before(before.Add(15*time.Minute)) {
		t.Fatalf("ExpiresAt %v, signed at %v", put.ExpiresAt, signedAt)
	}
}

// sigV4 independently recomputes the signature of a presigned S3 URL, using
// only the standard library, for the given header values (lowercase names).
func sigV4(t *testing.T, rawURL, method, secret string, headers map[string]string) (got, want string) {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	want = q.Get("X-Amz-Signature")
	q.Del("X-Amz-Signature")
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	esc := func(s string) string { return strings.ReplaceAll(url.QueryEscape(s), "+", "%20") }
	var cq []string
	for _, k := range keys {
		cq = append(cq, esc(k)+"="+esc(q.Get(k)))
	}
	signed := q.Get("X-Amz-SignedHeaders")
	var ch strings.Builder
	for _, h := range strings.Split(signed, ";") {
		ch.WriteString(h + ":" + strings.TrimSpace(headers[h]) + "\n")
	}
	canonical := strings.Join([]string{method, u.EscapedPath(), strings.Join(cq, "&"), ch.String(), signed, "UNSIGNED-PAYLOAD"}, "\n")
	sum := sha256.Sum256([]byte(canonical))
	_, scope, _ := strings.Cut(q.Get("X-Amz-Credential"), "/")
	sts := "AWS4-HMAC-SHA256\n" + q.Get("X-Amz-Date") + "\n" + scope + "\n" + hex.EncodeToString(sum[:])
	mac := func(key []byte, data string) []byte {
		h := hmac.New(sha256.New, key)
		h.Write([]byte(data))
		return h.Sum(nil)
	}
	parts := strings.Split(scope, "/") // date/region/service/aws4_request
	k := mac([]byte("AWS4"+secret), parts[0])
	k = mac(k, parts[1])
	k = mac(k, parts[2])
	k = mac(k, parts[3])
	return hex.EncodeToString(mac(k, sts)), want
}

// TestPresignSignatureBindsContentLengthAndType proves, by recomputing the
// SigV4 signature independently, that the presigned URL's signature covers
// the exact Content-Length and Content-Type: any other value (and any other
// object key) produces a different signature, which S3 rejects with
// SignatureDoesNotMatch.
func TestPresignSignatureBindsContentLengthAndType(t *testing.T) {
	put, err := staticStore(t).PresignPut(context.Background(), putRequest())
	if err != nil {
		t.Fatal(err)
	}
	host := testBucket + ".s3." + testRegion + ".amazonaws.com"
	signed := map[string]string{"host": host, "content-type": testMediaType, "content-length": "1234"}
	if got, want := sigV4(t, put.URL, http.MethodPut, staticSecret, signed); got != want {
		t.Fatalf("independent SigV4 verification failed: got %s, URL has %s", got, want)
	}
	for name, mutate := range map[string]func(h map[string]string){
		"content-length + 1": func(h map[string]string) { h["content-length"] = "1235" },
		"content-length - 1": func(h map[string]string) { h["content-length"] = "1233" },
		"content-type":       func(h map[string]string) { h["content-type"] = "text/html" },
		"host (bucket)":      func(h map[string]string) { h["host"] = "other-bucket.s3." + testRegion + ".amazonaws.com" },
	} {
		h := map[string]string{}
		for k, v := range signed {
			h[k] = v
		}
		mutate(h)
		if got, want := sigV4(t, put.URL, http.MethodPut, staticSecret, h); got == want {
			t.Errorf("%s: signature still matches; the value is not bound", name)
		}
	}
	other := strings.Replace(put.URL, "/vid-1/", "/vid-2/", 1)
	if got, want := sigV4(t, other, http.MethodPut, staticSecret, signed); got == want {
		t.Error("object key is not bound by the signature")
	}
	if got, want := sigV4(t, put.URL, http.MethodPost, staticSecret, signed); got == want {
		t.Error("method is not bound by the signature")
	}
}

type countingPresigner struct {
	mu    sync.Mutex
	calls int
	in    *awss3.PutObjectInput
	ttl   time.Duration
	out   *v4.PresignedHTTPRequest
	err   error
}

func (p *countingPresigner) PresignPutObject(_ context.Context, in *awss3.PutObjectInput, optFns ...func(*awss3.PresignOptions)) (*v4.PresignedHTTPRequest, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	p.in = in
	var o awss3.PresignOptions
	for _, fn := range optFns {
		fn(&o)
	}
	p.ttl = o.Expires
	return p.out, p.err
}

type fakeHead struct {
	mu    sync.Mutex
	calls int
	in    *awss3.HeadObjectInput
	out   *awss3.HeadObjectOutput
	err   error
}

func (h *fakeHead) HeadObject(_ context.Context, in *awss3.HeadObjectInput, _ ...func(*awss3.Options)) (*awss3.HeadObjectOutput, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls++
	h.in = in
	return h.out, h.err
}

func goodPresignOutput() *v4.PresignedHTTPRequest {
	return &v4.PresignedHTTPRequest{
		Method: http.MethodPut,
		URL: "https://" + testBucket + ".s3." + testRegion + ".amazonaws.com/" + testKey +
			"?X-Amz-Date=20261124T100000Z&X-Amz-Expires=900&X-Amz-SignedHeaders=content-length%3Bcontent-type%3Bhost&X-Amz-Signature=abc",
		SignedHeader: http.Header{"Content-Type": {testMediaType}, "Content-Length": {"1234"}, "Host": {"h"}},
	}
}

func TestPresignPassesPolicyAndInputs(t *testing.T) {
	p := &countingPresigner{out: goodPresignOutput()}
	s, _ := NewWithClients(&fakeHead{}, p, Bucket{Name: testBucket}, testPolicy(t))
	put, err := s.PresignPut(context.Background(), putRequest())
	if err != nil {
		t.Fatal(err)
	}
	if aws.ToString(p.in.Bucket) != testBucket || aws.ToString(p.in.Key) != testKey || aws.ToString(p.in.ContentType) != testMediaType ||
		aws.ToInt64(p.in.ContentLength) != testLength || p.ttl != 15*time.Minute {
		t.Fatalf("SDK input = %+v ttl %v", p.in, p.ttl)
	}
	if !put.ExpiresAt.Equal(time.Date(2026, 11, 24, 10, 15, 0, 0, time.UTC)) {
		t.Fatalf("ExpiresAt = %v", put.ExpiresAt)
	}
	if _, ok := put.Headers["Host"]; ok {
		t.Fatal("Host returned as a header to send")
	}
}

func TestPresignValidatesBeforeSigning(t *testing.T) {
	p := &countingPresigner{out: goodPresignOutput()}
	s, _ := NewWithClients(&fakeHead{}, p, Bucket{Name: testBucket}, testPolicy(t))
	for name, req := range map[string]objectstore.PutRequest{
		"arbitrary key":   {Key: "anything/at/all.mp4", ContentType: testMediaType, ContentLength: 1},
		"served path":     {Key: "media/vid-1/master.m3u8", ContentType: testMediaType, ContentLength: 1},
		"traversal":       {Key: "uploads/../media/vid-1/source.mp4", ContentType: testMediaType, ContentLength: 1},
		"type mismatch":   {Key: testKey, ContentType: "video/webm", ContentLength: 1},
		"disallowed type": {Key: testKey, ContentType: "text/html", ContentLength: 1},
		"empty":           {Key: testKey, ContentType: testMediaType, ContentLength: 0},
		"too large":       {Key: testKey, ContentType: testMediaType, ContentLength: 2<<30 + 1},
	} {
		if _, err := s.PresignPut(context.Background(), req); !errors.Is(err, objectstore.ErrInvalidKey) && !errors.Is(err, objectstore.ErrInvalidRequest) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.PresignPut(ctx, putRequest()); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
	if p.calls != 0 {
		t.Fatalf("presigner called %d times for invalid requests", p.calls)
	}
}

func TestPresignRejectsUnexpectedSDKOutput(t *testing.T) {
	cases := map[string]func(o *v4.PresignedHTTPRequest){
		"wrong method": func(o *v4.PresignedHTTPRequest) { o.Method = http.MethodPost },
		"content-length unsigned": func(o *v4.PresignedHTTPRequest) {
			o.URL = strings.Replace(o.URL, "content-length%3B", "", 1)
		},
		"content-type unsigned": func(o *v4.PresignedHTTPRequest) { o.URL = strings.Replace(o.URL, "content-type%3B", "", 1) },
		"other object":          func(o *v4.PresignedHTTPRequest) { o.URL = strings.Replace(o.URL, "vid-1", "vid-2", 1) },
		"other bucket path":     func(o *v4.PresignedHTTPRequest) { o.URL = strings.Replace(o.URL, ".com/", ".com/other/", 1) },
		"wrong expiry": func(o *v4.PresignedHTTPRequest) {
			o.URL = strings.Replace(o.URL, "X-Amz-Expires=900", "X-Amz-Expires=604800", 1)
		},
		"no signing time": func(o *v4.PresignedHTTPRequest) {
			o.URL = strings.Replace(o.URL, "X-Amz-Date=20261124T100000Z&", "", 1)
		},
		"signed length differs": func(o *v4.PresignedHTTPRequest) { o.SignedHeader.Set("Content-Length", "999") },
		"signed type differs":   func(o *v4.PresignedHTTPRequest) { o.SignedHeader.Set("Content-Type", "text/html") },
		"malformed URL":         func(o *v4.PresignedHTTPRequest) { o.URL = "::" },
	}
	for name, mutate := range cases {
		out := goodPresignOutput()
		mutate(out)
		s, _ := NewWithClients(&fakeHead{}, &countingPresigner{out: out}, Bucket{Name: testBucket}, testPolicy(t))
		_, err := s.PresignPut(context.Background(), putRequest())
		if err == nil || !strings.Contains(err.Error(), "presigned request rejected") {
			t.Errorf("%s: err = %v", name, err)
		}
		if err != nil && strings.Contains(err.Error(), "X-Amz-Signature") {
			t.Errorf("%s: error leaks the URL: %v", name, err)
		}
	}
	s, _ := NewWithClients(&fakeHead{}, &countingPresigner{out: nil}, Bucket{Name: testBucket}, testPolicy(t))
	if _, err := s.PresignPut(context.Background(), putRequest()); err == nil {
		t.Error("nil SDK output accepted")
	}
	s, _ = NewWithClients(&fakeHead{}, &countingPresigner{err: errors.New("no credentials")}, Bucket{Name: testBucket}, testPolicy(t))
	if _, err := s.PresignPut(context.Background(), putRequest()); err == nil || !strings.Contains(err.Error(), "presign upload") {
		t.Errorf("SDK error: %v", err)
	}
}

func TestHeadMapping(t *testing.T) {
	modified := time.Date(2026, 11, 24, 9, 30, 0, 0, time.FixedZone("CET", 3600))
	h := &fakeHead{out: &awss3.HeadObjectOutput{
		ContentLength: aws.Int64(testLength), ContentType: aws.String(testMediaType), ETag: aws.String(`"abc123"`),
		VersionId: aws.String("3HL4kqtJlcpXroDTDmJ+rmSpXd3dIbrHY"), LastModified: &modified,
	}}
	s, _ := NewWithClients(h, &countingPresigner{}, Bucket{Name: testBucket}, testPolicy(t))
	got, err := s.Head(context.Background(), testKey)
	want := objectstore.ObjectInfo{Key: testKey, Size: testLength, ContentType: testMediaType, ETag: `"abc123"`,
		VersionID: "3HL4kqtJlcpXroDTDmJ+rmSpXd3dIbrHY", LastModified: modified.UTC()}
	if err != nil || got != want || got.LastModified.Location() != time.UTC {
		t.Fatalf("head = %+v %v", got, err)
	}
	if aws.ToString(h.in.Bucket) != testBucket || aws.ToString(h.in.Key) != testKey || h.in.VersionId != nil {
		t.Fatalf("SDK input = %+v", h.in)
	}

	h.out = &awss3.HeadObjectOutput{ContentLength: aws.Int64(1), VersionId: aws.String("null")}
	if got, err := s.Head(context.Background(), testKey); err != nil || got.VersionID != "" || got.ContentType != "" || !got.LastModified.IsZero() {
		t.Fatalf("unversioned = %+v %v", got, err)
	}
	h.out = &awss3.HeadObjectOutput{}
	if _, err := s.Head(context.Background(), testKey); err == nil {
		t.Fatal("missing content length accepted")
	}
	h.out = nil
	if _, err := s.Head(context.Background(), testKey); err == nil {
		t.Fatal("nil output accepted")
	}
}

func responseError(status int) error {
	return &awshttp.ResponseError{ResponseError: &smithyhttp.ResponseError{
		Response: &smithyhttp.Response{Response: &http.Response{StatusCode: status}},
		Err:      errors.New("api error"),
	}, RequestID: "REQ123"}
}

func TestHeadErrors(t *testing.T) {
	cases := map[string]struct {
		err  error
		want error
	}{
		"typed not found":  {&types.NotFound{}, objectstore.ErrNotFound},
		"http 404":         {responseError(http.StatusNotFound), objectstore.ErrNotFound},
		"http 403":         {responseError(http.StatusForbidden), objectstore.ErrAccessDenied},
		"context canceled": {context.Canceled, nil},
	}
	for name, c := range cases {
		h := &fakeHead{err: c.err}
		s, _ := NewWithClients(h, &countingPresigner{}, Bucket{Name: testBucket}, testPolicy(t))
		_, err := s.Head(context.Background(), testKey)
		if c.want != nil && !errors.Is(err, c.want) {
			t.Errorf("%s: err = %v, want %v", name, err, c.want)
		}
		if c.want == nil && (err == nil || errors.Is(err, objectstore.ErrNotFound)) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	s, _ := NewWithClients(&fakeHead{err: responseError(http.StatusInternalServerError)}, &countingPresigner{}, Bucket{Name: testBucket}, testPolicy(t))
	_, err := s.Head(context.Background(), testKey)
	if err == nil || errors.Is(err, objectstore.ErrNotFound) || errors.Is(err, objectstore.ErrAccessDenied) || !strings.Contains(err.Error(), "500") {
		t.Fatalf("server error: %v", err)
	}

	// Invalid keys never reach S3; cancelled contexts are reported as such.
	h := &fakeHead{out: &awss3.HeadObjectOutput{ContentLength: aws.Int64(1)}}
	s, _ = NewWithClients(h, &countingPresigner{}, Bucket{Name: testBucket}, testPolicy(t))
	for _, k := range []string{"", "media/vid-1/master.m3u8", "uploads/vid-1/../x/source.mp4", "uploads/vid-1/source.exe", "/uploads/vid-1/source.mp4"} {
		if _, err := s.Head(context.Background(), k); !errors.Is(err, objectstore.ErrInvalidKey) {
			t.Errorf("Head(%q): %v", k, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Head(ctx, testKey); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
	if h.calls != 0 {
		t.Fatalf("S3 called %d times for rejected requests", h.calls)
	}
}

// recorder is a minimal S3-compatible endpoint that answers HeadObject and
// records the credentials each request was signed with.
type recorder struct {
	mu      sync.Mutex
	auth    []string
	headers []http.Header
	paths   []string
	status  int
}

func (r *recorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	r.auth = append(r.auth, req.Header.Get("Authorization"))
	r.headers = append(r.headers, req.Header.Clone())
	r.paths = append(r.paths, req.URL.Path)
	status := r.status
	r.mu.Unlock()
	if status != http.StatusOK {
		w.WriteHeader(status)
		return
	}
	w.Header().Set("Content-Length", "1234")
	w.Header().Set("Content-Type", testMediaType)
	w.Header().Set("ETag", `"etag-1"`)
	w.Header().Set("x-amz-version-id", "version-1")
	w.Header().Set("Last-Modified", "Tue, 24 Nov 2026 09:30:00 GMT")
	w.WriteHeader(http.StatusOK)
}

func TestCustomEndpointUsesDummyCredentials(t *testing.T) {
	dir := isolateAWSEnv(t)
	// Every ambient credential source holds a (fake) credential that must
	// never be used with a custom endpoint.
	setEnvCredentials(t)
	writeFile(t, filepath.Join(dir, "credentials"), "[default]\naws_access_key_id = "+profileKeyID+"\naws_secret_access_key = x\n")
	t.Setenv("AWS_PROFILE", "default")

	rec := &recorder{status: http.StatusOK}
	srv := httptest.NewServer(rec)
	defer srv.Close()

	s, err := testNew(context.Background(), testS3Config(srv.URL), "media")
	if err != nil {
		t.Fatal(err)
	}
	put, err := s.PresignPut(context.Background(), putRequest())
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(put.URL)
	q := u.Query()
	srvURL, _ := url.Parse(srv.URL)
	if u.Host != srvURL.Host || u.Path != "/"+testBucket+"/"+testKey {
		t.Fatalf("custom endpoint URL = %s%s", u.Host, u.Path)
	}
	if !strings.HasPrefix(q.Get("X-Amz-Credential"), DummyAccessKeyID+"/") || q.Has("X-Amz-Security-Token") {
		t.Fatalf("presigned with non-dummy credentials: %v", q)
	}

	info, err := s.Head(context.Background(), testKey)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size != 1234 || info.ContentType != testMediaType || info.ETag != `"etag-1"` || info.VersionID != "version-1" ||
		!info.LastModified.Equal(time.Date(2026, 11, 24, 9, 30, 0, 0, time.UTC)) {
		t.Fatalf("head over HTTP = %+v", info)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.auth) != 1 || !strings.Contains(rec.auth[0], "Credential="+DummyAccessKeyID+"/") || rec.paths[0] != "/"+testBucket+"/"+testKey {
		t.Fatalf("request = %v %v", rec.auth, rec.paths)
	}
	for _, h := range rec.headers {
		if h.Get("X-Amz-Security-Token") != "" {
			t.Fatal("session token sent to the custom endpoint")
		}
		for name, vals := range h {
			for _, v := range vals {
				for _, real := range []string{envKeyID, envSecret, envToken, profileKeyID} {
					if strings.Contains(v, real) {
						t.Fatalf("header %s carries an ambient credential", name)
					}
				}
			}
		}
	}
}

// TestCustomEndpointNeverConsultsDefaultChain configures a credential
// process that leaves a marker file whenever the default chain runs it. The
// control case proves the probe works; with a custom endpoint the process
// must never run.
func TestCustomEndpointNeverConsultsDefaultChain(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no shell available for the credential_process probe")
	}
	setup := func(t *testing.T) string {
		dir := isolateAWSEnv(t)
		marker := filepath.Join(dir, "chain-was-used")
		script := filepath.Join(dir, "creds.sh")
		writeFile(t, script, "#!"+sh+"\n: > '"+marker+"'\nprintf '{\"Version\":1,\"AccessKeyId\":\""+processKeyID+"\",\"SecretAccessKey\":\"x\",\"SessionToken\":\"process-token\"}'\n")
		if err := os.Chmod(script, 0o700); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(dir, "config"), "[default]\ncredential_process = "+script+"\n")
		return marker
	}

	t.Run("control: default chain runs the process", func(t *testing.T) {
		marker := setup(t)
		s, err := testNew(context.Background(), testS3Config(""), "media")
		if err != nil {
			t.Fatal(err)
		}
		put, err := s.PresignPut(context.Background(), putRequest())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(marker); err != nil {
			t.Fatal("probe did not detect the default credential chain")
		}
		if !strings.Contains(put.URL, processKeyID) {
			t.Fatal("default path did not use the chain's credentials")
		}
	})

	t.Run("custom endpoint: process never runs", func(t *testing.T) {
		marker := setup(t)
		rec := &recorder{status: http.StatusOK}
		srv := httptest.NewServer(rec)
		defer srv.Close()
		s, err := testNew(context.Background(), testS3Config(srv.URL), "media")
		if err != nil {
			t.Fatal(err)
		}
		put, err := s.PresignPut(context.Background(), putRequest())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Head(context.Background(), testKey); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("the default credential chain was consulted for a custom endpoint")
		}
		if strings.Contains(put.URL, processKeyID) || strings.Contains(put.URL, "process-token") {
			t.Fatal("chain credentials in the presigned URL")
		}
		awsCfg, _, err := clientConfig(context.Background(), testS3Config(srv.URL))
		if err != nil {
			t.Fatal(err)
		}
		creds, err := awsCfg.Credentials.Retrieve(context.Background())
		if err != nil || creds.AccessKeyID != DummyAccessKeyID || creds.SessionToken != "" {
			t.Fatalf("custom endpoint credentials = %q %v", creds.AccessKeyID, err)
		}
	})
}

// TestDefaultChainIgnoresEndpointOverrides checks that real (chain)
// credentials are never redirected to a non-AWS endpoint through
// AWS_ENDPOINT_URL, AWS_ENDPOINT_URL_S3 or shared-config endpoint_url.
func TestDefaultChainIgnoresEndpointOverrides(t *testing.T) {
	for name, setup := range map[string]func(t *testing.T, dir string){
		"AWS_ENDPOINT_URL":    func(t *testing.T, _ string) { t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:9") },
		"AWS_ENDPOINT_URL_S3": func(t *testing.T, _ string) { t.Setenv("AWS_ENDPOINT_URL_S3", "http://127.0.0.1:9") },
		"shared config endpoint_url": func(t *testing.T, dir string) {
			writeFile(t, filepath.Join(dir, "config"), "[default]\nendpoint_url = http://attacker.invalid\n")
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := isolateAWSEnv(t)
			setEnvCredentials(t)
			setup(t, dir)
			s, err := testNew(context.Background(), testS3Config(""), "media")
			if err != nil {
				t.Fatal(err)
			}
			put, err := s.PresignPut(context.Background(), putRequest())
			if err != nil {
				t.Fatal(err)
			}
			u, _ := url.Parse(put.URL)
			if u.Host != testBucket+".s3."+testRegion+".amazonaws.com" || u.Path != "/"+testKey {
				t.Fatalf("endpoint override honoured: %s%s", u.Host, u.Path)
			}
			if !strings.HasPrefix(u.Query().Get("X-Amz-Credential"), envKeyID+"/") {
				t.Fatal("default path did not use the credential chain")
			}
		})
	}
}

func TestConstructorValidation(t *testing.T) {
	isolateAWSEnv(t)
	if _, err := testNew(context.Background(), config.S3Config{}, "media"); !errors.Is(err, objectstore.ErrInvalidPolicy) {
		t.Errorf("zero config: %v", err)
	}
	noRegion := testS3Config("")
	noRegion.Region = ""
	if _, err := testNew(context.Background(), noRegion, "media"); err == nil {
		t.Error("missing region accepted")
	}
	p := testPolicy(t)
	for name, f := range map[string]func() (*Store, error){
		"nil head":      func() (*Store, error) { return NewWithClients(nil, &countingPresigner{}, Bucket{Name: testBucket}, p) },
		"nil presigner": func() (*Store, error) { return NewWithClients(&fakeHead{}, nil, Bucket{Name: testBucket}, p) },
		"empty bucket":  func() (*Store, error) { return NewWithClients(&fakeHead{}, &countingPresigner{}, Bucket{}, p) },
		"bucket path": func() (*Store, error) {
			return NewWithClients(&fakeHead{}, &countingPresigner{}, Bucket{Name: "a/b"}, p)
		},
		"zero policy": func() (*Store, error) {
			return NewWithClients(&fakeHead{}, &countingPresigner{}, Bucket{Name: testBucket}, objectstore.Policy{})
		},
		"bucket a query": func() (*Store, error) {
			return NewWithClients(&fakeHead{}, &countingPresigner{}, Bucket{Name: "a?b"}, p)
		},
	} {
		if _, err := f(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	s, err := NewWithClients(&fakeHead{}, &countingPresigner{}, Bucket{Name: testBucket}, p)
	if err != nil || s.Policy().Prefix() != "uploads" || !slices.Equal(s.Policy().ContentTypes(), config.UploadContentTypes()) {
		t.Fatalf("store = %+v %v", s, err)
	}
}

const testOwner = "099989192901"

func ownerStore(t *testing.T, owner string) *Store {
	t.Helper()
	cfg := aws.Config{Region: testRegion, Credentials: credentials.NewStaticCredentialsProvider(staticKeyID, staticSecret, "")}
	client := awss3.NewFromConfig(cfg, func(o *awss3.Options) {
		o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
	})
	s, err := NewWithClients(client, awss3.NewPresignClient(client), Bucket{Name: testBucket, ExpectedOwner: owner}, testPolicy(t))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// TestPresignBindsExpectedBucketOwner proves the expected owner is part of
// the signed presigned URL: changing or removing it invalidates the
// signature, so a client cannot strip the ownership condition.
func TestPresignBindsExpectedBucketOwner(t *testing.T) {
	put, err := ownerStore(t, testOwner).PresignPut(context.Background(), putRequest())
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(put.URL)
	q := u.Query()
	if q.Get(expectedOwnerQueryKey) != testOwner || q.Get("X-Amz-SignedHeaders") != "content-length;content-type;host" {
		t.Fatalf("query = %v", q)
	}
	if len(put.Headers) != 1 || put.Headers["Content-Type"] != testMediaType {
		t.Fatalf("headers to send = %v (the owner travels in the signed query)", put.Headers)
	}
	host := testBucket + ".s3." + testRegion + ".amazonaws.com"
	signed := map[string]string{"host": host, "content-type": testMediaType, "content-length": "1234"}
	if got, want := sigV4(t, put.URL, http.MethodPut, staticSecret, signed); got != want {
		t.Fatalf("independent SigV4 verification failed")
	}
	for name, mutate := range map[string]func(q url.Values){
		"other owner":   func(q url.Values) { q.Set(expectedOwnerQueryKey, "111111111111") },
		"owner removed": func(q url.Values) { q.Del(expectedOwnerQueryKey) },
	} {
		mq := u.Query()
		mutate(mq)
		mu := *u
		mu.RawQuery = mq.Encode()
		if got, want := sigV4(t, mu.String(), http.MethodPut, staticSecret, signed); got == want {
			t.Errorf("%s: signature still valid; the owner is not bound", name)
		}
	}

	// Without an owner, nothing is added.
	plain, err := ownerStore(t, "").PresignPut(context.Background(), putRequest())
	if err != nil {
		t.Fatal(err)
	}
	if pu, _ := url.Parse(plain.URL); pu.Query().Has(expectedOwnerQueryKey) {
		t.Fatal("owner condition added although none is configured")
	}
}

func TestPresignRejectsMissingOrUnexpectedOwner(t *testing.T) {
	withOwner := func(o *v4.PresignedHTTPRequest, owner string) {
		o.URL += "&" + expectedOwnerQueryKey + "=" + owner
	}
	cases := []struct {
		name, configured string
		mutate           func(o *v4.PresignedHTTPRequest)
		ok               bool
	}{
		{"owner configured, present", testOwner, func(o *v4.PresignedHTTPRequest) { withOwner(o, testOwner) }, true},
		{"owner configured, as signed header", testOwner, func(o *v4.PresignedHTTPRequest) {
			o.URL = strings.Replace(o.URL, "content-type%3Bhost", "content-type%3Bhost%3B"+expectedOwnerQueryKey, 1)
			o.SignedHeader.Set(expectedOwnerQueryKey, testOwner)
		}, true},
		{"owner configured, header present but unsigned", testOwner, func(o *v4.PresignedHTTPRequest) { o.SignedHeader.Set(expectedOwnerQueryKey, testOwner) }, false},
		{"owner configured, missing", testOwner, func(*v4.PresignedHTTPRequest) {}, false},
		{"owner configured, wrong value", testOwner, func(o *v4.PresignedHTTPRequest) { withOwner(o, "111111111111") }, false},
		{"no owner configured, present", "", func(o *v4.PresignedHTTPRequest) { withOwner(o, testOwner) }, false},
		{"no owner configured, absent", "", func(*v4.PresignedHTTPRequest) {}, true},
	}
	for _, c := range cases {
		out := goodPresignOutput()
		c.mutate(out)
		p := &countingPresigner{out: out}
		s, err := NewWithClients(&fakeHead{}, p, Bucket{Name: testBucket, ExpectedOwner: c.configured}, testPolicy(t))
		if err != nil {
			t.Fatal(err)
		}
		put, err := s.PresignPut(context.Background(), putRequest())
		if c.ok != (err == nil) {
			t.Errorf("%s: err = %v", c.name, err)
		}
		if aws.ToString(p.in.ExpectedBucketOwner) != c.configured {
			t.Errorf("%s: SDK input owner = %q", c.name, aws.ToString(p.in.ExpectedBucketOwner))
		}
		if c.ok && c.name == "owner configured, as signed header" && put.Headers["X-Amz-Expected-Bucket-Owner"] != testOwner {
			t.Errorf("signed owner header not returned for the client to send: %v", put.Headers)
		}
	}
}

func TestHeadSendsExpectedBucketOwner(t *testing.T) {
	for _, owner := range []string{testOwner, ""} {
		h := &fakeHead{out: &awss3.HeadObjectOutput{ContentLength: aws.Int64(1)}}
		s, _ := NewWithClients(h, &countingPresigner{}, Bucket{Name: testBucket, ExpectedOwner: owner}, testPolicy(t))
		if _, err := s.Head(context.Background(), testKey); err != nil {
			t.Fatal(err)
		}
		if got := aws.ToString(h.in.ExpectedBucketOwner); got != owner || (owner == "" && h.in.ExpectedBucketOwner != nil) {
			t.Errorf("owner %q: HeadObject input owner = %q", owner, got)
		}
	}
}

// TestExpectedOwnerFromConfigReachesS3 builds the store from configuration
// and checks, on the wire, that both requests carry the expected owner.
func TestExpectedOwnerFromConfigReachesS3(t *testing.T) {
	isolateAWSEnv(t)
	rec := &recorder{status: http.StatusOK}
	srv := httptest.NewServer(rec)
	defer srv.Close()
	cfg := testS3Config(srv.URL)
	cfg.ExpectedBucketOwner = testOwner
	s, err := testNew(context.Background(), cfg, "media")
	if err != nil {
		t.Fatal(err)
	}
	put, err := s.PresignPut(context.Background(), putRequest())
	if err != nil {
		t.Fatal(err)
	}
	if u, _ := url.Parse(put.URL); u.Query().Get(expectedOwnerQueryKey) != testOwner {
		t.Fatalf("presigned URL lacks the owner: %v", u.Query())
	}
	if _, err := s.Head(context.Background(), testKey); err != nil {
		t.Fatal(err)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if got := rec.headers[0].Get("X-Amz-Expected-Bucket-Owner"); got != testOwner {
		t.Fatalf("HeadObject owner header = %q", got)
	}
	if !strings.Contains(rec.auth[0], "x-amz-expected-bucket-owner") {
		t.Fatalf("owner header is not signed: %s", rec.auth[0])
	}
}

func TestConstructorRejectsBadOwnerAndOverlap(t *testing.T) {
	isolateAWSEnv(t)
	p := testPolicy(t)
	for _, owner := range []string{"1", "12345678901a", "arn:aws:iam::099989192901:root", " 099989192901"} {
		if _, err := NewWithClients(&fakeHead{}, &countingPresigner{}, Bucket{Name: testBucket, ExpectedOwner: owner}, p); err == nil {
			t.Errorf("owner %q accepted", owner)
		}
	}
	cfg := testS3Config("http://localhost:9000")
	if _, err := testNew(context.Background(), cfg, "uploads"); !errors.Is(err, objectstore.ErrInvalidPolicy) {
		t.Errorf("upload prefix equal to the media prefix accepted: %v", err)
	}
	if _, err := testNew(context.Background(), cfg, ""); !errors.Is(err, objectstore.ErrInvalidPolicy) {
		t.Errorf("empty media prefix accepted: %v", err)
	}
}

// appConfig loads a complete local configuration with S3 uploads pointed at
// endpoint (a local test server), so New can be exercised end to end.
func appConfig(t *testing.T, endpoint string, over map[string]string) *config.Config {
	t.Helper()
	env := map[string]string{
		"APP_ENV": "local", "JWT_ISSUER": "https://idp.local/", "JWT_AUDIENCE": "media-api", "JWT_JWKS_FILE": "jwks.json",
		"CLOUDFRONT_DOMAIN": "d3afz8xjcbz2in.cloudfront.net", "CLOUDFRONT_PUBLIC_KEY_ID": "K2JCJMDEHXQW5F",
		"CLOUDFRONT_PRIVATE_KEY_PATH": "key.pem", "CLOUDFRONT_COOKIE_SECURE": "false",
		"OBJECT_STORE_DRIVER": "s3", "S3_BUCKET": testBucket, "S3_REGION": testRegion, "S3_UPLOAD_PREFIX": "uploads",
		"S3_ENDPOINT_URL": endpoint, "S3_EXPECTED_BUCKET_OWNER": testOwner,
	}
	for k, v := range over {
		env[k] = v
	}
	cfg, err := config.Load(func(k string) (string, bool) { v, ok := env[k]; return v, ok })
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestNewFromApplicationConfig(t *testing.T) {
	isolateAWSEnv(t)
	rec := &recorder{status: http.StatusOK}
	srv := httptest.NewServer(rec)
	defer srv.Close()

	if _, err := New(context.Background(), nil); !errors.Is(err, objectstore.ErrInvalidPolicy) {
		t.Errorf("nil config: %v", err)
	}
	disabled := appConfig(t, srv.URL, nil)
	disabled.ObjectStore.Driver = config.ObjectStoreNone
	if _, err := New(context.Background(), disabled); !errors.Is(err, objectstore.ErrUploadsDisabled) {
		t.Errorf("disabled uploads: %v", err)
	}
	tampered := appConfig(t, srv.URL, nil)
	tampered.CloudFront.MediaPathPrefix = "uploads"
	if _, err := New(context.Background(), tampered); !errors.Is(err, objectstore.ErrInvalidPolicy) {
		t.Errorf("overlap introduced after loading: %v", err)
	}

	cfg := appConfig(t, srv.URL, map[string]string{"CLOUDFRONT_MEDIA_PATH_PREFIX": "content/media", "CLOUDFRONT_COOKIE_PATH": ""})
	s, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if s.Policy().Prefix() != "uploads" {
		t.Fatalf("policy prefix = %q", s.Policy().Prefix())
	}
	put, err := s.PresignPut(context.Background(), putRequest())
	if err != nil {
		t.Fatal(err)
	}
	if u, _ := url.Parse(put.URL); u.Query().Get(expectedOwnerQueryKey) != testOwner || !strings.HasPrefix(u.Query().Get("X-Amz-Credential"), DummyAccessKeyID+"/") {
		t.Fatalf("presigned URL from configuration: %v", u.Query())
	}
	if _, err := s.Head(context.Background(), testKey); err != nil {
		t.Fatal(err)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if got := rec.headers[0].Get("X-Amz-Expected-Bucket-Owner"); got != testOwner {
		t.Fatalf("owner header = %q", got)
	}
}
