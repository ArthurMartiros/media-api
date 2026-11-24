// Package handlers adapts HTTP requests to the media and auth use cases.
// Handlers only parse/validate transport input, call services and map
// results and errors to the JSON envelope; business rules live elsewhere.
package handlers

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"media-api/internal/auth"
	"media-api/internal/cloudfront"
	"media-api/internal/media"
	"media-api/internal/middleware"
	"media-api/internal/repository"
	"media-api/pkg/response"
)

// MediaService is the media use-case surface used by handlers.
type MediaService interface {
	List(ctx context.Context, p *auth.Principal, pageToken string, pageSize int) (media.Page, error)
	Get(ctx context.Context, p *auth.Principal, mediaID string) (media.Item, error)
	CreatePlaybackSession(ctx context.Context, p *auth.Principal, mediaID string) (cloudfront.Session, error)
}

// ReadinessCheck is a named dependency check for /readyz.
type ReadinessCheck struct {
	Name  string
	Check func(ctx context.Context) error
}

// Handlers holds HTTP handler dependencies.
type Handlers struct {
	Media MediaService
	// Uploads is nil when uploads are disabled (OBJECT_STORE_DRIVER=none);
	// the upload routes are then not registered.
	Uploads UploadService
	Users   repository.UserRepository
	Cookies cloudfront.CookieOptions
	Checks  []ReadinessCheck
	Logger  *slog.Logger
	Now     func() time.Time
}

func (h *Handlers) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

// Healthz is the liveness probe: the process is up and serving HTTP. It
// deliberately checks no dependencies.
func (h *Handlers) Healthz(w http.ResponseWriter, _ *http.Request) {
	response.Data(w, http.StatusOK, map[string]string{"status": "ok"})
}

// Readyz is the readiness probe: all dependencies required to serve
// authenticated traffic are available. Failure details are logged, not
// returned.
func (h *Handlers) Readyz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	checks := make(map[string]string, len(h.Checks))
	ready := true
	for _, c := range h.Checks {
		if err := c.Check(ctx); err != nil {
			ready = false
			checks[c.Name] = "unavailable"
			h.Logger.WarnContext(ctx, "readiness check failed", slog.String("check", c.Name), slog.String("error", err.Error()))
			continue
		}
		checks[c.Name] = "ok"
	}
	body := map[string]any{"status": "ready", "checks": checks}
	if !ready {
		body["status"] = "not_ready"
		response.Data(w, http.StatusServiceUnavailable, body)
		return
	}
	response.Data(w, http.StatusOK, body)
}

type meResponse struct {
	Subject     string    `json:"subject"`
	Issuer      string    `json:"issuer"`
	Email       string    `json:"email,omitempty"`
	DisplayName string    `json:"displayName,omitempty"`
	Registered  bool      `json:"registered"`
	TokenExpiry time.Time `json:"tokenExpiresAt"`
}

// Me returns the authenticated identity and, if known, the user profile.
func (h *Handlers) Me(w http.ResponseWriter, r *http.Request) {
	p := auth.PrincipalFrom(r.Context())
	if p == nil {
		middleware.WriteError(w, r, http.StatusUnauthorized, response.CodeUnauthorized, "authentication required")
		return
	}
	out := meResponse{Subject: p.Subject, Issuer: p.Issuer, Email: p.Email, TokenExpiry: p.ExpiresAt.UTC()}
	u, err := h.Users.GetUser(r.Context(), p.Subject)
	switch {
	case err == nil && !u.Disabled:
		out.Registered = true
		out.DisplayName = u.DisplayName
		if u.Email != "" {
			out.Email = u.Email
		}
	case err != nil && !errors.Is(err, repository.ErrNotFound):
		h.internalError(w, r, err)
		return
	}
	response.Data(w, http.StatusOK, out)
}

