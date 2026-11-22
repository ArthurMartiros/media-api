package postgres

import (
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"
)

func TestEmbeddedMigrationsAreValid(t *testing.T) {
	ms, err := Migrations()
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) == 0 || ms[0].Version != 1 || ms[0].Name != "initial_schema" {
		t.Fatalf("unexpected migrations: %+v", ms)
	}
	for _, m := range ms {
		if len(m.Checksum) != 64 || strings.TrimSpace(m.SQL) == "" {
			t.Fatalf("migration %d: bad checksum or empty body", m.Version)
		}
	}
	again, _ := Migrations()
	if again[0].Checksum != ms[0].Checksum {
		t.Fatal("checksum is not deterministic")
	}
}

func TestLoadMigrationsRejectsBadSets(t *testing.T) {
	cases := map[string]fstest.MapFS{
		"bad name":   {"m/1_init.sql": {Data: []byte("SELECT 1")}},
		"uppercase":  {"m/0001_Init.sql": {Data: []byte("SELECT 1")}},
		"gap":        {"m/0001_a.sql": {Data: []byte("SELECT 1")}, "m/0003_c.sql": {Data: []byte("SELECT 1")}},
		"duplicate":  {"m/0001_a.sql": {Data: []byte("SELECT 1")}, "m/0001_b.sql": {Data: []byte("SELECT 1")}},
		"not from 1": {"m/0002_a.sql": {Data: []byte("SELECT 1")}},
	}
	for name, fsys := range cases {
		if _, err := loadMigrations(fsys, "m"); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
	if _, err := loadMigrations(fstest.MapFS{}, "missing"); err == nil {
		t.Error("missing directory: expected error")
	}
	ms, err := loadMigrations(fstest.MapFS{
		"m/0002_b.sql": {Data: []byte("SELECT 2")},
		"m/0001_a.sql": {Data: []byte("SELECT 1")},
		"m/sub":        {Mode: fs.ModeDir | 0o755}, // directories are ignored
	}, "m")
	if err != nil || len(ms) != 2 || ms[0].Name != "a" || ms[1].Name != "b" {
		t.Fatalf("ordering: %v %+v", err, ms)
	}
}

func TestPlan(t *testing.T) {
	all := []Migration{{Version: 1, Name: "a", Checksum: "c1"}, {Version: 2, Name: "b", Checksum: "c2"}}

	st, err := plan(all, nil)
	if err != nil || st.Current != 0 || st.Latest != 2 || len(st.Pending) != 2 {
		t.Fatalf("fresh: %v %+v", err, st)
	}
	st, err = plan(all, []appliedMigration{{1, "a", "c1"}})
	if err != nil || st.Current != 1 || len(st.Pending) != 1 || st.Pending[0].Version != 2 {
		t.Fatalf("partial: %v %+v", err, st)
	}
	st, err = plan(all, []appliedMigration{{1, "a", "c1"}, {2, "b", "c2"}})
	if err != nil || st.Current != 2 || len(st.Pending) != 0 {
		t.Fatalf("current: %v %+v", err, st)
	}

	for name, applied := range map[string][]appliedMigration{
		"modified":     {{1, "a", "tampered"}},
		"newer schema": {{1, "a", "c1"}, {2, "b", "c2"}, {3, "c", "c3"}},
		"inconsistent": {{2, "b", "c2"}},
	} {
		if _, err := plan(all, applied); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}
