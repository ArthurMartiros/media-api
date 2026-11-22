package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/MicahParks/keyfunc/v3"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"

	"media-api/internal/auth"
	"media-api/internal/authorization"
	"media-api/internal/cloudfront"
	"media-api/internal/config"
	"media-api/internal/handlers"
	"media-api/internal/media"
	"media-api/internal/middleware"
	"media-api/internal/repository"
	"media-api/internal/repository/memory"
	"media-api/internal/repository/postgres"
	"media-api/internal/security"
)

// Overrides let tests inject dependencies without touching AWS or a real
// identity provider. Production code passes the zero value.
type Overrides struct {
	KeyProvider security.PrivateKeyProvider
	KeySet      keyfunc.Keyfunc
	// Store replaces the configured repository. The caller keeps ownership:
	// App.Close does not close an injected store.
	Store repository.Store
	Now   func() time.Time
}

// App is the assembled application: the HTTP handler plus the resources it
// owns. Call Close after the HTTP server has drained.
type App struct {
	Handler http.Handler
	closers []func() error
}

// Close releases owned resources (database connections). It is safe to call
// more than once.
func (a *App) Close() error {
	var errs []error
	for i := len(a.closers) - 1; i >= 0; i-- {
		errs = append(errs, a.closers[i]())
	}
	a.closers = nil
	return errors.Join(errs...)
}

// Build assembles the application from validated configuration. It fails
// fast when the CloudFront signing key cannot be loaded or the configured
// database is unreachable or not migrated; a missing JWKS at startup is
// tolerated (requests are rejected and /readyz reports not-ready until keys
// are available). On error, everything Build opened is closed again.
func Build(ctx context.Context, cfg *config.Config, logger *slog.Logger, ov Overrides) (_ *App, err error) {
	app := &App{}
	defer func() {
		if err != nil {
			_ = app.Close()
		}
	}()

	now := ov.Now
	if now == nil {
		now = time.Now
	}

	// CloudFront signing key.
	kp := ov.KeyProvider
	if kp == nil {
		if kp, err = newKeyProvider(ctx, cfg); err != nil {
			return nil, err
		}
	}
	keyCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	key, err := kp.PrivateKey(keyCtx)
	cancel()
	if err != nil {
		return nil, fmt.Errorf("load CloudFront private key: %w", err)
	}
	signer, err := cloudfront.NewSigner(cfg.CloudFront.PublicKeyID, key, cloudfront.HashAlgorithm(cfg.CloudFront.HashAlgorithm))
	if err != nil {
		return nil, err
	}
	issuer, err := cloudfront.NewIssuer(signer, cloudfront.IssuerOptions{
		Domain:     cfg.CloudFront.Domain,
		PathPrefix: cfg.CloudFront.MediaPathPrefix,
		TTL:        cfg.CloudFront.PolicyTTL,
		Now:        now,
	})
	if err != nil {
		return nil, err
	}

	// JWT verification keys.
	keySet := ov.KeySet
	if keySet == nil {
		if cfg.JWT.JWKSFile != "" {
			logger.Warn("using local development JWKS file; this mode is rejected outside APP_ENV=local")
			keySet, err = auth.NewFileKeySet(cfg.JWT.JWKSFile)
		} else {
			keySet, err = auth.NewRemoteKeySet(ctx, auth.RemoteKeySetOptions{
				URL:             cfg.JWT.JWKSURL,
				RefreshInterval: cfg.JWT.JWKSRefreshInterval,
				Logger:          logger,
			})
		}
		if err != nil {
			return nil, err
		}
	}
	verifier, err := auth.NewJWTVerifier(keySet, auth.Options{
		Issuer:     cfg.JWT.Issuer,
		Audience:   cfg.JWT.Audience,
		Algorithms: cfg.JWT.AllowedAlgorithms,
		Leeway:     cfg.JWT.Leeway,
		RequireKID: cfg.JWT.RequireKID,
		Now:        ov.Now,
	})
	if err != nil {
		return nil, err
	}

	// Repositories.
	store := ov.Store
	if store == nil {
		var closeStore func() error
		if store, closeStore, err = newStore(ctx, cfg, logger); err != nil {
			return nil, err
		}
		if closeStore != nil {
			app.closers = append(app.closers, closeStore)
		}
	}

	authz := authorization.NewService(store, store, now)
	svc := media.NewService(media.Deps{Media: store, Access: store, Authz: authz, Issuer: issuer, Logger: logger, Now: now})

	h := &handlers.Handlers{
		Media: svc,
		Users: store,
		Cookies: cloudfront.CookieOptions{
			Domain:       cfg.CloudFront.CookieDomain,
			PathTemplate: cfg.CloudFront.CookiePath,
			Secure:       cfg.CloudFront.CookieSecure,
			HTTPOnly:     cfg.CloudFront.CookieHTTPOnly,
			SameSite:     cfg.CloudFront.CookieSameSite,
		},
		Checks: []handlers.ReadinessCheck{
			{Name: "jwks", Check: verifier.Ready},
			{Name: "signing_key", Check: func(context.Context) error { return nil }}, // loaded at startup or Build fails
			{Name: "repository", Check: store.Ping},
		},
		Logger: logger,
		Now:    now,
	}

	app.Handler = NewRouter(RouterOptions{
		Handlers:          h,
		Verifier:          verifier,
		Logger:            logger,
		AllowedOrigins:    cfg.App.AllowedOrigins,
		ClientIP:          middleware.ClientIPResolver{Trusted: cfg.App.TrustedProxies},
		HSTS:              !cfg.IsLocal(),
		MaxBodyBytes:      cfg.App.MaxBodyBytes,
		RequestTimeout:    cfg.App.RequestTimeout,
		IPPerSecond:       cfg.RateLimit.IPPerSecond,
		IPBurst:           cfg.RateLimit.IPBurst,
		PlaybackPerMinute: cfg.RateLimit.PlaybackPerMinute,
		PlaybackBurst:     cfg.RateLimit.PlaybackBurst,
	})
	return app, nil
}

