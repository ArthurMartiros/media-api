package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"reflect"
	"strings"
	"time"

	"media-api/internal/auth"
	"media-api/internal/media"
	"media-api/internal/middleware"
	"media-api/pkg/response"
)

// UploadService is the upload use-case surface used by handlers.
type UploadService interface {
	CreateUpload(ctx context.Context, p *auth.Principal, req media.CreateUploadRequest) (media.UploadResult, error)
	IssueUploadURL(ctx context.Context, p *auth.Principal, mediaID string) (media.UploadTicket, error)
	CompleteUpload(ctx context.Context, p *auth.Principal, mediaID string) (media.Item, error)
}

// createUploadRequest is the only accepted body of POST /v1/media. It has no
// storage fields: keys, buckets and verified metadata are server-side only,
// and unknown fields are rejected.
type createUploadRequest struct {
	Title       string `json:"title"`
	Description string `json:"description"`
	ContentType string `json:"contentType"`
	SizeBytes   int64  `json:"sizeBytes"`
}

// uploadTicketResponse is the presigned upload returned to clients. It is
// built field by field from media.UploadTicket and has exactly these five
// fields.
type uploadTicketResponse struct {
	UploadURL     string            `json:"uploadUrl"`
	Method        string            `json:"method"`
	Headers       map[string]string `json:"headers"`
	ContentLength int64             `json:"contentLength"`
	ExpiresAt     time.Time         `json:"expiresAt"`
}

func toUploadTicketResponse(t media.UploadTicket) uploadTicketResponse {
	headers := make(map[string]string, len(t.Headers))
	for k, v := range t.Headers {
		headers[k] = v
	}
	return uploadTicketResponse{
		UploadURL:     t.UploadURL,
		Method:        t.Method,
		Headers:       headers,
		ContentLength: t.ContentLength,
		ExpiresAt:     t.ExpiresAt.UTC(),
	}
}

type createUploadResponse struct {
	Media  mediaResponse        `json:"media"`
	Upload uploadTicketResponse `json:"upload"`
}

type uploadURLResponse struct {
	MediaID string               `json:"mediaId"`
	Upload  uploadTicketResponse `json:"upload"`
}

// noStore marks responses that carry a presigned URL as uncacheable. The
// security-headers middleware sets the same value for every response; it
// is repeated here so these responses stay protected even if that default
// ever changes.
func noStore(w http.ResponseWriter) { w.Header().Set("Cache-Control", "no-store") }

// CreateUpload creates a media item awaiting its upload and returns a
// presigned upload for its source file (POST /v1/media).
func (h *Handlers) CreateUpload(w http.ResponseWriter, r *http.Request) {
	var req createUploadRequest
	if err := decodeJSONBody(r, &req); err != nil {
		if errors.Is(err, errInvalidBody) {
			middleware.WriteError(w, r, http.StatusBadRequest, response.CodeInvalidRequest,
				"request body must be one JSON object with only title, description, contentType and sizeBytes")
			return
		}
		h.bodyError(w, r, err)
		return
	}
	res, err := h.Uploads.CreateUpload(r.Context(), auth.PrincipalFrom(r.Context()), media.CreateUploadRequest{
		Title: req.Title, Description: req.Description, ContentType: req.ContentType, SizeBytes: req.SizeBytes,
	})
	if err != nil {
		h.serviceError(w, r, err)
		return
	}
	noStore(w)
	response.Data(w, http.StatusCreated, createUploadResponse{
		Media:  toMediaResponse(res.Item),
		Upload: toUploadTicketResponse(res.Upload),
	})
}

// IssueUploadURL returns a fresh presigned upload for media that is still
// awaiting its upload (POST /v1/media/{mediaID}/upload-url).
func (h *Handlers) IssueUploadURL(w http.ResponseWriter, r *http.Request) {
	if err := decodeEmptyBody(r); err != nil {
		h.bodyError(w, r, err)
		return
	}
	mediaID := r.PathValue("mediaID")
	ticket, err := h.Uploads.IssueUploadURL(r.Context(), auth.PrincipalFrom(r.Context()), mediaID)
	if err != nil {
		h.serviceError(w, r, err)
		return
	}
	noStore(w)
	response.Data(w, http.StatusOK, uploadURLResponse{MediaID: mediaID, Upload: toUploadTicketResponse(ticket)})
}

