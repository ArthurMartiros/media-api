package postgres_test

import (
	"context"
	"errors"
	"net"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"media-api/internal/repository"
	"media-api/internal/repository/memory"
	"media-api/internal/repository/postgres"
	"media-api/internal/testutil/pgtest"
)

const secretPassword = "pg-pw-must-not-leak"

// seeded returns a migrated schema loaded with ds, plus a Store on it.
func seeded(t *testing.T, ds memory.Dataset) (*postgres.Store, *pgtest.Schema) {
	t.Helper()
	s := pgtest.Migrated(t)
	if _, err := postgres.Import(context.Background(), s.DB, postgres.Dataset{Users: ds.Users, Media: ds.Media, Grants: ds.Grants}); err != nil {
		t.Fatal(err)
	}
	store, err := postgres.Open(context.Background(), postgres.Options{URL: s.URL})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store, s
}

func TestOpenRejectsInvalidURLWithoutLeakingIt(t *testing.T) {
	for _, raw := range []string{"postgres://u:" + secretPassword + "@h:notaport/db", "::not a url " + secretPassword} {
		_, err := postgres.Open(context.Background(), postgres.Options{URL: raw})
		if !errors.Is(err, postgres.ErrInvalidURL) {
			t.Fatalf("err = %v, want ErrInvalidURL", err)
		}
		if strings.Contains(err.Error(), secretPassword) {
			t.Fatalf("error leaks the URL: %v", err)
		}
	}
}

func TestOpenFailsFastWhenUnreachable(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close() // nothing listens here now

	start := time.Now()
	_, err = postgres.Open(context.Background(), postgres.Options{
		URL:            "postgres://media:" + secretPassword + "@" + addr + "/media_test?sslmode=disable",
		ConnectTimeout: 2 * time.Second,
	})
	if err == nil {
		t.Fatal("expected connection error")
	}
	if !strings.Contains(err.Error(), "postgres: connect") || strings.Contains(err.Error(), secretPassword) {
		t.Fatalf("unexpected error: %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("connect timeout not honoured")
	}
}

func TestOpenRequiresMigratedSchema(t *testing.T) {
	s := pgtest.New(t)
	_, err := postgres.Open(context.Background(), postgres.Options{URL: s.URL})
	if !errors.Is(err, postgres.ErrSchemaOutdated) || !strings.Contains(err.Error(), "migrate up") {
		t.Fatalf("err = %v, want ErrSchemaOutdated with guidance", err)
	}
	if _, err := postgres.Migrate(context.Background(), s.DB); err != nil {
		t.Fatal(err)
	}
	store, err := postgres.Open(context.Background(), postgres.Options{URL: s.URL})
	if err != nil {
		t.Fatal(err)
	}
	_ = store.Close()
}

func TestMigrateIsIdempotent(t *testing.T) {
	s := pgtest.New(t)
	ctx := context.Background()
	first, err := postgres.Migrate(ctx, s.DB)
	if err != nil || len(first) == 0 {
		t.Fatalf("first run: %v %d", err, len(first))
	}
	second, err := postgres.Migrate(ctx, s.DB)
	if err != nil || len(second) != 0 {
		t.Fatalf("second run applied %d migrations: %v", len(second), err)
	}
	st, err := postgres.Status(ctx, s.DB)
	if err != nil || st.Current != st.Latest || len(st.Pending) != 0 {
		t.Fatalf("status: %v %+v", err, st)
	}
}

func TestMigrateConcurrentRunsApplyOnce(t *testing.T) {
	s := pgtest.New(t)
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		total int
		errs  []error
	)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			db, err := postgres.OpenDB(postgres.Options{URL: s.URL})
			if err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
				return
			}
			defer db.Close()
			applied, err := postgres.Migrate(context.Background(), db)
			mu.Lock()
			defer mu.Unlock()
			total += len(applied)
			if err != nil {
				errs = append(errs, err)
			}
		}()
	}
	wg.Wait()
	ms, _ := postgres.Migrations()
	if len(errs) > 0 || total != len(ms) {
		t.Fatalf("concurrent migrate: applied %d (want %d), errors %v", total, len(ms), errs)
	}
}

