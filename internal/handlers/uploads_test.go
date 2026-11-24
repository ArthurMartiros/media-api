package handlers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"media-api/internal/auth"
	"media-api/internal/authorization"
	"media-api/internal/handlers"
	"media-api/internal/media"
	"media-api/internal/middleware"
	"media-api/internal/repository"
)

// Values that must never reach a client or a log line.
const (
	secretURL  = "https://media-bucket.s3.eu-central-1.amazonaws.com/uploads/vid-up-001/source.mp4?X-Amz-Signature=deadbeef"
	internalOK = "uploads/vid-up-001/source.mp4"
)

var now = time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)

// fakeUploads returns canned results or errors.
type fakeUploads struct {
	err     error
	gotReq  media.CreateUploadRequest
	gotID   string
	gotUser string
}

func internalMedia() repository.Media {
	return repository.Media{
		ID: "vid-up-001", OwnerID: "user-alice", Title: "Holiday", Description: "d", Status: repository.MediaStatusUploaded,
		CreatedAt: now, UploadContentType: "video/mp4", UploadSizeBytes: 4096, SourceObjectKey: internalOK,
		SourceVersionID: "ver-secret", SourceETag: `"etag-secret"`, SourceSizeBytes: 4096, SourceContentType: "video/mp4",
		FailureReason: "", ManifestPath: "",
	}
}

func ticket() media.UploadTicket {
	return media.UploadTicket{UploadURL: secretURL, Method: "PUT", Headers: map[string]string{"Content-Type": "video/mp4"},
		ContentLength: 4096, ExpiresAt: now.Add(15 * time.Minute)}
}

func (f *fakeUploads) CreateUpload(_ context.Context, p *auth.Principal, req media.CreateUploadRequest) (media.UploadResult, error) {
	f.gotReq, f.gotUser = req, p.Subject
	if f.err != nil {
		return media.UploadResult{}, f.err
	}
	m := internalMedia()
	m.Status = repository.MediaStatusPendingUpload
	return media.UploadResult{Item: media.Item{Media: m, Access: authorization.AccessOwner}, Upload: ticket()}, nil
}

func (f *fakeUploads) IssueUploadURL(_ context.Context, p *auth.Principal, id string) (media.UploadTicket, error) {
	f.gotID, f.gotUser = id, p.Subject
	if f.err != nil {
		return media.UploadTicket{}, f.err
	}
	return ticket(), nil
}

func (f *fakeUploads) CompleteUpload(_ context.Context, p *auth.Principal, id string) (media.Item, error) {
	f.gotID, f.gotUser = id, p.Subject
	if f.err != nil {
		return media.Item{}, f.err
	}
	return media.Item{Media: internalMedia(), Access: authorization.AccessOwner}, nil
}

type call struct {
	rec  *httptest.ResponseRecorder
	logs string
}

func invoke(t *testing.T, f *fakeUploads, route, body, contentType string) call {
	t.Helper()
	var logs bytes.Buffer
	h := &handlers.Handlers{Uploads: f, Logger: slog.New(slog.NewJSONHandler(&logs, nil))}
	var req *http.Request
	var fn http.HandlerFunc
	switch route {
	case "create":
		req, fn = httptest.NewRequest(http.MethodPost, "/v1/media", strings.NewReader(body)), h.CreateUpload
	case "upload-url":
		req, fn = httptest.NewRequest(http.MethodPost, "/v1/media/vid-up-001/upload-url", strings.NewReader(body)), h.IssueUploadURL
	case "complete":
		req, fn = httptest.NewRequest(http.MethodPost, "/v1/media/vid-up-001/complete", strings.NewReader(body)), h.CompleteUpload
	}
	req.SetPathValue("mediaID", "vid-up-001")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req = req.WithContext(auth.WithPrincipal(req.Context(), &auth.Principal{Subject: "user-alice"}))
	rec := httptest.NewRecorder()
	middleware.Chain(fn, middleware.RequestID, middleware.MaxBodyBytes(1024)).ServeHTTP(rec, req)
	return call{rec: rec, logs: logs.String()}
}

const validCreate = `{"title":"Holiday","description":"d","contentType":"video/mp4","sizeBytes":4096}`