type mediaResponse struct {
	ID                string    `json:"id"`
	Title             string    `json:"title"`
	Description       string    `json:"description"`
	DurationSeconds   int       `json:"durationSeconds"`
	Status            string    `json:"status"`
	Access            string    `json:"access"`
	PlaybackAvailable bool      `json:"playbackAvailable"`
	CreatedAt         time.Time `json:"createdAt"`
}

func toMediaResponse(it media.Item) mediaResponse {
	m := it.Media
	return mediaResponse{
		ID:                m.ID,
		Title:             m.Title,
		Description:       m.Description,
		DurationSeconds:   m.DurationSeconds,
		Status:            string(m.Status),
		Access:            string(it.Access),
		PlaybackAvailable: m.Status == repository.MediaStatusReady,
		CreatedAt:         m.CreatedAt,
	}
}

// ListMedia lists media the caller may view.
// Query: page_size (1..100, default 20), page_token (opaque).
func (h *Handlers) ListMedia(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	pageSize := 0
	if v := q.Get("page_size"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > media.MaxPageSize {
			middleware.WriteError(w, r, http.StatusBadRequest, response.CodeInvalidRequest, "page_size must be an integer between 1 and 100")
			return
		}
		pageSize = n
	}
	if len(q["page_size"]) > 1 || len(q["page_token"]) > 1 {
		middleware.WriteError(w, r, http.StatusBadRequest, response.CodeInvalidRequest, "query parameters must not be repeated")
		return
	}
	page, err := h.Media.List(r.Context(), auth.PrincipalFrom(r.Context()), q.Get("page_token"), pageSize)
	if err != nil {
		h.serviceError(w, r, err)
		return
	}
	items := make([]mediaResponse, 0, len(page.Items))
	for _, it := range page.Items {
		items = append(items, toMediaResponse(it))
	}
	if pageSize == 0 {
		pageSize = media.DefaultPageSize
	}
	response.Page(w, items, response.Pagination{PageSize: pageSize, NextPageToken: page.NextPageToken})
}

// GetMedia returns metadata for one media item.
func (h *Handlers) GetMedia(w http.ResponseWriter, r *http.Request) {
	it, err := h.Media.Get(r.Context(), auth.PrincipalFrom(r.Context()), r.PathValue("mediaID"))
	if err != nil {
		h.serviceError(w, r, err)
		return
	}
	response.Data(w, http.StatusOK, toMediaResponse(it))
}

type playbackResponse struct {
	MediaID     string    `json:"mediaId"`
	PlaybackURL string    `json:"playbackUrl"`
	Resource    string    `json:"resource"`
	ExpiresAt   time.Time `json:"expiresAt"`
	CookieNames []string  `json:"cookieNames"`
}

// CreatePlaybackSession authorizes playback and sets the CloudFront signed
// cookies. Cookie values are only ever sent in Set-Cookie headers, never in
// the JSON body, so they stay inaccessible to scripts when HttpOnly.
//
// The request body is optional; when present it must be an empty JSON
// object. No client-supplied resource paths are accepted.
func (h *Handlers) CreatePlaybackSession(w http.ResponseWriter, r *http.Request) {
	if err := decodeEmptyBody(r); err != nil {
		h.bodyError(w, r, err)
		return
	}
	sess, err := h.Media.CreatePlaybackSession(r.Context(), auth.PrincipalFrom(r.Context()), r.PathValue("mediaID"))
	if err != nil {
		h.serviceError(w, r, err)
		return
	}
	cookies := h.Cookies.HTTPCookies(sess, h.now())
	names := make([]string, 0, len(cookies))
	for _, c := range cookies {
		http.SetCookie(w, c)
		names = append(names, c.Name)
	}
	response.Data(w, http.StatusCreated, playbackResponse{
		MediaID:     sess.MediaID,
		PlaybackURL: sess.PlaybackURL,
		Resource:    sess.Resource,
		ExpiresAt:   sess.ExpiresAt,
		CookieNames: names,
	})
}