func TestMigrateDetectsTampering(t *testing.T) {
	ctx := context.Background()

	s := pgtest.Migrated(t)
	if _, err := s.DB.ExecContext(ctx, `UPDATE schema_migrations SET checksum = 'x' WHERE version = 1`); err != nil {
		t.Fatal(err)
	}
	if _, err := postgres.Migrate(ctx, s.DB); err == nil || !strings.Contains(err.Error(), "modified") {
		t.Fatalf("modified migration not detected: %v", err)
	}
	if _, err := postgres.Status(ctx, s.DB); err == nil {
		t.Fatal("status accepted a modified migration")
	}
	if _, err := postgres.Open(ctx, postgres.Options{URL: s.URL}); err == nil {
		t.Fatal("Open accepted a modified migration")
	}

	newer := pgtest.Migrated(t)
	if _, err := newer.DB.ExecContext(ctx, `INSERT INTO schema_migrations (version, name, checksum) VALUES (999, 'future', 'f')`); err != nil {
		t.Fatal(err)
	}
	if _, err := postgres.Migrate(ctx, newer.DB); err == nil || !strings.Contains(err.Error(), "newer release") {
		t.Fatalf("newer schema not detected: %v", err)
	}
}

func TestMigrateHonoursContext(t *testing.T) {
	s := pgtest.New(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := postgres.Migrate(ctx, s.DB); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if _, err := postgres.Status(ctx, s.DB); !errors.Is(err, context.Canceled) {
		t.Fatalf("status err = %v, want context.Canceled", err)
	}
}

// TestContractMatchesMemory runs identical queries against the in-memory
// adapter and PostgreSQL loaded with the same dataset and requires
// identical results, including ErrNotFound behaviour and pagination.
func TestContractMatchesMemory(t *testing.T) {
	ds := memory.SampleDataset()
	mem, err := memory.New(ds)
	if err != nil {
		t.Fatal(err)
	}
	pg, _ := seeded(t, ds)
	ctx := context.Background()

	stores := map[string]repository.Store{"memory": mem, "postgres": pg}
	type result struct {
		v   any
		err error
	}
	call := func(f func(repository.Store) (any, error)) map[string]result {
		out := map[string]result{}
		for name, s := range stores {
			v, err := f(s)
			out[name] = result{v, err}
		}
		return out
	}
	same := func(t *testing.T, what string, r map[string]result) {
		t.Helper()
		m, p := r["memory"], r["postgres"]
		if !errors.Is(p.err, m.err) && !(m.err == nil && p.err == nil) {
			t.Fatalf("%s: error mismatch memory=%v postgres=%v", what, m.err, p.err)
		}
		if !reflect.DeepEqual(m.v, p.v) {
			t.Fatalf("%s: value mismatch\n memory:   %#v\n postgres: %#v", what, m.v, p.v)
		}
	}

	for _, id := range []string{"user-alice", "user-dave", "user-unknown", ""} {
		same(t, "GetUser "+id, call(func(s repository.Store) (any, error) { return s.GetUser(ctx, id) }))
	}
	for _, id := range []string{"vid-alice-001", "vid-alice-003", "vid-dave-001", "vid-missing"} {
		same(t, "GetMedia "+id, call(func(s repository.Store) (any, error) { return s.GetMedia(ctx, id) }))
	}
	for _, k := range [][2]string{{"user-bob", "vid-alice-002"}, {"user-alice", "vid-bob-001"}, {"user-carol", "vid-alice-001"}} {
		same(t, "GetGrant "+k[0]+"/"+k[1], call(func(s repository.Store) (any, error) { return s.GetGrant(ctx, k[0], k[1]) }))
	}

	expiry := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC) // alice's grant on vid-bob-001
	for _, now := range []time.Time{expiry.Add(-time.Hour), expiry, expiry.Add(time.Hour)} {
		for _, user := range []string{"user-alice", "user-bob", "user-carol", "user-dave", "nobody"} {
			for _, limit := range []int{0, 1, 2, 100} {
				// Walk every page with the keyset cursor.
				r := call(func(s repository.Store) (any, error) {
					var all [][]string
					after := ""
					for range 10 {
						page, err := s.ListAccessibleMediaIDs(ctx, user, after, limit, now)
						if err != nil || len(page) == 0 {
							return all, err
						}
						all = append(all, page)
						after = page[len(page)-1]
					}
					return all, nil
				})
				same(t, "List "+user+" "+now.Format(time.RFC3339), r)
			}
		}
	}
}

