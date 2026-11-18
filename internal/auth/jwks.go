package auth

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/MicahParks/keyfunc/v3"
	"golang.org/x/time/rate"
)

// RemoteKeySetOptions configures JWKS discovery over HTTPS.
type RemoteKeySetOptions struct {
	URL             string
	RefreshInterval time.Duration
	HTTPTimeout     time.Duration
	HTTPClient      *http.Client
	Logger          *slog.Logger
}

// NewRemoteKeySet creates a key set that fetches the JWKS from opts.URL,
// refreshes it in the background and, rate-limited, on unknown key IDs
// (key rotation).
//
// If the identity provider is unreachable at startup the key set starts
// empty: every token is rejected (no insecure fallback) and the readiness
// probe reports not-ready until a refresh succeeds.
func NewRemoteKeySet(ctx context.Context, opts RemoteKeySetOptions) (keyfunc.Keyfunc, error) {
	if opts.URL == "" {
		return nil, errors.New("auth: JWKS URL is required")
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	timeout := opts.HTTPTimeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{
			Timeout: timeout,
			// Never follow redirects to a different JWKS host silently.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	noErrFirst := true
	kf, err := keyfunc.NewDefaultOverrideCtx(ctx, []string{opts.URL}, keyfunc.Override{
		Client:                    client,
		HTTPTimeout:               timeout,
		NoErrorReturnFirstHTTPReq: &noErrFirst,
		RefreshInterval:           opts.RefreshInterval,
		RefreshUnknownKID:         rate.NewLimiter(rate.Every(time.Minute), 1),
		RateLimitWaitMax:          2 * time.Second,
		RefreshErrorHandlerFunc: func(u string) func(context.Context, error) {
			return func(ctx context.Context, err error) {
				logger.WarnContext(ctx, "JWKS refresh failed", slog.String("jwks_url", u), slog.String("error", err.Error()))
			}
		},
	})
	if err != nil {
		return nil, fmt.Errorf("auth: create JWKS client: %w", err)
	}
	return kf, nil
}

// NewFileKeySet loads a static JWKS document from disk. It exists only for
// local development (configuration rejects it outside APP_ENV=local); the
// verification path is identical to production.
func NewFileKeySet(path string) (keyfunc.Keyfunc, error) {
	// #nosec G304 -- operator-supplied development configuration.
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return nil, fmt.Errorf("auth: open JWKS file: %w", err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("auth: read JWKS file: %w", err)
	}
	kf, err := keyfunc.NewJWKSetJSON(data)
	if err != nil {
		return nil, fmt.Errorf("auth: parse JWKS file: %w", err)
	}
	return kf, nil
}