// keys returns the sorted keys of a JSON object at the given path.
func keys(t *testing.T, raw []byte, path ...string) []string {
	t.Helper()
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("not an object: %s", raw)
	}
	for _, p := range path {
		next := map[string]json.RawMessage{} // fresh map: Unmarshal merges into existing ones
		if err := json.Unmarshal(obj[p], &next); err != nil {
			t.Fatalf("%s is not an object: %s", p, raw)
		}
		obj = next
	}
	var out []string
	for k := range obj {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

var (
	mediaKeys  = []string{"access", "createdAt", "description", "durationSeconds", "id", "playbackAvailable", "status", "title"}
	ticketKeys = []string{"contentLength", "expiresAt", "headers", "method", "uploadUrl"}
	// Internal values that must never be serialized.
	internalValues = []string{internalOK, "ver-secret", "etag-secret", "user-alice", "ownerId", "sourceObjectKey",
		"sourceVersionId", "sourceEtag", "failureReason", "manifestPath", "bucket", "uploadContentType"}
)

func assertNoInternals(t *testing.T, body string) {
	t.Helper()
	for _, v := range internalValues {
		if strings.Contains(body, v) {
			t.Errorf("response exposes %q: %s", v, body)
		}
	}
}

func TestUploadHandlersResponses(t *testing.T) {
	f := &fakeUploads{}
	// Create.
	c := invoke(t, f, "create", validCreate, "application/json")
	if c.rec.Code != http.StatusCreated || c.rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("create: %d %s", c.rec.Code, c.rec.Header())
	}
	body := c.rec.Body.Bytes()
	if got := keys(t, body); !slices.Equal(got, []string{"data"}) {
		t.Fatalf("envelope keys = %v", got)
	}
	if got := keys(t, body, "data"); !slices.Equal(got, []string{"media", "upload"}) {
		t.Fatalf("create keys = %v", got)
	}
	if got := keys(t, body, "data", "media"); !slices.Equal(got, mediaKeys) {
		t.Fatalf("create media keys = %v", got)
	}
	if got := keys(t, body, "data", "upload"); !slices.Equal(got, ticketKeys) {
		t.Fatalf("create upload keys = %v", got)
	}
	if !strings.Contains(string(body), `"uploadUrl":"https://media-bucket`) {
		t.Fatalf("upload URL missing: %s", body)
	}
	// The URL is the only place storage details may appear.
	assertNoInternals(t, strings.Replace(string(body), secretURL, "", 1))
	if f.gotReq != (media.CreateUploadRequest{Title: "Holiday", Description: "d", ContentType: "video/mp4", SizeBytes: 4096}) || f.gotUser != "user-alice" {
		t.Fatalf("service got %+v as %s", f.gotReq, f.gotUser)
	}

	// Renew.
	c = invoke(t, f, "upload-url", "", "")
	body = c.rec.Body.Bytes()
	if c.rec.Code != http.StatusOK || c.rec.Header().Get("Cache-Control") != "no-store" || f.gotID != "vid-up-001" {
		t.Fatalf("renew: %d", c.rec.Code)
	}
	if got := keys(t, body, "data"); !slices.Equal(got, []string{"mediaId", "upload"}) {
		t.Fatalf("renew keys = %v", got)
	}
	if got := keys(t, body, "data", "upload"); !slices.Equal(got, ticketKeys) {
		t.Fatalf("renew upload keys = %v", got)
	}

	// Complete: public media fields only, although the item holds the
	// verified source, owner and key.
	c = invoke(t, f, "complete", "{}", "application/json")
	body = c.rec.Body.Bytes()
	if c.rec.Code != http.StatusOK || c.rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("complete: %d", c.rec.Code)
	}
	if got := keys(t, body, "data"); !slices.Equal(got, mediaKeys) {
		t.Fatalf("complete keys = %v", got)
	}
	assertNoInternals(t, string(body))
	if !strings.Contains(string(body), `"status":"uploaded"`) {
		t.Fatalf("complete body = %s", body)
	}
}