func TestListAccessibleSemantics(t *testing.T) {
	pg, _ := seeded(t, memory.SampleDataset())
	ctx := context.Background()
	expiry := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)

	got, err := pg.ListAccessibleMediaIDs(ctx, "user-alice", "", 10, expiry.Add(-time.Second))
	if err != nil || !reflect.DeepEqual(got, []string{"vid-alice-001", "vid-alice-002", "vid-alice-003", "vid-bob-001"}) {
		t.Fatalf("owned + active grant: %v %v", got, err)
	}
	// The grant expires exactly at expiry: not active at that instant.
	got, _ = pg.ListAccessibleMediaIDs(ctx, "user-alice", "", 10, expiry)
	if reflect.DeepEqual(got, []string{"vid-alice-001", "vid-alice-002", "vid-alice-003", "vid-bob-001"}) {
		t.Fatal("expired grant still listed")
	}
	got, _ = pg.ListAccessibleMediaIDs(ctx, "user-bob", "", 10, expiry)
	if !reflect.DeepEqual(got, []string{"vid-alice-002", "vid-bob-001"}) {
		t.Fatalf("bob: %v", got)
	}
	got, _ = pg.ListAccessibleMediaIDs(ctx, "user-alice", "vid-alice-001", 2, expiry)
	if !reflect.DeepEqual(got, []string{"vid-alice-002", "vid-alice-003"}) {
		t.Fatalf("cursor + limit: %v", got)
	}
	if got, err := pg.ListAccessibleMediaIDs(ctx, "user-carol", "", 10, expiry); err != nil || got != nil {
		t.Fatalf("no access must return nil, got %v %v", got, err)
	}
}

func TestOrderingIsByteOrderLikeMemory(t *testing.T) {
	// Locale collations would sort these differently (case-insensitive,
	// punctuation ignored); keyset pagination requires byte order.
	ids := []string{"alpha", "Zeta", "Beta-1", "beta_2", "a-1", "a_1", "A1", "0zero", "b"}
	ds := memory.Dataset{Users: []repository.User{{ID: "owner"}}}
	for _, id := range ids {
		ds.Media = append(ds.Media, repository.Media{ID: id, OwnerID: "owner", Title: id, Status: repository.MediaStatusReady, ManifestPath: "master.m3u8"})
	}
	pg, _ := seeded(t, ds)
	want := append([]string(nil), ids...)
	sort.Strings(want)

	var got []string
	after := ""
	for {
		page, err := pg.ListAccessibleMediaIDs(context.Background(), "owner", after, 2, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if len(page) == 0 {
			break
		}
		got = append(got, page...)
		after = page[len(page)-1]
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
}

func TestGrantAndMediaMapping(t *testing.T) {
	created := time.Date(2026, 3, 4, 5, 6, 7, 123456000, time.FixedZone("CET", 3600))
	expires := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	ds := memory.Dataset{
		Users: []repository.User{{ID: "u1", Email: "u1@example.com", DisplayName: "U One"}, {ID: "u2", Disabled: true}},
		Media: []repository.Media{{ID: "m1", OwnerID: "u1", Title: "T", Description: "D", DurationSeconds: 42,
			Status: repository.MediaStatusProcessing, ManifestPath: "hls/master.m3u8", CreatedAt: created}},
		Grants: []repository.Grant{{UserID: "u2", MediaID: "m1", ExpiresAt: expires}},
	}
	pg, _ := seeded(t, ds)
	ctx := context.Background()

	m, err := pg.GetMedia(ctx, "m1")
	if err != nil {
		t.Fatal(err)
	}
	if !m.CreatedAt.Equal(created) || m.CreatedAt.Location() != time.UTC || m.Status != repository.MediaStatusProcessing ||
		m.ManifestPath != "hls/master.m3u8" || m.DurationSeconds != 42 || m.Description != "D" {
		t.Fatalf("media = %+v", m)
	}
	g, err := pg.GetGrant(ctx, "u2", "m1")
	if err != nil || !g.ExpiresAt.Equal(expires) || g.ExpiresAt.Location() != time.UTC {
		t.Fatalf("grant = %+v %v", g, err)
	}
	if !g.Active(expires.Add(-time.Second)) || g.Active(expires) {
		t.Fatal("grant expiry semantics")
	}
	u, err := pg.GetUser(ctx, "u2")
	if err != nil || !u.Disabled || u.Email != "" {
		t.Fatalf("user = %+v %v", u, err)
	}
	if _, err := pg.GetGrant(ctx, "u1", "m1"); !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("missing grant: %v", err)
	}
}

func TestGetMediaRefusesRowsFailingValidation(t *testing.T) {
	pg, s := seeded(t, memory.SampleDataset())
	// Passes the coarse SQL check but exceeds the 128-character segment
	// limit enforced by security.ValidManifestPath.
	long := strings.Repeat("a", 130) + ".m3u8"
	if _, err := s.DB.ExecContext(context.Background(), `UPDATE media SET manifest_path = $1 WHERE id = 'vid-alice-001'`, long); err != nil {
		t.Fatal(err)
	}
	_, err := pg.GetMedia(context.Background(), "vid-alice-001")
	if err == nil || errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("err = %v, want a validation error", err)
	}
}

