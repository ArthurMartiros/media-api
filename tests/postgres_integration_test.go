package tests

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"media-api/internal/config"
	"media-api/internal/repository/memory"
	"media-api/internal/repository/postgres"
	"media-api/internal/server"
	"media-api/internal/testutil"
	"media-api/internal/testutil/pgtest"
)

// seededSchema returns a migrated, isolated schema holding the sample
// dataset, i.e. the same data the memory driver serves by default.
func seededSchema(t *testing.T) *pgtest.Schema {
	t.Helper()
	s := pgtest.Migrated(t)
	ds := memory.SampleDataset()
	if _, err := postgres.Import(context.Background(), s.DB, postgres.Dataset{Users: ds.Users, Media: ds.Media, Grants: ds.Grants}); err != nil {
		t.Fatal(err)
	}
	return s
}

func postgresEnv(dbURL string) map[string]string {
	return map[string]string{"APP_STORAGE_DRIVER": "postgres", "DATABASE_URL": dbURL}
}

// TestPostgresDriverMatchesMemoryDriver drives the fully wired application
// over HTTP with each storage driver and requires identical API responses.
func TestPostgresDriverMatchesMemoryDriver(t *testing.T) {
	s := seededSchema(t)
	// This test sends ~300 requests from one IP; rate limiting has its own
	// tests and would only make the comparison timing-dependent here.
	limits := map[string]string{"RATE_LIMIT_IP_PER_SECOND": "10000", "RATE_LIMIT_IP_BURST": "10000", "RATE_LIMIT_PLAYBACK_PER_MINUTE": "10000", "RATE_LIMIT_PLAYBACK_BURST": "10000"}
	pgEnv := postgresEnv(s.URL)
	for k, v := range limits {
		pgEnv[k] = v
	}
	apps := map[string]*app{
		"memory":   newApp(t, limits, server.Overrides{}),
		"postgres": newApp(t, pgEnv, server.Overrides{}),
	}
	if apps["postgres"].cfg.Storage.Driver != config.StoragePostgres {
		t.Fatal("postgres app is not using the postgres driver")
	}

	type exchange struct{ method, path, sub string }
	var cases []exchange
	for _, sub := range []string{"user-alice", "user-bob", "user-carol", "user-dave", "user-stranger"} {
		cases = append(cases,
			exchange{http.MethodGet, "/v1/me", sub},
			exchange{http.MethodGet, "/v1/media", sub},
			exchange{http.MethodGet, "/v1/media?page_size=1", sub},
			exchange{http.MethodGet, "/v1/media?page_size=2", sub},
		)
		for _, id := range []string{"vid-alice-001", "vid-alice-002", "vid-alice-003", "vid-bob-001", "vid-dave-001", "vid-missing", "bad.id"} {
			cases = append(cases,
				exchange{http.MethodGet, "/v1/media/" + id, sub},
				exchange{http.MethodPost, "/v1/media/" + id + "/playback-session", sub},
			)
		}
	}

	for _, c := range cases {
		results := map[string]string{}
		for name, a := range apps {
			resp, env := a.do(t, c.method, c.path, testutil.Token(t, c.sub), nil)
			// Normalise per-request and time-dependent fields.
			var data any
			_ = json.Unmarshal(env.Data, &data)
			if m, ok := data.(map[string]any); ok {
				delete(m, "expiresAt")
				delete(m, "tokenExpiresAt")
			}
			code := ""
			if env.Error != nil {
				code = env.Error.Code
			}
			var page any
			if env.Pagination != nil {
				page = *env.Pagination
			}
			b, _ := json.Marshal([]any{resp.StatusCode, code, data, page, len(resp.Cookies())})
			results[name] = string(b)
		}
		if results["memory"] != results["postgres"] {
			t.Errorf("%s %s as %s differs:\n memory:   %s\n postgres: %s", c.method, c.path, c.sub, results["memory"], results["postgres"])
		}
	}

	// Follow the page tokens end to end on the postgres driver.
	pg := apps["postgres"]
	var ids []string
	path := "/v1/media?page_size=1"
	for range 10 {
		resp, env := pg.do(t, http.MethodGet, path, testutil.Token(t, "user-alice"), nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("list: %d", resp.StatusCode)
		}
		var items []struct{ ID string }
		_ = json.Unmarshal(env.Data, &items)
		for _, it := range items {
			ids = append(ids, it.ID)
		}
		if env.Pagination.NextPageToken == "" {
			break
		}
		path = "/v1/media?page_size=1&page_token=" + url.QueryEscape(env.Pagination.NextPageToken)
	}
	if strings.Join(ids, ",") != "vid-alice-001,vid-alice-002,vid-alice-003" {
		t.Fatalf("alice's pages = %v", ids)
	}

	resp, env := pg.do(t, http.MethodGet, "/readyz", "", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(env.Data), `"repository":"ok"`) {
		t.Fatalf("readyz: %d %s", resp.StatusCode, env.Data)
	}
}

