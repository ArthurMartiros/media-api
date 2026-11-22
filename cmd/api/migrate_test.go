package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"media-api/internal/repository/memory"
	"media-api/internal/repository/postgres"
	"media-api/internal/testutil"
	"media-api/internal/testutil/pgtest"
)

func runMigrate(env map[string]string, args ...string) (code int, stdout, stderr string) {
	var out, errOut bytes.Buffer
	code = migrateCommand(args, testutil.Env(env, nil), &out, &errOut)
	return code, out.String(), errOut.String()
}

func closedPortURL(t *testing.T, password string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return "postgres://media:" + password + "@" + addr + "/media_test?sslmode=disable"
}

func TestMigrateUsage(t *testing.T) {
	env := map[string]string{"APP_ENV": "local", "DATABASE_URL": "postgres://h/db"}
	for _, args := range [][]string{nil, {"sideways"}, {"up", "extra"}, {"status", "x"}, {"seed-dev", "-bogus"}, {"seed-dev", "stray"}} {
		if code, _, _ := runMigrate(env, args...); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
	if code, out, _ := runMigrate(env, "help"); code != 0 || !strings.Contains(out, "seed-dev") {
		t.Errorf("help: %d %q", code, out)
	}
}

func TestMigrateConfigAndConnectionErrors(t *testing.T) {
	const pw = "migrate-pw-never-printed"
	if code, _, errOut := runMigrate(map[string]string{"APP_ENV": "local"}, "up"); code != 1 || !strings.Contains(errOut, "DATABASE_URL is required") {
		t.Errorf("missing URL: %d %q", code, errOut)
	}
	code, _, errOut := runMigrate(map[string]string{"APP_ENV": "local", "DATABASE_URL": closedPortURL(t, pw), "DATABASE_CONNECT_TIMEOUT_SECONDS": "2"}, "status")
	if code != 1 || !strings.Contains(errOut, "connect to PostgreSQL") || strings.Contains(errOut, pw) {
		t.Errorf("unreachable: %d %q", code, errOut)
	}
}

func TestSeedDevRefusedOutsideDevelopment(t *testing.T) {
	for _, env := range []string{"staging", "production"} {
		// The refusal happens before any connection attempt: this URL points
		// at a closed port and would otherwise produce a connection error.
		code, _, errOut := runMigrate(map[string]string{
			"APP_ENV":      env,
			"DATABASE_URL": strings.Replace(closedPortURL(t, "x"), "sslmode=disable", "sslmode=verify-full", 1),
		}, "seed-dev")
		if code != 1 || !strings.Contains(errOut, "refusing to seed") {
			t.Errorf("%s: %d %q", env, code, errOut)
		}
	}
}

func TestMigrateCommandAgainstDatabase(t *testing.T) {
	s := pgtest.New(t)
	env := map[string]string{"APP_ENV": "local", "DATABASE_URL": s.URL}

	code, out, errOut := runMigrate(env, "status")
	if code != 0 || !strings.Contains(out, "current version: 0") || !strings.Contains(out, "0001_initial_schema") {
		t.Fatalf("status before: %d %q %q", code, out, errOut)
	}
	// Seeding an unmigrated database is refused.
	if code, _, errOut := runMigrate(env, "seed-dev"); code != 1 || !strings.Contains(errOut, "migrate up") {
		t.Fatalf("seed before migrate: %d %q", code, errOut)
	}
	if code, out, errOut = runMigrate(env, "up"); code != 0 || !strings.Contains(out, "applied 0001_initial_schema") {
		t.Fatalf("up: %d %q %q", code, out, errOut)
	}
	if code, out, _ = runMigrate(env, "up"); code != 0 || !strings.Contains(out, "up to date") {
		t.Fatalf("second up: %d %q", code, out)
	}
	if code, out, _ = runMigrate(env, "status"); code != 0 || !strings.Contains(out, "pending:         none") {
		t.Fatalf("status after: %d %q", code, out)
	}

	if code, out, errOut = runMigrate(env, "seed-dev"); code != 0 || !strings.Contains(out, "inserted 4 users, 5 media, 2 grants") {
		t.Fatalf("seed: %d %q %q", code, out, errOut)
	}
	if code, out, _ = runMigrate(env, "seed-dev"); code != 0 || !strings.Contains(out, "inserted 0 users, 0 media, 0 grants") {
		t.Fatalf("re-seed: %d %q", code, out)
	}

	// Seeding from a file validates the dataset before writing anything.
	dir := t.TempDir()
	good := memory.Dataset{Users: memory.SampleDataset().Users[:1]}
	good.Users[0].ID = "user-from-file"
	writeJSON(t, filepath.Join(dir, "good.json"), good)
	if code, out, errOut = runMigrate(env, "seed-dev", "-file", filepath.Join(dir, "good.json")); code != 0 || !strings.Contains(out, "inserted 1 users") {
		t.Fatalf("seed file: %d %q %q", code, out, errOut)
	}
	bad := memory.SampleDataset()
	bad.Media[0].ManifestPath = "../escape.m3u8"
	writeJSON(t, filepath.Join(dir, "bad.json"), bad)
	if code, _, errOut = runMigrate(env, "seed-dev", "-file", filepath.Join(dir, "bad.json")); code != 1 || !strings.Contains(errOut, "manifestPath") {
		t.Fatalf("invalid dataset accepted: %d %q", code, errOut)
	}
	if code, _, _ = runMigrate(env, "seed-dev", "-file", filepath.Join(dir, "missing.json")); code != 1 {
		t.Fatal("missing file accepted")
	}

	store, err := postgres.Open(context.Background(), postgres.Options{URL: s.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if u, err := store.GetUser(context.Background(), "user-from-file"); err != nil || u.Email == "" {
		t.Fatalf("seeded user: %+v %v", u, err)
	}
}

func writeJSON(t *testing.T, path string, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}