func TestSchemaConstraints(t *testing.T) {
	_, s := seeded(t, memory.SampleDataset())
	ctx := context.Background()
	bad := map[string]string{
		"invalid status":       `INSERT INTO media (id, owner_id, title, status, manifest_path) VALUES ('m-x', 'user-alice', 't', 'deleted', 'master.m3u8')`,
		"invalid media id":     `INSERT INTO media (id, owner_id, title, status, manifest_path) VALUES ('../x', 'user-alice', 't', 'ready', 'master.m3u8')`,
		"wildcard media id":    `INSERT INTO media (id, owner_id, title, status, manifest_path) VALUES ('a*', 'user-alice', 't', 'ready', 'master.m3u8')`,
		"traversal manifest":   `INSERT INTO media (id, owner_id, title, status, manifest_path) VALUES ('m-y', 'user-alice', 't', 'ready', '../master.m3u8')`,
		"absolute manifest":    `INSERT INTO media (id, owner_id, title, status, manifest_path) VALUES ('m-y', 'user-alice', 't', 'ready', '/master.m3u8')`,
		"non-hls manifest":     `INSERT INTO media (id, owner_id, title, status, manifest_path) VALUES ('m-y', 'user-alice', 't', 'ready', 'master.mp4')`,
		"negative duration":    `INSERT INTO media (id, owner_id, title, duration_seconds, status, manifest_path) VALUES ('m-z', 'user-alice', 't', -1, 'ready', 'master.m3u8')`,
		"empty title":          `INSERT INTO media (id, owner_id, title, status, manifest_path) VALUES ('m-z', 'user-alice', '', 'ready', 'master.m3u8')`,
		"unknown owner":        `INSERT INTO media (id, owner_id, title, status, manifest_path) VALUES ('m-z', 'ghost', 't', 'ready', 'master.m3u8')`,
		"empty user id":        `INSERT INTO users (id) VALUES ('')`,
		"duplicate user":       `INSERT INTO users (id) VALUES ('user-alice')`,
		"duplicate grant":      `INSERT INTO access_grants (user_id, media_id) VALUES ('user-bob', 'vid-alice-002')`,
		"grant unknown media":  `INSERT INTO access_grants (user_id, media_id) VALUES ('user-bob', 'vid-missing')`,
		"grant unknown user":   `INSERT INTO access_grants (user_id, media_id) VALUES ('ghost', 'vid-alice-001')`,
		"owner delete blocked": `DELETE FROM users WHERE id = 'user-alice'`,
	}
	for name, q := range bad {
		if _, err := s.DB.ExecContext(ctx, q); err == nil {
			t.Errorf("%s: statement succeeded, want constraint violation", name)
		}
	}
	// Deleting a user cascades to their grants; deleting media cascades too.
	if _, err := s.DB.ExecContext(ctx, `DELETE FROM users WHERE id = 'user-carol'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.ExecContext(ctx, `DELETE FROM media WHERE id = 'vid-alice-002'`); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.DB.QueryRowContext(ctx, `SELECT count(*) FROM access_grants WHERE media_id = 'vid-alice-002'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("grants not cascaded: %d %v", n, err)
	}
}