// TestPostgresReadinessTracksDatabase makes the database unreachable for
// the application's role and checks that readiness fails without leaking
// details, requests fail closed, and both recover afterwards.
func TestPostgresReadinessTracksDatabase(t *testing.T) {
	s := seededSchema(t)
	ctx := context.Background()
	role := "r_" + strings.TrimPrefix(s.Name, "t_")
	for _, q := range []string{
		`CREATE ROLE ` + role + ` LOGIN`,
		`GRANT USAGE ON SCHEMA ` + s.Name + ` TO ` + role,
		`GRANT SELECT ON ALL TABLES IN SCHEMA ` + s.Name + ` TO ` + role,
	} {
		if _, err := s.DB.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	// Registered before newApp so it runs after the app's pool is closed.
	t.Cleanup(func() {
		_, _ = s.DB.ExecContext(context.Background(), `DROP OWNED BY `+role)
		_, _ = s.DB.ExecContext(context.Background(), `DROP ROLE `+role)
	})
	u, _ := url.Parse(s.URL)
	u.User = url.User(role)

	a := newApp(t, postgresEnv(u.String()), server.Overrides{})
	if resp, _ := a.do(t, http.MethodGet, "/readyz", "", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("initial readyz: %d", resp.StatusCode)
	}

	// Outage: no new logins, existing sessions killed.
	for _, q := range []string{
		`ALTER ROLE ` + role + ` NOLOGIN`,
		`SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = '` + role + `'`,
	} {
		if _, err := s.DB.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	resp, env := a.do(t, http.MethodGet, "/readyz", "", nil)
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(env.Data), `"repository":"unavailable"`) {
		t.Fatalf("readyz during outage: %d %s", resp.StatusCode, env.Data)
	}
	if strings.Contains(string(env.Data), role) || strings.Contains(string(env.Data), "127.0.0.1") {
		t.Fatal("readiness leaks database details")
	}
	if resp, _ := a.do(t, http.MethodGet, "/healthz", "", nil); resp.StatusCode != http.StatusOK {
		t.Fatal("liveness must not depend on the database")
	}
	resp, env = a.do(t, http.MethodPost, "/v1/media/vid-alice-001/playback-session", testutil.Token(t, "user-alice"), nil)
	if resp.StatusCode < 500 || len(resp.Cookies()) != 0 || env.Error == nil {
		t.Fatalf("playback during outage: %d cookies=%d", resp.StatusCode, len(resp.Cookies()))
	}

	// Recovery without restarting the process.
	if _, err := s.DB.ExecContext(ctx, `ALTER ROLE `+role+` LOGIN`); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		resp, _ := a.do(t, http.MethodGet, "/readyz", "", nil)
		if resp.StatusCode == http.StatusOK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("readiness did not recover")
		}
		time.Sleep(100 * time.Millisecond)
	}
	if resp, _ := a.do(t, http.MethodPost, "/v1/media/vid-alice-001/playback-session", testutil.Token(t, "user-alice"), nil); resp.StatusCode != http.StatusCreated {
		t.Fatalf("playback after recovery: %d", resp.StatusCode)
	}
}

func TestPostgresStartupRequiresMigrations(t *testing.T) {
	s := pgtest.New(t) // empty schema, never migrated
	cfg := loadConfig(t, postgresEnv(s.URL))
	_, err := server.Build(context.Background(), cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), server.Overrides{})
	if err == nil || !strings.Contains(err.Error(), "migrate up") {
		t.Fatalf("err = %v, want guidance to run migrations", err)
	}
}

// TestPostgresStartupFailsWhenUnreachable needs no database.
func TestPostgresStartupFailsWhenUnreachable(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	const password = "startup-pw-never-logged"
	cfg := loadConfig(t, map[string]string{
		"APP_STORAGE_DRIVER":               "postgres",
		"DATABASE_URL":                     fmt.Sprintf("postgres://media:%s@%s/media_test?sslmode=disable", password, addr),
		"DATABASE_CONNECT_TIMEOUT_SECONDS": "2",
	})
	start := time.Now()
	_, err = server.Build(context.Background(), cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), server.Overrides{})
	if err == nil || !strings.Contains(err.Error(), "open PostgreSQL storage") {
		t.Fatalf("err = %v, want a clear storage startup error", err)
	}
	if strings.Contains(err.Error(), password) {
		t.Fatalf("startup error leaks the database password: %v", err)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatal("startup did not fail fast")
	}
}

// loadConfig builds a valid local configuration with overrides.
func loadConfig(t *testing.T, env map[string]string) *config.Config {
	t.Helper()
	jwks := testutil.NewJWKSServer(t, &testutil.JWTKey(t).PublicKey)
	base := map[string]string{
		"APP_ENV": "local", "JWT_ISSUER": testutil.Issuer, "JWT_AUDIENCE": testutil.Audience, "JWT_JWKS_URL": jwks.URL,
		"CLOUDFRONT_DOMAIN": testutil.CFDomain, "CLOUDFRONT_PUBLIC_KEY_ID": testutil.CFKeyPairID,
		"CLOUDFRONT_PRIVATE_KEY_PATH": writeKeyFile(t),
	}
	cfg, err := config.Load(testutil.Env(base, env))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}
