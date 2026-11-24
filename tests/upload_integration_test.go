package tests

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"media-api/internal/config"
	"media-api/internal/devauth"
	"media-api/internal/objectstore"
	"media-api/internal/objectstore/objectstoretest"
	"media-api/internal/server"
	"media-api/internal/testutil"
)

// uploadEnv enables uploads (local development, memory storage) with a
// small pending-upload cap.
var uploadEnv = map[string]string{
	"OBJECT_STORE_DRIVER": "s3", "S3_BUCKET": "media-bucket", "S3_REGION": "eu-central-1",
	"S3_UPLOAD_PREFIX": "uploads", "S3_UPLOAD_MAX_BYTES": "1048576", "S3_MAX_PENDING_UPLOADS": "3",
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

type uploadApp struct {
	*app
	fake *objectstoretest.Fake
	logs *lockedBuffer
}

func newUploadApp(t *testing.T) *uploadApp {
	t.Helper()
	// The fake enforces the same policy the configuration describes;
	// server.Build refuses a store whose policy differs.
	policy, err := objectstore.NewPolicy("uploads", "media", 1<<20, config.UploadContentTypes(), 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	fake := objectstoretest.New(policy, nil)
	logs := &lockedBuffer{}
	a := newAppLogging(t, uploadEnv, server.Overrides{ObjectStore: fake}, logs)
	t.Cleanup(func() {
		for _, leak := range []string{objectstoretest.FakeHost, "grant=", "X-Amz-", "uploads/", "media-bucket"} {
			if strings.Contains(logs.String(), leak) {
				t.Errorf("application logs contain %q", leak)
			}
		}
	})
	return &uploadApp{app: a, fake: fake, logs: logs}
}

func jsonBody(s string) io.Reader { return strings.NewReader(s) }

const createBody = `{"title":"Holiday","description":"Beach","contentType":"video/mp4","sizeBytes":4096}`

type ticketBody struct {
	UploadURL     string            `json:"uploadUrl"`
	Method        string            `json:"method"`
	Headers       map[string]string `json:"headers"`
	ContentLength int64             `json:"contentLength"`
	ExpiresAt     time.Time         `json:"expiresAt"`
}

type createdBody struct {
	Media struct {
		ID     string `json:"id"`
		Status string `json:"status"`
		Access string `json:"access"`
	} `json:"media"`
	Upload ticketBody `json:"upload"`
}

func objectKeys(t *testing.T, raw json.RawMessage) []string {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("not an object: %s", raw)
	}
	var out []string
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

var (
	publicMediaKeys = []string{"access", "createdAt", "description", "durationSeconds", "id", "playbackAvailable", "status", "title"}
	uploadKeys      = []string{"contentLength", "expiresAt", "headers", "method", "uploadUrl"}
)

func (u *uploadApp) create(t *testing.T, token string) (createdBody, *http.Response) {
	t.Helper()
	resp, env := u.do(t, http.MethodPost, "/v1/media", token, jsonBody(createBody), "Content-Type", "application/json")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create: %d %+v", resp.StatusCode, env.Error)
	}
	var c createdBody
	if err := json.Unmarshal(env.Data, &c); err != nil {
		t.Fatal(err)
	}
	var top map[string]json.RawMessage
	_ = json.Unmarshal(env.Data, &top)
	if got := objectKeys(t, env.Data); !slices.Equal(got, []string{"media", "upload"}) {
		t.Fatalf("create response keys = %v", got)
	}
	if got := objectKeys(t, top["media"]); !slices.Equal(got, publicMediaKeys) {
		t.Fatalf("create media keys = %v", got)
	}
	if got := objectKeys(t, top["upload"]); !slices.Equal(got, uploadKeys) {
		t.Fatalf("create upload keys = %v", got)
	}
	return c, resp
}

func TestUploadEndToEnd(t *testing.T) {
	u := newUploadApp(t)
	alice := testutil.Token(t, "user-alice")

	c, resp := u.create(t, alice)
	if resp.Header.Get("Cache-Control") != "no-store" || resp.Header.Get("X-Content-Type-Options") != "nosniff" ||
		resp.Header.Get("Content-Security-Policy") == "" {
		t.Fatalf("security headers: %v", resp.Header)
	}
	if c.Media.Status != "pending_upload" || c.Media.Access != "owner" || !strings.HasPrefix(c.Media.ID, "vid-") ||
		c.Upload.Method != "PUT" || c.Upload.ContentLength != 4096 || c.Upload.Headers["Content-Type"] != "video/mp4" {
		t.Fatalf("created = %+v", c)
	}
	if pu, _ := url.Parse(c.Upload.UploadURL); pu.Path != "/uploads/"+c.Media.ID+"/source.mp4" {
		t.Fatalf("server-derived key = %s", pu.Path)
	}

	// Renewal returns a new ticket for the same object.
	resp, env := u.do(t, http.MethodPost, "/v1/media/"+c.Media.ID+"/upload-url", alice, nil)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("renew: %d %+v", resp.StatusCode, env.Error)
	}
	if got := objectKeys(t, env.Data); !slices.Equal(got, []string{"mediaId", "upload"}) {
		t.Fatalf("renew keys = %v", got)
	}
	var renewed struct {
		MediaID string     `json:"mediaId"`
		Upload  ticketBody `json:"upload"`
	}
	_ = json.Unmarshal(env.Data, &renewed)
	var top map[string]json.RawMessage
	_ = json.Unmarshal(env.Data, &top)
	if got := objectKeys(t, top["upload"]); !slices.Equal(got, uploadKeys) || renewed.MediaID != c.Media.ID || renewed.Upload.UploadURL == c.Upload.UploadURL {
		t.Fatalf("renewed = %+v", renewed)
	}

	// Completing before the upload exists: 409 upload_incomplete.
	resp, env = u.do(t, http.MethodPost, "/v1/media/"+c.Media.ID+"/complete", alice, nil)
	expectError(t, resp, env, http.StatusConflict, "upload_incomplete")

	// The client uploads with the renewed ticket, then completes.
	if _, err := u.fake.Upload(renewed.Upload.UploadURL, renewed.Upload.Method, renewed.Upload.Headers["Content-Type"], renewed.Upload.ContentLength); err != nil {
		t.Fatal(err)
	}
	resp, env = u.do(t, http.MethodPost, "/v1/media/"+c.Media.ID+"/complete", alice, jsonBody(`{}`), "Content-Type", "application/json")
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("complete: %d %+v", resp.StatusCode, env.Error)
	}
	if got := objectKeys(t, env.Data); !slices.Equal(got, publicMediaKeys) {
		t.Fatalf("complete keys = %v", got)
	}
	for _, internal := range []string{"uploads/", "v1", "etag", "ownerId", "user-alice", "sourceVersionId", "failureReason"} {
		if strings.Contains(string(env.Data), internal) {
			t.Fatalf("complete response exposes %q: %s", internal, env.Data)
		}
	}
	if !strings.Contains(string(env.Data), `"status":"uploaded"`) {
		t.Fatalf("complete = %s", env.Data)
	}

	// The media is now listed and readable like any other; repeats conflict.
	resp, env = u.do(t, http.MethodGet, "/v1/media/"+c.Media.ID, alice, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(env.Data), `"status":"uploaded"`) {
		t.Fatalf("get: %d %s", resp.StatusCode, env.Data)
	}
	resp, env = u.do(t, http.MethodPost, "/v1/media/"+c.Media.ID+"/complete", alice, nil)
	expectError(t, resp, env, http.StatusConflict, "invalid_state")
	resp, env = u.do(t, http.MethodPost, "/v1/media/"+c.Media.ID+"/upload-url", alice, nil)
	expectError(t, resp, env, http.StatusConflict, "invalid_state")
	// Uploaded media is not playable yet.
	resp, env = u.do(t, http.MethodPost, "/v1/media/"+c.Media.ID+"/playback-session", alice, nil)
	expectError(t, resp, env, http.StatusConflict, "conflict")
}