func TestUploadHandlersErrorMapping(t *testing.T) {
	cases := []struct {
		err    error
		status int
		code   string
	}{
		{media.ErrNotFound, 404, "not_found"},
		{media.ErrForbidden, 403, "forbidden"},
		{media.ErrUnauthenticated, 401, "unauthorized"},
		{media.ErrInvalidMediaID, 400, "invalid_request"},
		{fmt.Errorf("%w: title must be 1-500 characters", media.ErrInvalidUpload), 400, "invalid_request"},
		{media.ErrUnsupportedContentType, 400, "unsupported_content_type"},
		{fmt.Errorf("%w: size must be between 1 and 10 bytes", media.ErrInvalidUploadSize), 400, "invalid_upload_size"},
		{media.ErrNotPendingUpload, 409, "invalid_state"},
		{media.ErrUploadIncomplete, 409, "upload_incomplete"},
		{fmt.Errorf("%w: object storage reported no version ID", media.ErrUploadMismatch), 409, "upload_mismatch"},
		{media.ErrTooManyPendingUploads, 409, "pending_upload_limit"},
		{fmt.Errorf("%w: %w", media.ErrUploadUnavailable, context.DeadlineExceeded), 503, "service_unavailable"},
		{media.ErrUploadUnavailable, 503, "service_unavailable"},
		{context.DeadlineExceeded, 503, "service_unavailable"},
		// Unexpected errors with internal detail: generic 500, detail only in logs.
		{fmt.Errorf("record verified upload: postgres: %s violates media_source_matches_declaration at %s", internalOK, secretURL), 500, "internal_error"},
	}
	for _, c := range cases {
		for _, route := range []string{"create", "upload-url", "complete"} {
			body, ct := "", ""
			if route == "create" {
				body, ct = validCreate, "application/json"
			}
			res := invoke(t, &fakeUploads{err: c.err}, route, body, ct)
			var env struct {
				Data  json.RawMessage                `json:"data"`
				Error struct{ Code, Message string } `json:"error"`
			}
			_ = json.Unmarshal(res.rec.Body.Bytes(), &env)
			if res.rec.Code != c.status || env.Error.Code != c.code {
				t.Errorf("%s / %v: %d %q, want %d %q", route, c.err, res.rec.Code, env.Error.Code, c.status, c.code)
			}
			out := res.rec.Body.String()
			if env.Data != nil || strings.Contains(out, "uploadUrl") || strings.Contains(out, "amazonaws") ||
				strings.Contains(out, internalOK) || strings.Contains(out, "postgres") || strings.Contains(out, "version ID") ||
				strings.Contains(out, "1-500") {
				t.Errorf("%s / %v: error response leaks detail: %s", route, c.err, out)
			}
		}
	}
}

