package config_test

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"media-api/internal/config"
	"media-api/internal/testutil"
)

const (
	testDBPassword = "pw-must-never-leak"
	prodDBURL      = "postgres://media_api:" + testDBPassword + "@db.internal.example:5432/media_api?sslmode=verify-full"
)

func prodPostgres(over map[string]string) map[string]string {
	env := map[string]string{"APP_STORAGE_DRIVER": "postgres", "APP_DATA_FILE": "", "DATABASE_URL": prodDBURL}
	for k, v := range over {
		env[k] = v
	}
	return env
}

func TestStorageDefaults(t *testing.T) {
	cfg, err := config.Load(testutil.Env(localEnv, nil))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Storage.Driver != config.StorageMemory {
		t.Fatalf("local default driver = %q, want memory", cfg.Storage.Driver)
	}
	// dev keeps the zero-config default too.
	dev := testutil.Env(prodEnv, map[string]string{"APP_ENV": "dev", "APP_STORAGE_DRIVER": "", "APP_DATA_FILE": ""})
	if cfg, err = config.Load(dev); err != nil || cfg.Storage.Driver != config.StorageMemory {
		t.Fatalf("dev default: %v %+v", err, cfg)
	}
}

func TestStoragePostgresProduction(t *testing.T) {
	cfg, err := config.Load(testutil.Env(prodEnv, prodPostgres(nil)))
	if err != nil {
		t.Fatal(err)
	}
	st := cfg.Storage
	if st.Driver != config.StoragePostgres || st.DatabaseURL.Reveal() != prodDBURL {
		t.Fatalf("storage = %+v", st)
	}
	if st.MaxOpenConns != 10 || st.MaxIdleConns != 5 || st.ConnMaxLifetime != 30*time.Minute ||
		st.ConnMaxIdleTime != 5*time.Minute || st.ConnectTimeout != 5*time.Second {
		t.Fatalf("pool defaults = %+v", st)
	}

	cfg, err = config.Load(testutil.Env(prodEnv, prodPostgres(map[string]string{
		"DATABASE_MAX_OPEN_CONNS":             "20",
		"DATABASE_MAX_IDLE_CONNS":             "20",
		"DATABASE_CONN_MAX_LIFETIME_SECONDS":  "600",
		"DATABASE_CONN_MAX_IDLE_TIME_SECONDS": "60",
		"DATABASE_CONNECT_TIMEOUT_SECONDS":    "3",
		"DATABASE_URL":                        "postgresql://u:p@db:5432/app?sslmode=require",
	})))
	if err != nil {
		t.Fatal(err)
	}
	if st := cfg.Storage; st.MaxOpenConns != 20 || st.MaxIdleConns != 20 || st.ConnMaxLifetime != 10*time.Minute ||
		st.ConnMaxIdleTime != time.Minute || st.ConnectTimeout != 3*time.Second {
		t.Fatalf("pool overrides = %+v", st)
	}
}

func TestStorageLocalPostgresWithoutTLS(t *testing.T) {
	cfg, err := config.Load(testutil.Env(localEnv, map[string]string{
		"APP_STORAGE_DRIVER": "postgres",
		"DATABASE_URL":       "postgres://media_api:pw@127.0.0.1:5433/media_api?sslmode=disable",
	}))
	if err != nil || cfg.Storage.Driver != config.StoragePostgres {
		t.Fatalf("local postgres: %v", err)
	}
}