func TestUploadEndpointsAuthentication(t *testing.T) {
	u := newUploadApp(t)
	c, _ := u.create(t, testutil.Token(t, "user-alice"))
	for _, r := range []struct{ path, body string }{
		{"/v1/media", createBody}, {"/v1/media/" + c.Media.ID + "/upload-url", ""}, {"/v1/media/" + c.Media.ID + "/complete", ""},
	} {
		for name, token := range map[string]string{
			"no token": "", "garbage": "not-a-jwt",
			"expired": testutil.Token(t, "user-alice", func(p *devauth.TokenParams) { p.Now, p.TTL = time.Now().Add(-2*time.Hour), time.Minute }),
		} {
			resp, env := u.do(t, http.MethodPost, r.path, token, jsonBody(r.body), "Content-Type", "application/json")
			expectError(t, resp, env, http.StatusUnauthorized, "unauthorized")
			if strings.Contains(resp.Header.Get("Cache-Control"), "public") {
				t.Fatalf("%s %s cacheable", r.path, name)
			}
		}
	}
	// Unregistered and disabled users may not create media, whatever they send.
	for _, sub := range []string{"user-unknown", "user-dave"} {
		for _, body := range []string{createBody, `{"title":"","contentType":"text/html","sizeBytes":0}`} {
			resp, env := u.do(t, http.MethodPost, "/v1/media", testutil.Token(t, sub), jsonBody(body), "Content-Type", "application/json")
			expectError(t, resp, env, http.StatusForbidden, "forbidden")
		}
	}
}