func TestUploadHandlersRejectBadBodies(t *testing.T) {
	cases := []struct {
		name, route, body, ct string
		status                int
		code                  string
	}{
		{"unknown field", "create", `{"title":"t","contentType":"video/mp4","sizeBytes":1,"key":"media/x/source.mp4"}`, "application/json", 400, "invalid_request"},
		{"bucket field", "create", `{"title":"t","contentType":"video/mp4","sizeBytes":1,"bucket":"other"}`, "application/json", 400, "invalid_request"},
		{"verified metadata field", "create", `{"title":"t","contentType":"video/mp4","sizeBytes":1,"sourceVersionId":"v1"}`, "application/json", 400, "invalid_request"},
		{"trailing JSON", "create", validCreate + `{"title":"x"}`, "application/json", 400, "invalid_request"},
		{"trailing bracket", "create", validCreate + `]`, "application/json", 400, "invalid_request"},
		{"trailing garbage", "create", validCreate + ` x`, "application/json", 400, "invalid_request"},
		{"empty body", "create", ``, "application/json", 400, "invalid_request"},
		{"whitespace body", "create", "  \n", "application/json", 400, "invalid_request"},
		{"array", "create", `[` + validCreate + `]`, "application/json", 400, "invalid_request"},
		{"null", "create", `null`, "application/json", 400, "invalid_request"},
		{"fractional size", "create", `{"title":"t","contentType":"video/mp4","sizeBytes":1.5}`, "application/json", 400, "invalid_request"},
		{"string size", "create", `{"title":"t","contentType":"video/mp4","sizeBytes":"1"}`, "application/json", 400, "invalid_request"},
		{"case-variant field", "create", `{"TITLE":"t","contentType":"video/mp4","sizeBytes":1}`, "application/json", 400, "invalid_request"},
		{"case-variant size", "create", `{"title":"t","contentType":"video/mp4","SizeBytes":1}`, "application/json", 400, "invalid_request"},
		{"duplicate key", "create", `{"title":"t","contentType":"video/mp4","contentType":"text/html","sizeBytes":1}`, "application/json", 400, "invalid_request"},
		{"scalar", "create", `42`, "application/json", 400, "invalid_request"},
		{"renew null", "upload-url", `null`, "application/json", 400, "invalid_request"},
		{"renew array", "upload-url", `[]`, "application/json", 400, "invalid_request"},
		{"wrong content type", "create", validCreate, "text/plain", 415, "unsupported_media_type"},
		{"missing content type", "create", validCreate, "", 415, "unsupported_media_type"},
		{"oversized", "create", `{"title":"` + strings.Repeat("a", 2048) + `","contentType":"video/mp4","sizeBytes":1}`, "application/json", 413, "payload_too_large"},
		{"renew with fields", "upload-url", `{"key":"x"}`, "application/json", 400, "invalid_request"},
		{"renew trailing", "upload-url", `{} {}`, "application/json", 400, "invalid_request"},
		{"renew trailing bracket", "upload-url", `{}]`, "application/json", 400, "invalid_request"},
		{"complete with metadata", "complete", `{"versionId":"v1","etag":"e"}`, "application/json", 400, "invalid_request"},
		{"complete trailing", "complete", `{}x`, "application/json", 400, "invalid_request"},
		{"complete wrong type", "complete", `{}`, "text/plain", 415, "unsupported_media_type"},
		{"complete oversized", "complete", `{"a":"` + strings.Repeat("a", 2048) + `"}`, "application/json", 413, "payload_too_large"},
	}
	for _, c := range cases {
		f := &fakeUploads{}
		res := invoke(t, f, c.route, c.body, c.ct)
		var env struct {
			Error struct{ Code string } `json:"error"`
		}
		_ = json.Unmarshal(res.rec.Body.Bytes(), &env)
		if res.rec.Code != c.status || env.Error.Code != c.code {
			t.Errorf("%s: %d %q, want %d %q (%s)", c.name, res.rec.Code, env.Error.Code, c.status, c.code, res.rec.Body)
		}
		if f.gotUser != "" {
			t.Errorf("%s: the service was called", c.name)
		}
	}
	// Empty bodies and {} are accepted for renew and complete.
	for _, body := range []string{"", "{}", " {} \n"} {
		for _, route := range []string{"upload-url", "complete"} {
			ct := ""
			if body != "" {
				ct = "application/json"
			}
			if res := invoke(t, &fakeUploads{}, route, body, ct); res.rec.Code != http.StatusOK {
				t.Errorf("%s with body %q: %d", route, body, res.rec.Code)
			}
		}
	}
}

func TestUploadHandlersNeverLogTheURL(t *testing.T) {
	for _, route := range []string{"create", "upload-url", "complete"} {
		body, ct := "", ""
		if route == "create" {
			body, ct = validCreate, "application/json"
		}
		ok := invoke(t, &fakeUploads{}, route, body, ct)
		failed := invoke(t, &fakeUploads{err: errors.New("unexpected: " + secretURL)}, route, body, ct)
		for name, logs := range map[string]string{"success": ok.logs, "failure": failed.logs} {
			if strings.Contains(logs, "X-Amz-Signature") || strings.Contains(logs, "amazonaws") {
				t.Errorf("%s %s logs contain the URL: %s", route, name, logs)
			}
		}
		// The unexpected error is still logged, with the URL redacted.
		if !strings.Contains(failed.logs, `"msg":"internal error"`) || !strings.Contains(failed.logs, "[REDACTED-URL]") {
			t.Errorf("%s: internal error log = %s", route, failed.logs)
		}
		if strings.Contains(failed.rec.Body.String(), "amazonaws") {
			t.Errorf("%s: error response contains the URL", route)
		}
	}
}