func TestStorageRejectsInvalidConfiguration(t *testing.T) {
	cases := []struct {
		name, wantErr string
		base, over    map[string]string
	}{
		{"production must choose", "APP_STORAGE_DRIVER is required", prodEnv, map[string]string{"APP_STORAGE_DRIVER": ""}},
		{"staging must choose", "APP_STORAGE_DRIVER is required", prodEnv, map[string]string{"APP_ENV": "staging", "APP_STORAGE_DRIVER": ""}},
		{"unknown driver", "APP_STORAGE_DRIVER must be", prodEnv, map[string]string{"APP_STORAGE_DRIVER": "mysql"}},
		{"memory in prod needs data file", "APP_DATA_FILE is required in production", prodEnv, map[string]string{"APP_DATA_FILE": ""}},
		{"memory with DATABASE_URL", "DATABASE_URL is set but APP_STORAGE_DRIVER is memory", localEnv, map[string]string{"DATABASE_URL": prodDBURL}},
		{"postgres without URL", "DATABASE_URL is required", prodEnv, prodPostgres(map[string]string{"DATABASE_URL": ""})},
		{"postgres with data file", "APP_DATA_FILE applies only", prodEnv, prodPostgres(map[string]string{"APP_DATA_FILE": "/data.json"})},
		{"wrong scheme", "postgres:// or postgresql://", prodEnv, prodPostgres(map[string]string{"DATABASE_URL": "mysql://u:" + testDBPassword + "@h/db"})},
		{"no host", "must include a host", prodEnv, prodPostgres(map[string]string{"DATABASE_URL": "postgres:///db?sslmode=require"})},
		{"no database", "database name", prodEnv, prodPostgres(map[string]string{"DATABASE_URL": "postgres://u:" + testDBPassword + "@h:5432/?sslmode=require"})},
		{"unparseable", "not a valid URL", prodEnv, prodPostgres(map[string]string{"DATABASE_URL": "postgres://u:" + testDBPassword + "@h:5432/db%zz"})},
		{"bad sslmode", "sslmode must be one of", localEnv, map[string]string{"APP_STORAGE_DRIVER": "postgres", "DATABASE_URL": "postgres://h/db?sslmode=yes"}},
		{"no TLS in production", "sslmode must be require", prodEnv, prodPostgres(map[string]string{"DATABASE_URL": "postgres://u:" + testDBPassword + "@h:5432/db"})},
		{"TLS disabled in staging", "sslmode must be require", prodEnv, prodPostgres(map[string]string{"APP_ENV": "staging", "DATABASE_URL": "postgres://u:" + testDBPassword + "@h:5432/db?sslmode=disable"})},
		{"TLS preferred in dev", "sslmode must be require", prodEnv, prodPostgres(map[string]string{"APP_ENV": "dev", "DATABASE_URL": "postgres://u:" + testDBPassword + "@h:5432/db?sslmode=prefer"})},
		{"pool open too large", "DATABASE_MAX_OPEN_CONNS", prodEnv, prodPostgres(map[string]string{"DATABASE_MAX_OPEN_CONNS": "1000"})},
		{"pool idle above open", "DATABASE_MAX_IDLE_CONNS", prodEnv, prodPostgres(map[string]string{"DATABASE_MAX_OPEN_CONNS": "4", "DATABASE_MAX_IDLE_CONNS": "5"})},
		{"pool idle zero", "DATABASE_MAX_IDLE_CONNS", prodEnv, prodPostgres(map[string]string{"DATABASE_MAX_IDLE_CONNS": "0"})},
		{"lifetime too short", "DATABASE_CONN_MAX_LIFETIME_SECONDS", prodEnv, prodPostgres(map[string]string{"DATABASE_CONN_MAX_LIFETIME_SECONDS": "5"})},
		{"idle time too long", "DATABASE_CONN_MAX_IDLE_TIME_SECONDS", prodEnv, prodPostgres(map[string]string{"DATABASE_CONN_MAX_IDLE_TIME_SECONDS": "7200"})},
		{"connect timeout zero", "DATABASE_CONNECT_TIMEOUT_SECONDS", prodEnv, prodPostgres(map[string]string{"DATABASE_CONNECT_TIMEOUT_SECONDS": "0"})},
		{"non-integer pool", "DATABASE_MAX_OPEN_CONNS must be an integer", prodEnv, prodPostgres(map[string]string{"DATABASE_MAX_OPEN_CONNS": "many"})},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := config.Load(testutil.Env(c.base, c.over))
			if err == nil {
				t.Fatal("expected error")
			}
			if !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("error %q does not mention %q", err, c.wantErr)
			}
			if strings.Contains(err.Error(), testDBPassword) {
				t.Fatalf("error leaks the database password: %v", err)
			}
		})
	}
}

func TestSecretIsRedacted(t *testing.T) {
	cfg, err := config.Load(testutil.Env(prodEnv, prodPostgres(nil)))
	if err != nil {
		t.Fatal(err)
	}
	var logBuf strings.Builder
	slog.New(slog.NewJSONHandler(&logBuf, nil)).Info("cfg", slog.Any("storage", cfg.Storage), slog.Any("url", cfg.Storage.DatabaseURL))
	js, _ := json.Marshal(cfg.Storage)
	for name, out := range map[string]string{
		"%v":     fmt.Sprintf("%v", cfg.Storage),
		"%+v":    fmt.Sprintf("%+v", cfg),
		"%#v":    fmt.Sprintf("%#v", cfg.Storage),
		"Sprint": fmt.Sprint(cfg.Storage.DatabaseURL),
		"slog":   logBuf.String(),
		"json":   string(js),
	} {
		if strings.Contains(out, testDBPassword) || strings.Contains(out, "db.internal.example") {
			t.Errorf("%s output leaks DATABASE_URL: %s", name, out)
		}
		if !strings.Contains(out, "[REDACTED]") {
			t.Errorf("%s output does not show the redaction marker: %s", name, out)
		}
	}
}

func TestLoadMigrationConfig(t *testing.T) {
	mc, err := config.LoadMigrationConfig(testutil.Env(map[string]string{"APP_ENV": "production", "DATABASE_URL": prodDBURL}, nil))
	if err != nil {
		t.Fatal(err)
	}
	if mc.Env != config.EnvProduction || mc.Storage.Driver != config.StoragePostgres || mc.Storage.DatabaseURL.Reveal() != prodDBURL {
		t.Fatalf("migration config = %+v", mc)
	}
	for name, env := range map[string]map[string]string{
		"missing env":  {"DATABASE_URL": prodDBURL},
		"missing url":  {"APP_ENV": "local"},
		"prod no TLS":  {"APP_ENV": "production", "DATABASE_URL": "postgres://u:" + testDBPassword + "@h/db"},
		"bad pool int": {"APP_ENV": "local", "DATABASE_URL": "postgres://h/db", "DATABASE_MAX_OPEN_CONNS": "x"},
	} {
		if _, err := config.LoadMigrationConfig(testutil.Env(env, nil)); err == nil {
			t.Errorf("%s: expected error", name)
		} else if strings.Contains(err.Error(), testDBPassword) {
			t.Errorf("%s: error leaks password", name)
		}
	}
}
