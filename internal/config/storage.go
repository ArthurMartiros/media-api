package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"strings"
	"time"
)

// Storage drivers.
const (
	StorageMemory   = "memory"
	StoragePostgres = "postgres"
)

// Secret holds a sensitive string. It formats as [REDACTED] with fmt, slog
// and encoding so that it cannot leak through accidental logging; call
// Reveal to obtain the value.
type Secret string

const redacted = "[REDACTED]"

// Reveal returns the secret value.
func (s Secret) Reveal() string { return string(s) }

// IsSet reports whether the secret is non-empty.
func (s Secret) IsSet() bool { return s != "" }

func (Secret) String() string               { return redacted }
func (Secret) GoString() string             { return `"` + redacted + `"` }
func (Secret) LogValue() slog.Value         { return slog.StringValue(redacted) }
func (Secret) MarshalText() ([]byte, error) { return []byte(redacted), nil }

// StorageConfig selects and configures the repository implementation.
type StorageConfig struct {
	Driver          string // memory | postgres
	DatabaseURL     Secret // postgres only
	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration
	ConnMaxIdleTime time.Duration
	ConnectTimeout  time.Duration
}

// MigrationConfig is the configuration of the `migrate` command, which only
// needs the environment and the database settings.
type MigrationConfig struct {
	Env     Environment
	Storage StorageConfig
}

// LoadMigrationConfig loads APP_ENV and the DATABASE_* settings for the
// migrate command. APP_STORAGE_DRIVER is ignored: migrations always target
// PostgreSQL.
func LoadMigrationConfig(lookup LookupFunc) (*MigrationConfig, error) {
	p := &parser{lookup: lookup}
	env := Environment(strings.ToLower(p.str("APP_ENV", "")))
	st := parseStorage(p, env)
	st.Driver = StoragePostgres
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	if !slices.Contains([]Environment{EnvLocal, EnvDev, EnvStaging, EnvProduction}, env) {
		add("APP_ENV is required (local, dev, staging, production)")
	}
	validatePostgres(st, env, add, &errs)
	if err := errors.Join(append(p.errs, errs...)...); err != nil {
		return nil, err
	}
	return &MigrationConfig{Env: env, Storage: st}, nil
}

func parseStorage(p *parser, env Environment) StorageConfig {
	def := ""
	if env == EnvLocal || env == EnvDev {
		// Preserve the zero-configuration developer experience. Staging and
		// production must choose explicitly, so they can never fall back to
		// in-memory storage by omission.
		def = StorageMemory
	}
	return StorageConfig{
		Driver:          strings.ToLower(p.str("APP_STORAGE_DRIVER", def)),
		DatabaseURL:     Secret(p.str("DATABASE_URL", "")),
		MaxOpenConns:    p.integer("DATABASE_MAX_OPEN_CONNS", 10),
		MaxIdleConns:    p.integer("DATABASE_MAX_IDLE_CONNS", 5),
		ConnMaxLifetime: p.seconds("DATABASE_CONN_MAX_LIFETIME_SECONDS", 1800),
		ConnMaxIdleTime: p.seconds("DATABASE_CONN_MAX_IDLE_TIME_SECONDS", 300),
		ConnectTimeout:  p.seconds("DATABASE_CONNECT_TIMEOUT_SECONDS", 5),
	}
}

// validateStorage checks driver selection and its interaction with
// APP_DATA_FILE.
func validateStorage(st StorageConfig, env Environment, dataFile string, add func(string, ...any), errs *[]error) {
	switch st.Driver {
	case "":
		add("APP_STORAGE_DRIVER is required when APP_ENV is %s (memory or postgres)", env)
	case StorageMemory:
		if st.DatabaseURL.IsSet() {
			add("DATABASE_URL is set but APP_STORAGE_DRIVER is memory; set APP_STORAGE_DRIVER=postgres or remove DATABASE_URL")
		}
		if env == EnvProduction && dataFile == "" {
			add("APP_DATA_FILE is required in production with APP_STORAGE_DRIVER=memory; built-in sample data is not allowed")
		}
	case StoragePostgres:
		if dataFile != "" {
			add("APP_DATA_FILE applies only to APP_STORAGE_DRIVER=memory; import data into PostgreSQL instead")
		}
		validatePostgres(st, env, add, errs)
	default:
		add("APP_STORAGE_DRIVER must be %q or %q", StorageMemory, StoragePostgres)
	}
}

var sslModes = []string{"disable", "allow", "prefer", "require", "verify-ca", "verify-full"}

func validatePostgres(st StorageConfig, env Environment, add func(string, ...any), errs *[]error) {
	if !st.DatabaseURL.IsSet() {
		add("DATABASE_URL is required when APP_STORAGE_DRIVER=postgres")
	} else if err := validateDatabaseURL(st.DatabaseURL.Reveal(), env); err != nil {
		add("DATABASE_URL: %w", err)
	}
	if st.MaxOpenConns < 1 || st.MaxOpenConns > 200 {
		add("DATABASE_MAX_OPEN_CONNS must be between 1 and 200")
	}
	if st.MaxIdleConns < 1 || st.MaxIdleConns > st.MaxOpenConns {
		add("DATABASE_MAX_IDLE_CONNS must be between 1 and DATABASE_MAX_OPEN_CONNS")
	}
	checkRange(errs, "DATABASE_CONN_MAX_LIFETIME_SECONDS", st.ConnMaxLifetime, time.Minute, 24*time.Hour)
	checkRange(errs, "DATABASE_CONN_MAX_IDLE_TIME_SECONDS", st.ConnMaxIdleTime, 10*time.Second, time.Hour)
	checkRange(errs, "DATABASE_CONNECT_TIMEOUT_SECONDS", st.ConnectTimeout, time.Second, time.Minute)
}

// validateDatabaseURL checks the structure of a postgres:// URL. Error
// messages never include the URL or any part of it, because it usually
// carries a password.
func validateDatabaseURL(raw string, env Environment) error {
	u, err := url.Parse(raw)
	if err != nil {
		return errors.New("is not a valid URL (expected postgres://user:password@host:5432/dbname?sslmode=verify-full)")
	}
	if u.Scheme != "postgres" && u.Scheme != "postgresql" {
		return errors.New("must use the postgres:// or postgresql:// scheme")
	}
	if u.Hostname() == "" {
		return errors.New("must include a host")
	}
	if strings.Trim(u.Path, "/") == "" {
		return errors.New("must include a database name")
	}
	mode := u.Query().Get("sslmode")
	if mode != "" && !slices.Contains(sslModes, mode) {
		return errors.New("sslmode must be one of " + strings.Join(sslModes, ", "))
	}
	// Like every other relaxed check, plaintext database connections are
	// accepted only in local development.
	if env != EnvLocal && mode != "require" && mode != "verify-ca" && mode != "verify-full" {
		return fmt.Errorf("sslmode must be require, verify-ca or verify-full when APP_ENV is %s (verify-full recommended)", env)
	}
	return nil
}