func TestUploadEndpointsOwnerOnly(t *testing.T) {
	u := newUploadApp(t)
	c, _ := u.create(t, testutil.Token(t, "user-alice"))
	for _, sub := range []string{"user-bob", "user-carol", "user-unknown", "user-dave"} {
		for _, action := range []string{"upload-url", "complete"} {
			resp, env := u.do(t, http.MethodPost, "/v1/media/"+c.Media.ID+"/"+action, testutil.Token(t, sub), nil)
			expectError(t, resp, env, http.StatusNotFound, "not_found")
			if env.Error.Message != "media not found" {
				t.Fatalf("denial message = %q", env.Error.Message)
			}
		}
	}
	// A missing ID looks exactly the same.
	resp, env := u.do(t, http.MethodPost, "/v1/media/vid-missing/complete", testutil.Token(t, "user-alice"), nil)
	expectError(t, resp, env, http.StatusNotFound, "not_found")
	// Owner of a seeded (ready) item: not awaiting an upload.
	resp, env = u.do(t, http.MethodPost, "/v1/media/vid-alice-001/upload-url", testutil.Token(t, "user-alice"), nil)
	expectError(t, resp, env, http.StatusConflict, "invalid_state")
}

func TestUploadEndpointsValidation(t *testing.T) {
	u := newUploadApp(t)
	alice := testutil.Token(t, "user-alice")
	cases := []struct {
		name, method, path, body, ct string
		status                       int
		code                         string
	}{
		{"malformed ID (renew)", "POST", "/v1/media/a.b/upload-url", "", "", 400, "invalid_request"},
		{"malformed ID (complete)", "POST", "/v1/media/" + strings.Repeat("a", 65) + "/complete", "", "", 400, "invalid_request"},
		{"encoded traversal ID", "POST", "/v1/media/..%2Fmedia/complete", "", "", 400, "invalid_request"},
		{"unsupported type", "POST", "/v1/media", `{"title":"t","contentType":"text/html","sizeBytes":1}`, "application/json", 400, "unsupported_content_type"},
		{"size zero", "POST", "/v1/media", `{"title":"t","contentType":"video/mp4","sizeBytes":0}`, "application/json", 400, "invalid_upload_size"},
		{"size above limit", "POST", "/v1/media", `{"title":"t","contentType":"video/mp4","sizeBytes":1048577}`, "application/json", 400, "invalid_upload_size"},
		{"missing title", "POST", "/v1/media", `{"contentType":"video/mp4","sizeBytes":1}`, "application/json", 400, "invalid_request"},
		{"client key", "POST", "/v1/media", `{"title":"t","contentType":"video/mp4","sizeBytes":1,"key":"media/vid-alice-001/master.m3u8"}`, "application/json", 400, "invalid_request"},
		{"client bucket", "POST", "/v1/media", `{"title":"t","contentType":"video/mp4","sizeBytes":1,"bucket":"other"}`, "application/json", 400, "invalid_request"},
		{"trailing JSON", "POST", "/v1/media", createBody + `{}`, "application/json", 400, "invalid_request"},
		{"wrong content type", "POST", "/v1/media", createBody, "text/plain", 415, "unsupported_media_type"},
		{"oversized body", "POST", "/v1/media", `{"title":"t","description":"` + strings.Repeat("a", 20<<10) + `","contentType":"video/mp4","sizeBytes":1}`, "application/json", 413, "payload_too_large"},
		{"complete with metadata", "POST", "/v1/media/vid-alice-001/complete", `{"versionId":"v9"}`, "application/json", 400, "invalid_request"},
		{"GET on create path is listing", "PUT", "/v1/media", "", "", 405, "method_not_allowed"},
		{"GET on complete", "GET", "/v1/media/vid-alice-001/complete", "", "", 405, "method_not_allowed"},
	}
	for _, c := range cases {
		var hdr []string
		if c.ct != "" {
			hdr = []string{"Content-Type", c.ct}
		}
		resp, env := u.do(t, c.method, c.path, alice, jsonBody(c.body), hdr...)
		if resp.StatusCode != c.status || env.Error == nil || env.Error.Code != c.code {
			t.Errorf("%s: %d %+v, want %d %s", c.name, resp.StatusCode, env.Error, c.status, c.code)
		}
		if resp.StatusCode == http.StatusMethodNotAllowed && c.path == "/v1/media" && resp.Header.Get("Allow") != "GET, HEAD, POST" {
			t.Errorf("Allow = %q", resp.Header.Get("Allow"))
		}
	}
}

