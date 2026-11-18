package middleware

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"media-api/internal/auth"
	"media-api/pkg/response"
)

// Authenticate requires a valid "Authorization: Bearer <JWT>" header and
// stores the verified principal in the request context. Identity is never
// taken from query parameters, cookies or request bodies.
func Authenticate(v auth.Verifier, logger *slog.Logger) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token, ok := bearerToken(r)
			if !ok {
				unauthorized(w, r, "missing or malformed bearer token")
				return
			}
			p, err := v.Verify(r.Context(), token)
			if err != nil {
				// Log the reason server-side; never echo it or the token.
				reason := err.Error()
				if !errors.Is(err, auth.ErrInvalidToken) {
					reason = "verifier error"
				}
				logger.InfoContext(r.Context(), "authentication failed",
					slog.String("request_id", RequestIDFrom(r.Context())),
					slog.String("reason", reason))
				unauthorized(w, r, "invalid or expired token")
				return
			}
			next.ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), p)))
		})
	}
}

func bearerToken(r *http.Request) (string, bool) {
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		return "", false
	}
	scheme, token, found := strings.Cut(values[0], " ")
	if !found || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	token = strings.TrimSpace(token)
	if token == "" || strings.ContainsAny(token, " \t") {
		return "", false
	}
	return token, true
}

func unauthorized(w http.ResponseWriter, r *http.Request, msg string) {
	w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
	WriteError(w, r, http.StatusUnauthorized, response.CodeUnauthorized, msg)
}

// SubjectKey returns the authenticated subject for per-user rate limiting.
func SubjectKey(r *http.Request) string {
	if p := auth.PrincipalFrom(r.Context()); p != nil {
		return "sub:" + p.Subject
	}
	return ""
}