func TestImportIsIdempotent(t *testing.T) {
	ds := memory.SampleDataset()
	_, s := seeded(t, ds)
	res, err := postgres.Import(context.Background(), s.DB, postgres.Dataset{Users: ds.Users, Media: ds.Media, Grants: ds.Grants})
	if err != nil || res != (postgres.ImportResult{}) {
		t.Fatalf("second import inserted %+v: %v", res, err)
	}
	// An invalid dataset rolls back entirely.
	bad := postgres.Dataset{
		Users: []repository.User{{ID: "new-user"}},
		Media: []repository.Media{{ID: "bad id", OwnerID: "new-user", Title: "t", Status: "ready", ManifestPath: "master.m3u8"}},
	}
	if _, err := postgres.Import(context.Background(), s.DB, bad); err == nil {
		t.Fatal("invalid import succeeded")
	}
	var n int
	_ = s.DB.QueryRow(`SELECT count(*) FROM users WHERE id = 'new-user'`).Scan(&n)
	if n != 0 {
		t.Fatal("failed import was not rolled back")
	}
}

func TestContextCancellation(t *testing.T) {
	pg, _ := seeded(t, memory.SampleDataset())
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, cancel2 := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel2()
	time.Sleep(time.Millisecond)

	for name, ctx := range map[string]context.Context{"cancelled": cancelled, "deadline": expired} {
		want := ctx.Err()
		checks := map[string]error{}
		_, checks["GetUser"] = pg.GetUser(ctx, "user-alice")
		_, checks["GetMedia"] = pg.GetMedia(ctx, "vid-alice-001")
		_, checks["GetGrant"] = pg.GetGrant(ctx, "user-bob", "vid-alice-002")
		_, checks["List"] = pg.ListAccessibleMediaIDs(ctx, "user-alice", "", 10, time.Now())
		checks["Ping"] = pg.Ping(ctx)
		for op, err := range checks {
			if !errors.Is(err, want) {
				t.Errorf("%s/%s: err = %v, want %v", name, op, err, want)
			}
		}
	}
}

func TestPingAndClose(t *testing.T) {
	pg, _ := seeded(t, memory.SampleDataset())
	if err := pg.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := pg.Close(); err != nil {
		t.Fatal(err)
	}
	if err := pg.Ping(context.Background()); err == nil {
		t.Fatal("ping succeeded after Close")
	}
	if _, err := pg.GetUser(context.Background(), "user-alice"); err == nil || errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("query after Close: %v", err)
	}
}

func TestNewStoreAndPoolLimits(t *testing.T) {
	s := pgtest.Migrated(t)
	db, err := postgres.OpenDB(postgres.Options{URL: s.URL, MaxOpenConns: 3, MaxIdleConns: 9})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store := postgres.NewStore(db)
	if err := store.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := db.Stats().MaxOpenConnections; got != 3 {
		t.Fatalf("MaxOpenConnections = %d, want 3", got)
	}
	var app string
	if err := db.QueryRow(`SELECT current_setting('application_name')`).Scan(&app); err != nil || app != "media-api" {
		t.Fatalf("application_name = %q %v", app, err)
	}
}
