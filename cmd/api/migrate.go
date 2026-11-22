package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"os/signal"
	"syscall"

	"media-api/internal/config"
	"media-api/internal/repository/memory"
	"media-api/internal/repository/postgres"
)

const migrateUsage = `usage: media-api migrate <command>

Commands:
  up                  apply all pending migrations (idempotent, safe to re-run)
  status              show applied and pending migrations
  seed-dev [-file F]  insert development data (built-in sample dataset, or the
                      JSON dataset F); refused unless APP_ENV is local or dev

Environment: APP_ENV, DATABASE_URL and the optional DATABASE_* pool settings.
The API never migrates on startup; run "migrate up" before deploying a release.
`

// migrateCommand implements `media-api migrate`. It returns a process exit
// code: 0 success, 1 failure, 2 usage error.
func migrateCommand(args []string, lookup config.LookupFunc, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, migrateUsage)
		return 2
	}
	sub, rest := args[0], args[1:]
	var seedFile string
	switch sub {
	case "up", "status":
		if len(rest) > 0 {
			fmt.Fprintf(stderr, "migrate %s takes no arguments\n", sub)
			return 2
		}
	case "seed-dev":
		fs := flag.NewFlagSet("seed-dev", flag.ContinueOnError)
		fs.SetOutput(stderr)
		fs.StringVar(&seedFile, "file", "", "JSON dataset (default: built-in sample dataset)")
		if err := fs.Parse(rest); err != nil || fs.NArg() > 0 {
			return 2
		}
	case "-h", "--help", "help":
		fmt.Fprint(stdout, migrateUsage)
		return 0
	default:
		fmt.Fprintf(stderr, "unknown migrate command %q\n\n%s", sub, migrateUsage)
		return 2
	}

	cfg, err := config.LoadMigrationConfig(lookup)
	if err != nil {
		fmt.Fprintf(stderr, "invalid configuration:\n%v\n", err)
		return 1
	}
	// Checked before connecting: sample data must never reach a staging or
	// production database, even by accident.
	if sub == "seed-dev" && cfg.Env != config.EnvLocal && cfg.Env != config.EnvDev {
		fmt.Fprintf(stderr, "refusing to seed development data when APP_ENV is %s\n", cfg.Env)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	db, err := connect(ctx, cfg.Storage)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer db.Close()

	switch sub {
	case "up":
		err = migrateUp(ctx, db, stdout)
	case "status":
		err = migrateStatus(ctx, db, stdout)
	case "seed-dev":
		err = seedDev(ctx, db, seedFile, stdout)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func connect(ctx context.Context, st config.StorageConfig) (*sql.DB, error) {
	db, err := postgres.OpenDB(postgres.Options{
		URL:             st.DatabaseURL.Reveal(),
		MaxOpenConns:    2,
		MaxIdleConns:    1,
		ConnMaxLifetime: st.ConnMaxLifetime,
		ConnMaxIdleTime: st.ConnMaxIdleTime,
		ConnectTimeout:  st.ConnectTimeout,
		ApplicationName: "media-api-migrate",
	})
	if err != nil {
		return nil, err
	}
	cctx, cancel := context.WithTimeout(ctx, st.ConnectTimeout)
	defer cancel()
	if err := db.PingContext(cctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("connect to PostgreSQL: %w", err)
	}
	return db, nil
}

func migrateUp(ctx context.Context, db *sql.DB, out io.Writer) error {
	applied, err := postgres.Migrate(ctx, db)
	for _, m := range applied {
		fmt.Fprintf(out, "applied %04d_%s\n", m.Version, m.Name)
	}
	if err != nil {
		return err
	}
	st, err := postgres.Status(ctx, db)
	if err != nil {
		return err
	}
	if len(applied) == 0 {
		fmt.Fprintf(out, "schema is up to date (version %d)\n", st.Current)
	} else {
		fmt.Fprintf(out, "schema is now at version %d\n", st.Current)
	}
	return nil
}

func migrateStatus(ctx context.Context, db *sql.DB, out io.Writer) error {
	st, err := postgres.Status(ctx, db)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "current version: %d\nlatest version:  %d\n", st.Current, st.Latest)
	if len(st.Pending) == 0 {
		fmt.Fprintln(out, "pending:         none")
		return nil
	}
	for _, m := range st.Pending {
		fmt.Fprintf(out, "pending:         %04d_%s\n", m.Version, m.Name)
	}
	return nil
}

func seedDev(ctx context.Context, db *sql.DB, file string, out io.Writer) error {
	st, err := postgres.Status(ctx, db)
	if err != nil {
		return err
	}
	if len(st.Pending) > 0 {
		return errors.New("schema has pending migrations; run `media-api migrate up` first")
	}
	ds := memory.SampleDataset()
	if file != "" {
		if ds, err = memory.ReadDatasetFile(file); err != nil {
			return err
		}
	}
	if err := ds.Validate(); err != nil {
		return err
	}
	res, err := postgres.Import(ctx, db, postgres.Dataset{Users: ds.Users, Media: ds.Media, Grants: ds.Grants})
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "inserted %d users, %d media, %d grants (existing rows were left unchanged)\n", res.Users, res.Media, res.Grants)
	return nil
}