// NotFound is the JSON fallback for unknown routes.
func NotFound(w http.ResponseWriter, r *http.Request) {
	middleware.WriteError(w, r, http.StatusNotFound, response.CodeNotFound, "resource not found")
}

// MethodNotAllowed returns a JSON 405 with an Allow header.
func MethodNotAllowed(allow string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Allow", allow)
		middleware.WriteError(w, r, http.StatusMethodNotAllowed, response.CodeMethodNotAllowed, "method not allowed")
	}
}

var (
	errUnsupportedContentType = errors.New("unsupported content type")
	errInvalidBody            = errors.New("invalid body")
)

func decodeEmptyBody(r *http.Request) error {
	if r.Body == nil || r.Body == http.NoBody {
		return nil
	}
	data, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	if len(data) == 0 {
		return nil
	}
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		return errUnsupportedContentType
	}
	var body struct{}
	return decodeStrict(data, &body)
}

func (h *Handlers) bodyError(w http.ResponseWriter, r *http.Request, err error) {
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		middleware.WriteError(w, r, http.StatusRequestEntityTooLarge, response.CodePayloadTooLarge, "request body too large")
	case errors.Is(err, errUnsupportedContentType):
		middleware.WriteError(w, r, http.StatusUnsupportedMediaType, response.CodeUnsupportedMedia, "request body must be application/json")
	default:
		middleware.WriteError(w, r, http.StatusBadRequest, response.CodeInvalidRequest, "request body must be empty or an empty JSON object")
	}
}

// serviceError maps use-case errors to HTTP responses. Client messages are
// static; error details are only logged for unexpected errors.
func (h *Handlers) serviceError(w http.ResponseWriter, r *http.Request, err error) {
	if uploadError(w, r, err) {
		return
	}
	switch {
	case errors.Is(err, media.ErrUnauthenticated):
		middleware.WriteError(w, r, http.StatusUnauthorized, response.CodeUnauthorized, "authentication required")
	case errors.Is(err, media.ErrInvalidMediaID):
		middleware.WriteError(w, r, http.StatusBadRequest, response.CodeInvalidRequest, "mediaID is invalid")
	case errors.Is(err, media.ErrInvalidPageToken):
		middleware.WriteError(w, r, http.StatusBadRequest, response.CodeInvalidRequest, "page_token is invalid")
	case errors.Is(err, media.ErrInvalidPageSize):
		middleware.WriteError(w, r, http.StatusBadRequest, response.CodeInvalidRequest, "page_size must be an integer between 1 and 100")
	case errors.Is(err, media.ErrNotFound):
		middleware.WriteError(w, r, http.StatusNotFound, response.CodeNotFound, "media not found")
	case errors.Is(err, media.ErrNotPlayable):
		middleware.WriteError(w, r, http.StatusConflict, response.CodeConflict, "media is not ready for playback")
	case errors.Is(err, context.DeadlineExceeded):
		h.Logger.WarnContext(r.Context(), "request timed out", slog.String("request_id", middleware.RequestIDFrom(r.Context())))
		middleware.WriteError(w, r, http.StatusServiceUnavailable, response.CodeServiceUnavailable, "service temporarily unavailable")
	default:
		h.internalError(w, r, err)
	}
}

// urlPattern matches absolute URLs inside error text.
var urlPattern = regexp.MustCompile(`(?i)\bhttps?://\S+`)

func (h *Handlers) internalError(w http.ResponseWriter, r *http.Request, err error) {
	// Error text is logged for diagnosis, but any URL in it is redacted: a
	// wrapped storage or transport error could carry a presigned or
	// storage URL.
	h.Logger.ErrorContext(r.Context(), "internal error",
		slog.String("request_id", middleware.RequestIDFrom(r.Context())),
		slog.String("error", urlPattern.ReplaceAllString(err.Error(), "[REDACTED-URL]")))
	middleware.WriteError(w, r, http.StatusInternalServerError, response.CodeInternal, "internal server error")
}
