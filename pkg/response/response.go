// Package response writes the consistent JSON envelopes used by every API
// endpoint.
//
// Success responses:
//
//	{"data": {...}, "pagination": {...}}
//
// Error responses:
//
//	{"error": {"code": "not_found", "message": "media not found", "requestId": "..."}}
//
// Error messages are always caller-safe, static strings. Internal error
// details must never be passed to this package.
package response

import (
	"encoding/json"
	"net/http"
)

// Stable, machine-readable error codes.
const (
	CodeInvalidRequest     = "invalid_request"
	CodeUnauthorized       = "unauthorized"
	CodeForbidden          = "forbidden"
	CodeNotFound           = "not_found"
	CodeMethodNotAllowed   = "method_not_allowed"
	CodeConflict           = "conflict"
	CodePayloadTooLarge    = "payload_too_large"
	CodeUnsupportedMedia   = "unsupported_media_type"
	CodeRateLimited        = "rate_limited"
	CodeInternal           = "internal_error"
	CodeServiceUnavailable = "service_unavailable"

	// Upload workflow codes.
	CodeUnsupportedContentType = "unsupported_content_type"
	CodeInvalidUploadSize      = "invalid_upload_size"
	CodeInvalidState           = "invalid_state"
	CodeUploadIncomplete       = "upload_incomplete"
	CodeUploadMismatch         = "upload_mismatch"
	CodePendingUploadLimit     = "pending_upload_limit"
)

// Envelope is the top-level JSON document.
type Envelope struct {
	Data       any         `json:"data,omitempty"`
	Pagination *Pagination `json:"pagination,omitempty"`
	Error      *ErrorBody  `json:"error,omitempty"`
}

// Pagination describes cursor-based pagination state.
type Pagination struct {
	PageSize      int    `json:"pageSize"`
	NextPageToken string `json:"nextPageToken,omitempty"`
}

// ErrorBody is the error object inside an error envelope.
type ErrorBody struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	RequestID string `json:"requestId,omitempty"`
}

// JSON writes v as a JSON response with the given status code.
func JSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(true)
	// An encoding error here means the client went away or the value is
	// not serializable (a programming error caught by tests); headers are
	// already sent so there is nothing useful left to do.
	_ = enc.Encode(v)
}

// Data writes a success envelope.
func Data(w http.ResponseWriter, status int, data any) {
	JSON(w, status, Envelope{Data: data})
}

// Page writes a success envelope with pagination metadata.
func Page(w http.ResponseWriter, data any, p Pagination) {
	JSON(w, http.StatusOK, Envelope{Data: data, Pagination: &p})
}

// Error writes an error envelope. message must be safe to show to clients.
func Error(w http.ResponseWriter, status int, code, message, requestID string) {
	JSON(w, status, Envelope{Error: &ErrorBody{Code: code, Message: message, RequestID: requestID}})
}