func TestUploadEndpointsMismatchAndLimit(t *testing.T) {
	u := newUploadApp(t)
	alice := testutil.Token(t, "user-alice")
	c, _ := u.create(t, alice)
	if _, err := u.fake.PutObject("uploads/"+c.Media.ID+"/source.mp4", "video/mp4", 1); err != nil {
		t.Fatal(err)
	}
	resp, env := u.do(t, http.MethodPost, "/v1/media/"+c.Media.ID+"/complete", alice, nil)
	expectError(t, resp, env, http.StatusConflict, "upload_mismatch")

	u.fake.SetHeadError(objectstore.ErrAccessDenied)
	resp, env = u.do(t, http.MethodPost, "/v1/media/"+c.Media.ID+"/complete", alice, nil)
	expectError(t, resp, env, http.StatusConflict, "upload_incomplete")
	u.fake.SetHeadError(nil)
	if !strings.Contains(u.logs.String(), `"msg":"object storage denied access while verifying an upload"`) {
		t.Fatal("access denial not logged")
	}

	// S3_MAX_PENDING_UPLOADS=3: two more fit, the fourth is refused.
	u.create(t, alice)
	u.create(t, alice)
	resp, env = u.do(t, http.MethodPost, "/v1/media", alice, jsonBody(createBody), "Content-Type", "application/json")
	expectError(t, resp, env, http.StatusConflict, "pending_upload_limit")
	if strings.Contains(string(env.Data), "uploadUrl") {
		t.Fatal("error response contains an upload URL")
	}
	// Another owner is unaffected.
	u.create(t, testutil.Token(t, "user-bob"))
}

func TestUploadsDisabledByDefault(t *testing.T) {
	a := newApp(t, nil, server.Overrides{})
	alice := testutil.Token(t, "user-alice")
	resp, env := a.do(t, http.MethodPost, "/v1/media", alice, jsonBody(createBody), "Content-Type", "application/json")
	expectError(t, resp, env, http.StatusMethodNotAllowed, "method_not_allowed")
	if resp.Header.Get("Allow") != "GET, HEAD" {
		t.Fatalf("Allow = %q", resp.Header.Get("Allow"))
	}
	for _, action := range []string{"upload-url", "complete"} {
		resp, env = a.do(t, http.MethodPost, "/v1/media/vid-alice-001/"+action, alice, nil)
		expectError(t, resp, env, http.StatusNotFound, "not_found")
	}
}

// TestPlaybackUnaffectedByUploads runs the existing playback flow with
// uploads enabled.
func TestPlaybackUnaffectedByUploads(t *testing.T) {
	u := newUploadApp(t)
	resp, env := u.do(t, http.MethodPost, "/v1/media/vid-alice-002/playback-session", testutil.Token(t, "user-bob"), nil)
	if resp.StatusCode != http.StatusCreated || len(resp.Header.Values("Set-Cookie")) < 3 {
		t.Fatalf("playback with uploads enabled: %d %+v", resp.StatusCode, env.Error)
	}
	resp, env = u.do(t, http.MethodGet, "/v1/media?page_size=2", testutil.Token(t, "user-alice"), nil)
	if resp.StatusCode != http.StatusOK || env.Pagination == nil {
		t.Fatalf("list with uploads enabled: %d", resp.StatusCode)
	}
}

// TestPendingUploadCleanupLifecycle checks the cleaner is started with
// uploads and stopped by App.Close (newAppLogging closes the app at test
// end; a cleaner that did not stop would hang it).
func TestPendingUploadCleanupLifecycle(t *testing.T) {
	u := newUploadApp(t)
	if !strings.Contains(u.logs.String(), `"msg":"pending-upload cleanup started"`) {
		t.Fatalf("cleanup not started:\n%s", u.logs.String())
	}
	// Without uploads there is no cleaner.
	logs := &lockedBuffer{}
	newAppLogging(t, nil, server.Overrides{}, logs)
	if strings.Contains(logs.String(), "pending-upload cleanup") {
		t.Fatal("cleanup started with uploads disabled")
	}
}