// CompleteUpload verifies the uploaded source and moves the media to
// uploaded (POST /v1/media/{mediaID}/complete).
func (h *Handlers) CompleteUpload(w http.ResponseWriter, r *http.Request) {
	if err := decodeEmptyBody(r); err != nil {
		h.bodyError(w, r, err)
		return
	}
	item, err := h.Uploads.CompleteUpload(r.Context(), auth.PrincipalFrom(r.Context()), r.PathValue("mediaID"))
	if err != nil {
		h.serviceError(w, r, err)
		return
	}
	noStore(w)
	response.Data(w, http.StatusOK, toMediaResponse(item))
}

// uploadError maps upload-specific service errors. It reports false for
// errors it does not handle.
func uploadError(w http.ResponseWriter, r *http.Request, err error) bool {
	switch {
	case errors.Is(err, media.ErrForbidden):
		middleware.WriteError(w, r, http.StatusForbidden, response.CodeForbidden, "not allowed to create media")
	case errors.Is(err, media.ErrUnsupportedContentType):
		middleware.WriteError(w, r, http.StatusBadRequest, response.CodeUnsupportedContentType, "contentType is not supported")
	case errors.Is(err, media.ErrInvalidUploadSize):
		middleware.WriteError(w, r, http.StatusBadRequest, response.CodeInvalidUploadSize, "sizeBytes is outside the allowed range")
	case errors.Is(err, media.ErrInvalidUpload):
		middleware.WriteError(w, r, http.StatusBadRequest, response.CodeInvalidRequest, "invalid upload request")
	case errors.Is(err, media.ErrNotPendingUpload):
		middleware.WriteError(w, r, http.StatusConflict, response.CodeInvalidState, "media is not awaiting an upload")
	case errors.Is(err, media.ErrUploadIncomplete):
		middleware.WriteError(w, r, http.StatusConflict, response.CodeUploadIncomplete, "the upload has not completed")
	case errors.Is(err, media.ErrUploadMismatch):
		middleware.WriteError(w, r, http.StatusConflict, response.CodeUploadMismatch, "the uploaded file does not match the declared upload")
	case errors.Is(err, media.ErrTooManyPendingUploads):
		middleware.WriteError(w, r, http.StatusConflict, response.CodePendingUploadLimit, "too many uploads are pending; complete or abandon one first")
	case errors.Is(err, media.ErrUploadUnavailable):
		middleware.WriteError(w, r, http.StatusServiceUnavailable, response.CodeServiceUnavailable, "service temporarily unavailable")
	default:
		return false
	}
	return true
}

// decodeJSONBody strictly decodes a required JSON object into v: the
// content type must be application/json, unknown fields are rejected and
// nothing but whitespace may follow the value.
func decodeJSONBody(r *http.Request, v any) error {
	if r.Body == nil || r.Body == http.NoBody {
		return errInvalidBody
	}
	data, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return errInvalidBody
	}
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		return errUnsupportedContentType
	}
	return decodeStrict(data, v)
}

// decodeStrict decodes exactly one JSON object from data into v, a pointer
// to a struct. It rejects: anything but an object (null, arrays, scalars);
// keys that are not exactly one of v's JSON field names (encoding/json
// would otherwise match names case-insensitively); duplicate keys; and any
// non-whitespace data after the object.
func decodeStrict(data []byte, v any) error {
	if err := checkObjectKeys(data, jsonFieldNames(v)); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return errInvalidBody
	}
	if len(bytes.TrimSpace(data[dec.InputOffset():])) != 0 {
		return errInvalidBody
	}
	return nil
}

// checkObjectKeys requires data to start with a JSON object whose keys are
// all in allowed, each appearing once.
func checkObjectKeys(data []byte, allowed map[string]bool) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return errInvalidBody
	}
	seen := map[string]bool{}
	for dec.More() {
		tok, err := dec.Token()
		key, ok := tok.(string)
		if err != nil || !ok || !allowed[key] || seen[key] {
			return errInvalidBody
		}
		seen[key] = true
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return errInvalidBody
		}
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return errInvalidBody
	}
	return nil
}

// jsonFieldNames returns the exact JSON names of the fields of the struct
// v points to.
func jsonFieldNames(v any) map[string]bool {
	names := map[string]bool{}
	t := reflect.TypeOf(v)
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return names
	}
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		switch name {
		case "-":
			continue
		case "":
			name = f.Name
		}
		names[name] = true
	}
	return names
}