// newStore constructs the repository selected by APP_STORAGE_DRIVER. Config
// validation guarantees the driver is known and, outside local/dev,
// explicitly chosen; there is no fallback between drivers.
func newStore(ctx context.Context, cfg *config.Config, logger *slog.Logger) (repository.Store, func() error, error) {
	switch cfg.Storage.Driver {
	case config.StoragePostgres:
		st := cfg.Storage
		s, err := postgres.Open(ctx, postgres.Options{
			URL:             st.DatabaseURL.Reveal(),
			MaxOpenConns:    st.MaxOpenConns,
			MaxIdleConns:    st.MaxIdleConns,
			ConnMaxLifetime: st.ConnMaxLifetime,
			ConnMaxIdleTime: st.ConnMaxIdleTime,
			ConnectTimeout:  st.ConnectTimeout,
		})
		if err != nil {
			return nil, nil, fmt.Errorf("open PostgreSQL storage: %w", err)
		}
		logger.Info("using PostgreSQL storage",
			slog.Int("max_open_conns", st.MaxOpenConns), slog.Int("max_idle_conns", st.MaxIdleConns))
		return s, s.Close, nil
	case config.StorageMemory:
		if cfg.App.DataFile != "" {
			s, err := memory.LoadFile(cfg.App.DataFile)
			return s, nil, err
		}
		logger.Warn("using built-in sample dataset")
		s, err := memory.New(memory.SampleDataset())
		return s, nil, err
	default:
		return nil, nil, fmt.Errorf("unsupported storage driver %q", cfg.Storage.Driver)
	}
}

func newKeyProvider(ctx context.Context, cfg *config.Config) (security.PrivateKeyProvider, error) {
	switch cfg.CloudFront.PrivateKeySource {
	case config.KeySourceSecretsManager:
		awsCfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(cfg.AWS.Region))
		if err != nil {
			return nil, fmt.Errorf("load AWS configuration: %w", err)
		}
		return security.SecretsManagerKeyProvider{
			Client:   secretsmanager.NewFromConfig(awsCfg),
			SecretID: cfg.AWS.SecretName,
		}, nil
	default:
		return security.FileKeyProvider{Path: cfg.CloudFront.PrivateKeyPath}, nil
	}
}

// NewHTTPServer returns an http.Server with conservative timeouts.
func NewHTTPServer(cfg *config.Config, handler http.Handler, logger *slog.Logger) *http.Server {
	return &http.Server{
		Addr:              net.JoinHostPort("", strconv.Itoa(cfg.App.Port)),
		Handler:           handler,
		ReadHeaderTimeout: cfg.App.ReadHeaderTimeout,
		ReadTimeout:       cfg.App.RequestTimeout,
		WriteTimeout:      cfg.App.RequestTimeout + 5*time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    32 << 10,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}
}

// Run serves until ctx is cancelled, then drains in-flight requests for up
// to shutdownTimeout.
func Run(ctx context.Context, srv *http.Server, shutdownTimeout time.Duration, logger *slog.Logger) error {
	errCh := make(chan error, 1)
	go func() {
		logger.Info("http server listening", slog.String("addr", srv.Addr))
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}

	logger.Info("shutdown signal received, draining connections", slog.Duration("timeout", shutdownTimeout))
	sctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil {
		return fmt.Errorf("graceful shutdown: %w", err)
	}
	logger.Info("server stopped")
	return <-errCh
}
