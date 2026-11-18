// Package server wires configuration, dependencies, middleware and routes,
// and runs the HTTP server with graceful shutdown.
package server

import (
	"log/slog"
	"net/http"
	"time"

	"golang.org/x/time/rate"

	"media-api/internal/auth"
	"media-api/internal/handlers"
	"media-api/internal/middleware"
)

// RouterOptions configure the HTTP routing and middleware chain.
type RouterOptions struct {
	Handlers       *handlers.Handlers
	Verifier       auth.Verifier
	Logger         *slog.Logger
	AllowedOrigins []string
	ClientIP       middleware.ClientIPResolver
	HSTS           bool
	MaxBodyBytes   int64
	RequestTimeout time.Duration
	// Rate limits.
	IPPerSecond       float64
	IPBurst           int
	PlaybackPerMinute int
	PlaybackBurst     int
}

// NewRouter builds the complete HTTP handler.
//
// Chain (outermost first): request ID → panic recovery → access log →
// security headers → CORS → body limit → timeout → routes. Routes under /v1
// additionally pass per-IP rate limiting and JWT authentication; the
// playback-session route is also rate limited per authenticated subject.
func NewRouter(o RouterOptions) http.Handler {
	h := o.Handlers
	ipLimiter := middleware.NewKeyedLimiter(rate.Limit(o.IPPerSecond), o.IPBurst)
	playbackLimiter := middleware.NewKeyedLimiter(rate.Limit(float64(o.PlaybackPerMinute)/60), o.PlaybackBurst)

	protected := func(hf http.HandlerFunc) http.Handler {
		return middleware.Chain(hf,
			middleware.RateLimit(ipLimiter, func(r *http.Request) string { return "ip:" + o.ClientIP.ClientIP(r) }),
			middleware.Authenticate(o.Verifier, o.Logger),
		)
	}

	mux := http.NewServeMux()
	route := func(method, path string, handler http.Handler) {
		mux.Handle(method+" "+path, handler)
		allow := method
		if method == http.MethodGet {
			allow = "GET, HEAD"
		}
		mux.Handle(path, handlers.MethodNotAllowed(allow))
	}

	route(http.MethodGet, "/healthz", http.HandlerFunc(h.Healthz))
	route(http.MethodGet, "/readyz", http.HandlerFunc(h.Readyz))
	route(http.MethodGet, "/v1/me", protected(h.Me))
	route(http.MethodGet, "/v1/media", protected(h.ListMedia))
	route(http.MethodGet, "/v1/media/{mediaID}", protected(h.GetMedia))
	route(http.MethodPost, "/v1/media/{mediaID}/playback-session", middleware.Chain(
		http.HandlerFunc(h.CreatePlaybackSession),
		middleware.RateLimit(ipLimiter, func(r *http.Request) string { return "ip:" + o.ClientIP.ClientIP(r) }),
		middleware.Authenticate(o.Verifier, o.Logger),
		middleware.RateLimit(playbackLimiter, middleware.SubjectKey),
	))
	mux.HandleFunc("/", handlers.NotFound)

	return middleware.Chain(mux,
		middleware.RequestID,
		middleware.Recover(o.Logger),
		middleware.AccessLog(o.Logger),
		middleware.SecurityHeaders(o.HSTS),
		middleware.CORS(o.AllowedOrigins),
		middleware.MaxBodyBytes(o.MaxBodyBytes),
		middleware.Timeout(o.RequestTimeout),
	)
}
