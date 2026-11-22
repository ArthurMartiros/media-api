// Command api runs the media-api HTTP server.
//
// Usage:
//
//	media-api                          start the server (configuration from env)
//	media-api healthcheck              probe /healthz on localhost (container HEALTHCHECK)
//	media-api version                  print the build version
//	media-api migrate up|status        apply / inspect PostgreSQL schema migrations
//	media-api migrate seed-dev [-file] load development data (local/dev only)
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"media-api/internal/config"
	"media-api/internal/server"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) > 0 {
		switch args[0] {
		case "healthcheck":
			return healthcheck()
		case "migrate":
			return migrateCommand(args[1:], os.LookupEnv, os.Stdout, os.Stderr)
		case "version":
			fmt.Println(version)
			return 0
		default:
			fmt.Fprintf(os.Stderr, "unknown command %q\n", args[0])
			return 2
		}
	}

	cfg, err := config.LoadFromEnv()
	if err != nil {
		// Configuration errors name variables, never their values.
		fmt.Fprintf(os.Stderr, "invalid configuration:\n%v\n", err)
		return 1
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: cfg.App.LogLevel})).
		With(slog.String("service", "media-api"), slog.String("version", version), slog.String("env", string(cfg.App.Env)))
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	app, err := server.Build(ctx, cfg, logger, server.Overrides{})
	if err != nil {
		logger.Error("startup failed", slog.String("error", err.Error()))
		return 1
	}
	// Runs after Run returns, i.e. once in-flight requests have drained.
	defer func() {
		if err := app.Close(); err != nil {
			logger.Error("closing resources failed", slog.String("error", err.Error()))
		}
	}()
	logger.Info("configuration loaded",
		slog.String("cloudfront_domain", cfg.CloudFront.Domain),
		slog.String("cloudfront_public_key_id", cfg.CloudFront.PublicKeyID),
		slog.String("cloudfront_hash_algorithm", cfg.CloudFront.HashAlgorithm),
		slog.String("private_key_source", cfg.CloudFront.PrivateKeySource),
		slog.String("storage_driver", cfg.Storage.Driver),
		slog.Duration("policy_ttl", cfg.CloudFront.PolicyTTL),
		slog.String("jwt_issuer", cfg.JWT.Issuer),
		slog.Any("allowed_origins", cfg.App.AllowedOrigins))

	srv := server.NewHTTPServer(cfg, app.Handler, logger)
	if err := server.Run(ctx, srv, cfg.App.ShutdownTimeout, logger); err != nil {
		logger.Error("server error", slog.String("error", err.Error()))
		return 1
	}
	return 0
}

// healthcheck performs a liveness probe against the local server. It lets
// distroless images (no shell, no curl) implement Docker HEALTHCHECK.
func healthcheck() int {
	port := 8080
	if v := os.Getenv("APP_PORT"); v != "" {
		if p, err := strconv.Atoi(v); err == nil && p > 0 && p < 65536 {
			port = p
		}
	}
	client := &http.Client{Timeout: 2 * time.Second}
	// #nosec G704 -- fixed loopback URL; the port is a validated integer.
	resp, err := client.Get("http://127.0.0.1:" + strconv.Itoa(port) + "/healthz")
	if err != nil {
		fmt.Fprintln(os.Stderr, "healthcheck failed:", err)
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintln(os.Stderr, "healthcheck failed: status", resp.StatusCode)
		return 1
	}
	return 0
}
