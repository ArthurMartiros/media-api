package postgres_test

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"media-api/internal/config"
	"media-api/internal/repository"
	"media-api/internal/repository/memory"
	"media-api/internal/repository/postgres"
	"media-api/internal/repository/repotest"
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

func pgFactory(t *testing.T, ds memory.Dataset) repotest.WriteStore {
	store, _ := seeded(t, ds)
	return store
}

func TestWriterContract(t *testing.T) {
	repotest.RunWriterContract(t, pgFactory)
}

// TestWriterContractMatchesMemory runs the same write script against both
// adapters and requires identical results step by step: returned records,
// error classes and listings.
func TestWriterContractMatchesMemory(t *testing.T) {
	mem, err := memory.New(memory.SampleDataset())
	if err != nil {
		t.Fatal(err)
	}
	memTrace := repotest.Script(t, mem)
	pgTrace := repotest.Script(t, pgFactory(t, memory.SampleDataset()))
	if len(memTrace) != len(pgTrace) {
		t.Fatalf("trace lengths differ: %d vs %d", len(memTrace), len(pgTrace))
	}
	for i := range memTrace {
		if !reflect.DeepEqual(memTrace[i], pgTrace[i]) {
			t.Errorf("step %q differs\n memory:   %+v\n postgres: %+v", memTrace[i].Name, memTrace[i], pgTrace[i])
		}
	}
}

func TestLifecycleSchemaConstraints(t *testing.T) {
	_, s := seeded(t, memory.SampleDataset())
	ctx := context.Background()
	ins := func(status, manifest, extra, vals string) string {
		return `INSERT INTO media (id, owner_id, title, status, manifest_path` + extra + `) VALUES ('m-c', 'user-alice', 't', '` +
			status + `', '` + manifest + `'` + vals + `)`
	}
	bad := map[string]string{
		"ready without manifest":        ins("ready", "", ", published_at", ", now()"),
		"uploaded without source":       ins("uploaded", "", "", ""),
		"absolute source key":           ins("uploaded", "", ", source_object_key", ", '/uploads/x'"),
		"traversal source key":          ins("uploaded", "", ", source_object_key", ", 'uploads/../x'"),
		"empty source segment":          ins("uploaded", "", ", source_object_key", ", 'uploads//x'"),
		"wildcard source key":           ins("uploaded", "", ", source_object_key", ", 'uploads/*'"),
		"empty source key":              ins("uploaded", "", ", source_object_key", ", ''"),
		"failed without reason":         ins("failed", "", "", ""),
		"failed blank reason":           ins("failed", "", ", failure_reason", ", '   '"),
		"reason on ready":               ins("ready", "master.m3u8", ", failure_reason, published_at", ", 'x', now()"),
		"reason with control char":      ins("failed", "", ", failure_reason", ", E'a\\nb'"),
		"reason with C1 control":        ins("failed", "", ", failure_reason", ", E'a\\u0085b'"),
		"oversized reason":              ins("failed", "", ", failure_reason", ", repeat('x', 1001)"),
		"published while pending":       ins("pending_upload", "", ", published_at", ", now()"),
		"bad manifest still rejected":   ins("processing", "../master.m3u8", "", ""),
		"unknown status still rejected": ins("deleted", "", "", ""),
		"duplicate source key": `INSERT INTO media (id, owner_id, title, status, manifest_path, source_object_key)
			VALUES ('m-d1', 'user-alice', 't', 'uploaded', '', 'uploads/k'), ('m-d2', 'user-alice', 't', 'uploaded', '', 'uploads/k')`,
	}
	for name, q := range bad {
		if _, err := s.DB.ExecContext(ctx, q); err == nil {
			t.Errorf("%s: statement succeeded, want constraint violation", name)
		}
	}
	good := map[string]string{
		"pending without manifest": ins("pending_upload", "", ", upload_content_type, upload_size_bytes, upload_url_expires_at", ", 'video/mp4', 10, now() + interval '1 hour'"),
		"uploaded with source": ins("uploaded", "", ", source_object_key, upload_content_type, upload_size_bytes, source_version_id, source_etag, source_size_bytes, source_content_type",
			", 'uploads/m-c/source.mp4', 'video/mp4', 10, 'v1', '\"e\"', 10, 'video/mp4'"),
		"failed with reason":       ins("failed", "", ", failure_reason", ", 'transcode error'"),
		"disabled keeps reason":    ins("disabled", "", ", failure_reason, published_at", ", 'x', now()"),
		"legacy ready unpublished": ins("ready", "master.m3u8", "", ""),
	}
	for name, q := range good {
		if _, err := s.DB.ExecContext(ctx, q); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if _, err := s.DB.ExecContext(ctx, `DELETE FROM media WHERE id = 'm-c'`); err != nil {
			t.Fatal(err)
		}
	}
}

// TestUpgradeFromInitialSchema builds a database at version 1 with rows in
// every pre-lifecycle state, applies the remaining migrations and checks
// that the rows survive unchanged apart from the documented backfill.
func TestUpgradeFromInitialSchema(t *testing.T) {
	s := pgtest.New(t)
	ctx := context.Background()
	ms, err := postgres.Migrations()
	if err != nil || len(ms) < 2 || ms[1].Name != "media_publishing" {
		t.Fatalf("migrations: %v %+v", err, ms)
	}
	for _, q := range []string{postgres.CreateMigrationsTable, ms[0].SQL} {
		if _, err := s.DB.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO schema_migrations (version, name, checksum) VALUES ($1, $2, $3)`,
		ms[0].Version, ms[0].Name, ms[0].Checksum); err != nil {
		t.Fatal(err)
	}
	created := time.Date(2026, 1, 15, 9, 0, 0, 0, time.UTC)
	for _, q := range []string{
		`INSERT INTO users (id) VALUES ('u1')`,
		`INSERT INTO media (id, owner_id, title, status, manifest_path, created_at) VALUES
			('legacy-ready', 'u1', 't', 'ready', 'master.m3u8', $1),
			('legacy-processing', 'u1', 't', 'processing', 'master.m3u8', $1),
			('legacy-disabled', 'u1', 't', 'disabled', 'hls/master.m3u8', $1)`,
		`INSERT INTO access_grants (user_id, media_id) VALUES ('u1', 'legacy-ready')`,
	} {
		var args []any
		if strings.Contains(q, "$1") {
			args = append(args, created)
		}
		if _, err := s.DB.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := postgres.Open(ctx, postgres.Options{URL: s.URL}); !errors.Is(err, postgres.ErrSchemaOutdated) {
		t.Fatalf("v1 schema accepted by Open: %v", err)
	}
	applied, err := postgres.Migrate(ctx, s.DB)
	if err != nil || len(applied) != len(ms)-1 || applied[0].Version != 2 {
		t.Fatalf("upgrade applied %+v: %v", applied, err)
	}
	store, err := postgres.Open(ctx, postgres.Options{URL: s.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	want := map[string]repository.Media{
		"legacy-ready":      {Status: repository.MediaStatusReady, ManifestPath: "master.m3u8", PublishedAt: created},
		"legacy-processing": {Status: repository.MediaStatusProcessing, ManifestPath: "master.m3u8"},
		"legacy-disabled":   {Status: repository.MediaStatusDisabled, ManifestPath: "hls/master.m3u8"},
	}
	for id, w := range want {
		m, err := store.GetMedia(ctx, id)
		w.ID, w.OwnerID, w.Title, w.CreatedAt = id, "u1", "t", created
		if err != nil || !reflect.DeepEqual(m, w) {
			t.Errorf("%s after upgrade:\n got  %+v %v\n want %+v", id, m, err, w)
		}
	}
	if _, err := store.GetGrant(ctx, "u1", "legacy-ready"); err != nil {
		t.Errorf("grant lost: %v", err)
	}
	// Upgraded legacy media follows the lifecycle like new media.
	if _, err := store.TransitionMedia(ctx, repository.MediaTransition{MediaID: "legacy-processing", From: repository.MediaStatusProcessing,
		To: repository.MediaStatusReady, At: time.Now()}); err != nil {
		t.Errorf("publish legacy processing media: %v", err)
	}
	if _, err := store.TransitionMedia(ctx, repository.MediaTransition{MediaID: "legacy-disabled", From: repository.MediaStatusDisabled,
		To: repository.MediaStatusReady, At: time.Now()}); !errors.Is(err, repository.ErrInvalidTransition) {
		t.Errorf("legacy disabled media without publication time re-enabled: %v", err)
	}
}

func TestWriteErrorsDoNotEchoValues(t *testing.T) {
	pg, _ := seeded(t, memory.SampleDataset())
	ctx := context.Background()
	key := "uploads/secretish-value/source.mp4"
	for _, id := range []string{"w1", "w2"} {
		if _, err := pg.CreateMedia(ctx, repository.Media{ID: id, OwnerID: "user-alice", Title: "t",
			Status: repository.MediaStatusPendingUpload, CreatedAt: time.Now(), UploadContentType: "video/mp4", UploadSizeBytes: 10,
			UploadURLExpiresAt: time.Now().Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	tr := repository.MediaTransition{MediaID: "w1", From: repository.MediaStatusPendingUpload, To: repository.MediaStatusUploaded, SourceObjectKey: key,
		SourceVersionID: "v1", SourceETag: `"e"`, SourceSizeBytes: 10, SourceContentType: "video/mp4", At: time.Now()}
	if _, err := pg.TransitionMedia(ctx, tr); err != nil {
		t.Fatal(err)
	}
	tr.MediaID = "w2"
	_, err := pg.TransitionMedia(ctx, tr)
	if !errors.Is(err, repository.ErrConflict) || strings.Contains(err.Error(), "secretish") {
		t.Fatalf("err = %v", err)
	}
	if m, _ := pg.GetMedia(ctx, "w2"); m.Status != repository.MediaStatusPendingUpload {
		t.Fatalf("failed transition was applied: %+v", m)
	}
}

// schemaAt returns an isolated schema with exactly the first n embedded
// migrations applied, as an older release would have left it.
func schemaAt(t *testing.T, n int) *pgtest.Schema {
	t.Helper()
	s := pgtest.New(t)
	ctx := context.Background()
	ms, err := postgres.Migrations()
	if err != nil || len(ms) < n {
		t.Fatalf("migrations: %v", err)
	}
	if _, err := s.DB.ExecContext(ctx, postgres.CreateMigrationsTable); err != nil {
		t.Fatal(err)
	}
	for _, m := range ms[:n] {
		if _, err := s.DB.ExecContext(ctx, m.SQL); err != nil {
			t.Fatalf("apply %04d: %v", m.Version, err)
		}
		if _, err := s.DB.ExecContext(ctx, `INSERT INTO schema_migrations (version, name, checksum) VALUES ($1, $2, $3)`,
			m.Version, m.Name, m.Checksum); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

// TestUpgradeFromLifecycleSchema upgrades a version-2 database holding rows
// in every lifecycle state. Rows that predate uploads keep empty upload
// columns (nothing is invented); rows that cannot satisfy the new rules
// are moved to failed with an explicit reason; nothing else changes.
func TestUpgradeFromLifecycleSchema(t *testing.T) {
	s := schemaAt(t, 2)
	ctx := context.Background()
	created := time.Date(2026, 6, 1, 8, 0, 0, 0, time.UTC)
	for _, q := range []string{
		`INSERT INTO users (id) VALUES ('u1')`,
		`INSERT INTO media (id, owner_id, title, status, manifest_path, created_at, published_at) VALUES
			('m-ready', 'u1', 't', 'ready', 'master.m3u8', $1, $1)`,
		`INSERT INTO media (id, owner_id, title, status, manifest_path, created_at, source_object_key) VALUES
			('m-processing', 'u1', 't', 'processing', 'master.m3u8', $1, 'uploads/m-processing/source.mp4')`,
		`INSERT INTO media (id, owner_id, title, status, manifest_path, created_at, published_at) VALUES
			('m-disabled', 'u1', 't', 'disabled', 'master.m3u8', $1, $1)`,
		`INSERT INTO media (id, owner_id, title, status, manifest_path, created_at, failure_reason) VALUES
			('m-failed', 'u1', 't', 'failed', '', $1, 'transcode error')`,
		`INSERT INTO media (id, owner_id, title, status, manifest_path, created_at) VALUES
			('m-pending', 'u1', 't', 'pending_upload', '', $1)`,
		`INSERT INTO media (id, owner_id, title, status, manifest_path, created_at, source_object_key) VALUES
			('m-uploaded', 'u1', 't', 'uploaded', '', $1, 'uploads/m-uploaded/source.mp4')`,
	} {
		var args []any
		if strings.Contains(q, "$1") {
			args = append(args, created)
		}
		if _, err := s.DB.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	applied, err := postgres.Migrate(ctx, s.DB)
	if err != nil || len(applied) < 1 || applied[0].Version != 3 || applied[0].Name != "upload_source_metadata" {
		t.Fatalf("upgrade applied %+v: %v", applied, err)
	}
	store, err := postgres.Open(ctx, postgres.Options{URL: s.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	get := func(id string) repository.Media {
		t.Helper()
		m, err := store.GetMedia(ctx, id)
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		if m.UploadContentType != "" || m.UploadSizeBytes != 0 || m.SourceVersionID != "" || m.SourceETag != "" ||
			m.SourceSizeBytes != 0 || m.SourceContentType != "" {
			t.Fatalf("%s gained upload metadata during the upgrade: %+v", id, m)
		}
		return m
	}
	for id, status := range map[string]repository.MediaStatus{
		"m-ready": repository.MediaStatusReady, "m-processing": repository.MediaStatusProcessing,
		"m-disabled": repository.MediaStatusDisabled, "m-failed": repository.MediaStatusFailed,
	} {
		if m := get(id); m.Status != status {
			t.Errorf("%s: status changed to %s", id, m.Status)
		}
	}
	if m := get("m-ready"); !m.PublishedAt.Equal(created) || m.ManifestPath != "master.m3u8" {
		t.Errorf("ready row changed: %+v", m)
	}
	if m := get("m-processing"); m.SourceObjectKey != "uploads/m-processing/source.mp4" {
		t.Errorf("processing row lost its key: %+v", m)
	}
	if m := get("m-failed"); m.FailureReason != "transcode error" {
		t.Errorf("failed row changed: %+v", m)
	}
	if m := get("m-pending"); m.Status != repository.MediaStatusFailed || !strings.Contains(m.FailureReason, "declared content type and size (migration 0003)") {
		t.Errorf("undeclared pending upload: %+v", m)
	}
	if m := get("m-uploaded"); m.Status != repository.MediaStatusFailed || !strings.Contains(m.FailureReason, "without verified source metadata (migration 0003)") ||
		m.SourceObjectKey != "uploads/m-uploaded/source.mp4" {
		t.Errorf("unverified upload: %+v", m)
	}
	// The reconciled rows follow the lifecycle afterwards.
	if _, err := store.TransitionMedia(ctx, repository.MediaTransition{MediaID: "m-uploaded", From: repository.MediaStatusFailed,
		To: repository.MediaStatusDisabled, At: time.Now()}); err != nil {
		t.Errorf("disable reconciled row: %v", err)
	}
	// Re-running is a no-op.
	if again, err := postgres.Migrate(ctx, s.DB); err != nil || len(again) != 0 {
		t.Fatalf("second migrate: %v %d", err, len(again))
	}
}

func TestUploadSchemaConstraints(t *testing.T) {
	_, s := seeded(t, memory.SampleDataset())
	ctx := context.Background()
	// Declared uploads get a URL expiry (required while pending, since 0004).
	const base = `INSERT INTO media (id, owner_id, title, status, manifest_path, source_object_key, failure_reason,
		upload_content_type, upload_size_bytes, source_version_id, source_etag, source_size_bytes, source_content_type,
		upload_url_expires_at)
		VALUES ('m-c', 'user-alice', 't', $1, '', $2, $3, $4, $5, $6, $7, $8, $9,
		        CASE WHEN $4 <> '' THEN now() + interval '1 hour' END)`
	type row struct {
		status, key, reason, upType string
		upSize                      int64
		version, etag               string
		srcSize                     int64
		srcType                     string
	}
	exec := func(r row) error {
		var key any
		if r.key != "" {
			key = r.key
		}
		_, err := s.DB.ExecContext(ctx, base, r.status, key, r.reason, r.upType, r.upSize, r.version, r.etag, r.srcSize, r.srcType)
		if err == nil {
			_, _ = s.DB.ExecContext(ctx, `DELETE FROM media WHERE id = 'm-c'`)
		}
		return err
	}
	const k, e = "uploads/m-c/source.mp4", `"etag"`
	good := map[string]row{
		"pending declared":     {status: "pending_upload", upType: "video/mp4", upSize: 10},
		"uploaded verified":    {status: "uploaded", key: k, upType: "video/mp4", upSize: 10, version: "v1", etag: e, srcSize: 10, srcType: "video/mp4"},
		"uploaded unversioned": {status: "uploaded", key: k, upType: "video/mp4", upSize: 10, etag: e, srcSize: 10, srcType: "video/mp4"},
		"failed keeps source":  {status: "failed", key: k, reason: "x", upType: "video/mp4", upSize: 10, version: "v1", etag: e, srcSize: 10, srcType: "video/mp4"},
		"failed declared only": {status: "failed", reason: "x", upType: "video/mp4", upSize: 10},
		"max size":             {status: "pending_upload", upType: "video/mp4", upSize: 5 << 30},
		"long version":         {status: "uploaded", key: k, upType: "video/mp4", upSize: 10, version: strings.Repeat("v", 1024), etag: e, srcSize: 10, srcType: "video/mp4"},
	}
	// Every content type configuration allows is accepted by the schema.
	for _, ct := range config.UploadContentTypes() {
		good["declared "+ct] = row{status: "pending_upload", upType: ct, upSize: 10}
		good["verified "+ct] = row{status: "uploaded", key: k, upType: ct, upSize: 10, version: "v1", etag: e, srcSize: 10, srcType: ct}
	}
	for name, r := range good {
		if err := exec(r); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	bad := map[string]row{
		"pending undeclared":        {status: "pending_upload"},
		"declared type only":        {status: "failed", reason: "x", upType: "video/mp4"},
		"declared size only":        {status: "failed", reason: "x", upSize: 10},
		"declared unsupported type": {status: "pending_upload", upType: "video/x-matroska", upSize: 10},
		"declared uppercase type":   {status: "pending_upload", upType: "VIDEO/MP4", upSize: 10},
		"declared negative":         {status: "pending_upload", upType: "video/mp4", upSize: -1},
		"declared above 5 GiB":      {status: "pending_upload", upType: "video/mp4", upSize: 5<<30 + 1},
		"uploaded unverified":       {status: "uploaded", key: k, upType: "video/mp4", upSize: 10},
		"verified without key":      {status: "failed", reason: "x", upType: "video/mp4", upSize: 10, etag: e, srcSize: 10, srcType: "video/mp4"},
		"verified undeclared":       {status: "processing", key: k, etag: e, srcSize: 10, srcType: "video/mp4"},
		"verified size differs":     {status: "uploaded", key: k, upType: "video/mp4", upSize: 10, etag: e, srcSize: 11, srcType: "video/mp4"},
		"verified type differs":     {status: "uploaded", key: k, upType: "video/mp4", upSize: 10, etag: e, srcSize: 10, srcType: "video/webm"},
		"etag without size":         {status: "uploaded", key: k, upType: "video/mp4", upSize: 10, etag: e, srcType: "video/mp4"},
		"size without etag":         {status: "processing", key: k, upType: "video/mp4", upSize: 10, srcSize: 10, srcType: "video/mp4"},
		"version without etag":      {status: "processing", key: k, upType: "video/mp4", upSize: 10, version: "v1"},
		"etag with space":           {status: "uploaded", key: k, upType: "video/mp4", upSize: 10, etag: `"a b"`, srcSize: 10, srcType: "video/mp4"},
		"version with control":      {status: "uploaded", key: k, upType: "video/mp4", upSize: 10, version: "v\x01", etag: e, srcSize: 10, srcType: "video/mp4"},
		"version non-ascii":         {status: "uploaded", key: k, upType: "video/mp4", upSize: 10, version: "vé", etag: e, srcSize: 10, srcType: "video/mp4"},
		"version too long":          {status: "uploaded", key: k, upType: "video/mp4", upSize: 10, version: strings.Repeat("v", 1025), etag: e, srcSize: 10, srcType: "video/mp4"},
		"verified unsupported type": {status: "uploaded", key: k, upType: "video/mp4", upSize: 10, etag: e, srcSize: 10, srcType: "text/html"},
	}
	for name, r := range bad {
		if err := exec(r); err == nil {
			t.Errorf("%s: row accepted, want constraint violation", name)
		}
	}
}

// TestPendingUploadHasNoSourceConstraint checks that PostgreSQL rejects a
// pending upload with a source key or any single verified field, and that
// the rejection comes from media_pending_has_no_source specifically.
func TestPendingUploadHasNoSourceConstraint(t *testing.T) {
	_, s := seeded(t, memory.SampleDataset())
	ctx := context.Background()
	insert := func(extra string, args ...any) error {
		q := `INSERT INTO media (id, owner_id, title, status, manifest_path, upload_content_type, upload_size_bytes, upload_url_expires_at` +
			extra + `) VALUES ('m-p', 'user-alice', 't', 'pending_upload', '', 'video/mp4', 4096, now() + interval '1 hour'` + placeholders(len(args)) + `)`
		_, err := s.DB.ExecContext(ctx, q, args...)
		if err == nil {
			_, _ = s.DB.ExecContext(ctx, `DELETE FROM media WHERE id = 'm-p'`)
		}
		return err
	}
	if err := insert(""); err != nil {
		t.Fatalf("valid pending upload rejected: %v", err)
	}
	cases := map[string]struct {
		cols string
		args []any
	}{
		"source key":          {", source_object_key", []any{"uploads/m-p/source.mp4"}},
		"version id":          {", source_version_id", []any{"v1"}},
		"etag":                {", source_etag", []any{`"e"`}},
		"source size":         {", source_size_bytes", []any{int64(4096)}},
		"source content type": {", source_content_type", []any{"video/mp4"}},
		"complete verified source": {", source_object_key, source_version_id, source_etag, source_size_bytes, source_content_type",
			[]any{"uploads/m-p/source.mp4", "v1", `"e"`, int64(4096), "video/mp4"}},
	}
	for name, c := range cases {
		err := insert(c.cols, c.args...)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.ConstraintName != "media_pending_has_no_source" {
			t.Errorf("%s: err = %v, want a media_pending_has_no_source violation", name, err)
		}
	}
	// An existing pending row cannot be given a source by a direct update.
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO media (id, owner_id, title, status, manifest_path, upload_content_type, upload_size_bytes, upload_url_expires_at)
		VALUES ('m-p', 'user-alice', 't', 'pending_upload', '', 'video/mp4', 4096, now() + interval '1 hour')`); err != nil {
		t.Fatal(err)
	}
	_, err := s.DB.ExecContext(ctx, `UPDATE media SET source_object_key = 'uploads/m-p/source.mp4' WHERE id = 'm-p'`)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.ConstraintName != "media_pending_has_no_source" {
		t.Errorf("update of a pending row: err = %v", err)
	}
}

func placeholders(n int) string {
	var b strings.Builder
	for i := 1; i <= n; i++ {
		b.WriteString(", $" + strconv.Itoa(i))
	}
	return b.String()
}

// TestImportMapsUploadFields seeds every column through Import and reads it
// back unchanged, so the seed path and the read path agree.
func TestImportMapsUploadFields(t *testing.T) {
	created := time.Date(2026, 6, 1, 8, 0, 0, 0, time.UTC)
	ds := memory.Dataset{
		Users: []repository.User{{ID: "u1"}},
		Media: []repository.Media{
			{ID: "m-pending", OwnerID: "u1", Title: "t", Status: repository.MediaStatusPendingUpload, CreatedAt: created,
				UploadContentType: "video/webm", UploadSizeBytes: 123, UploadURLExpiresAt: created.Add(15 * time.Minute)},
			{ID: "m-uploaded", OwnerID: "u1", Title: "t", Status: repository.MediaStatusUploaded, CreatedAt: created,
				SourceObjectKey: "uploads/m-uploaded/source.mov", UploadContentType: "video/quicktime", UploadSizeBytes: 456,
				SourceVersionID: "3HL4kqtJlcpXroDTDmJ+rmSpXd3dIbrHY", SourceETag: `"9b2cf535f27731c974343645a3985328"`,
				SourceSizeBytes: 456, SourceContentType: "video/quicktime"},
		},
	}
	if err := ds.Validate(); err != nil {
		t.Fatal(err)
	}
	pg, _ := seeded(t, ds)
	for _, want := range ds.Media {
		got, err := pg.GetMedia(context.Background(), want.ID)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s:\n got  %+v %v\n want %+v", want.ID, got, err, want)
		}
	}
}

// allowListCheck matches a CHECK constraint that is a pure allow-list, as
// PostgreSQL renders `col IN ('a', 'b')`; anything else (deny-lists, OR
// branches, casts or functions) does not match and fails the test.
var (
	allowListCheck = regexp.MustCompile(`^CHECK \(\(([a-z_]+) = ANY \(ARRAY\[(.*)\]\)\)\)$`)
	textLiteral    = regexp.MustCompile(`'((?:[^']|'')*)'::text`)
)

// parseAllowList returns the column and string literals of an allow-list
// constraint definition from pg_get_constraintdef.
func parseAllowList(def string) (column string, values []string, err error) {
	m := allowListCheck.FindStringSubmatch(def)
	if m == nil {
		return "", nil, errors.New("not a plain allow-list constraint: " + def)
	}
	var elems []string
	for _, lit := range textLiteral.FindAllStringSubmatch(m[2], -1) {
		elems = append(elems, lit[0])
		values = append(values, strings.ReplaceAll(lit[1], "''", "'"))
	}
	// Every array element must be a text literal: rebuilding the list from
	// the literals must give back exactly what PostgreSQL printed.
	if strings.Join(elems, ", ") != m[2] {
		return "", nil, errors.New("allow-list contains non-literal elements: " + def)
	}
	return m[1], values, nil
}

// diffAllowList compares the SQL values with {""} ∪ config.UploadContentTypes()
// and returns configured values missing from SQL and SQL-only extras.
func diffAllowList(sqlValues []string) (missing, extra []string) {
	want := append([]string{""}, config.UploadContentTypes()...)
	for _, w := range want {
		if !slices.Contains(sqlValues, w) {
			missing = append(missing, w)
		}
	}
	seen := map[string]int{}
	for _, v := range sqlValues {
		seen[v]++
		// Values not configured, and duplicates, are both drift.
		if !slices.Contains(want, v) || seen[v] > 1 {
			extra = append(extra, v)
		}
	}
	return missing, extra
}

func constraintDef(t *testing.T, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, name string) string {
	t.Helper()
	var def string
	err := db.QueryRowContext(context.Background(),
		`SELECT pg_get_constraintdef(c.oid) FROM pg_constraint c
		  WHERE c.conname = $1 AND c.conrelid = 'media'::regclass AND c.contype = 'c'`, name).Scan(&def)
	if err != nil {
		t.Fatalf("read constraint %s: %v", name, err)
	}
	return def
}

// TestContentTypeConstraintsMatchConfig requires the SQL content-type
// allow-lists to equal {""} ∪ config.UploadContentTypes() exactly: a
// configured type missing from SQL and an SQL-only extra both fail.
func TestContentTypeConstraintsMatchConfig(t *testing.T) {
	s := pgtest.Migrated(t)
	for name, column := range map[string]string{
		"media_upload_content_type_valid": "upload_content_type",
		"media_source_content_type_valid": "source_content_type",
	} {
		def := constraintDef(t, s.DB, name)
		col, values, err := parseAllowList(def)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if col != column {
			t.Errorf("%s constrains %q, want %q", name, col, column)
		}
		if missing, extra := diffAllowList(values); len(missing) > 0 || len(extra) > 0 {
			t.Errorf("%s differs from config.UploadContentTypes(): missing %q, SQL-only %q (definition: %s)", name, missing, extra, def)
		}
	}
}

// TestContentTypeParityDetectsDrift proves the parity check works in both
// directions against real constraint definitions: it alters the
// constraints in an isolated schema and expects the drift to be reported.
func TestContentTypeParityDetectsDrift(t *testing.T) {
	s := pgtest.Migrated(t)
	ctx := context.Background()
	replace := func(list string) []string {
		t.Helper()
		if _, err := s.DB.ExecContext(ctx, `ALTER TABLE media DROP CONSTRAINT media_upload_content_type_valid,
			ADD CONSTRAINT media_upload_content_type_valid CHECK (upload_content_type IN (`+list+`))`); err != nil {
			t.Fatal(err)
		}
		_, values, err := parseAllowList(constraintDef(t, s.DB, "media_upload_content_type_valid"))
		if err != nil {
			t.Fatal(err)
		}
		return values
	}
	all := "'', 'video/mp4', 'video/quicktime', 'video/webm'"
	if missing, extra := diffAllowList(replace(all)); len(missing)+len(extra) != 0 {
		t.Fatalf("baseline reported drift: %q %q", missing, extra)
	}
	if missing, extra := diffAllowList(replace(all + ", 'video/ogg'")); len(missing) != 0 || !slices.Equal(extra, []string{"video/ogg"}) {
		t.Errorf("SQL-only extra not detected: missing %q, extra %q", missing, extra)
	}
	if missing, extra := diffAllowList(replace("'', 'video/mp4', 'video/quicktime'")); !slices.Equal(missing, []string{"video/webm"}) || len(extra) != 0 {
		t.Errorf("configured type missing from SQL not detected: missing %q, extra %q", missing, extra)
	}
	if missing, _ := diffAllowList(replace("'video/mp4', 'video/quicktime', 'video/webm'")); !slices.Equal(missing, []string{""}) {
		t.Errorf("missing empty value not detected: %q", missing)
	}
	if _, extra := diffAllowList(replace(all + ", 'it''s'")); !slices.Equal(extra, []string{"it's"}) {
		t.Errorf("quoted literal not decoded: %q", extra)
	}
}

func TestParseAllowListRejectsOtherShapes(t *testing.T) {
	for _, def := range []string{
		`CHECK ((upload_content_type <> ALL (ARRAY['x'::text])))`,
		`CHECK (((upload_content_type = ANY (ARRAY['video/mp4'::text])) OR (upload_content_type ~~ 'video/%'::text)))`,
		`CHECK ((upload_content_type = ANY (ARRAY['video/mp4'::text, lower('X'::text)])))`,
		`CHECK ((upload_content_type IS NOT NULL))`,
	} {
		if _, _, err := parseAllowList(def); err == nil {
			t.Errorf("accepted %s", def)
		}
	}
	col, values, err := parseAllowList(`CHECK ((upload_content_type = ANY (ARRAY[''::text, 'video/mp4'::text])))`)
	if err != nil || col != "upload_content_type" || !slices.Equal(values, []string{"", "video/mp4"}) {
		t.Fatalf("parse = %q %q %v", col, values, err)
	}
}

// TestExpireSkipsRowsLockedByCompletion holds the row lock a completion
// takes (SELECT ... FOR UPDATE) and checks that cleanup skips that row
// without blocking, then expires it once the lock is released.
func TestExpireSkipsRowsLockedByCompletion(t *testing.T) {
	pg, s := seeded(t, memory.SampleDataset())
	ctx := context.Background()
	created := time.Now().Add(-48 * time.Hour)
	for _, id := range []string{"vid-locked", "vid-free"} {
		if _, err := pg.CreateMedia(ctx, repository.Media{ID: id, OwnerID: "user-alice", Title: "t", Status: repository.MediaStatusPendingUpload,
			CreatedAt: created, UploadContentType: "video/mp4", UploadSizeBytes: 10, UploadURLExpiresAt: created.Add(time.Minute)}); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	var id string
	if err := tx.QueryRowContext(ctx, `SELECT id FROM media WHERE id = 'vid-locked' FOR UPDATE`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	quick, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	ids, err := pg.ExpireStalePendingUploads(quick, time.Now(), 100, time.Now())
	if err != nil || !reflect.DeepEqual(ids, []string{"vid-free"}) {
		t.Fatalf("with vid-locked locked: %v %v (cleanup must skip it without blocking)", ids, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	ids, err = pg.ExpireStalePendingUploads(ctx, time.Now(), 100, time.Now())
	if err != nil || !reflect.DeepEqual(ids, []string{"vid-locked"}) {
		t.Fatalf("after unlock: %v %v", ids, err)
	}
}

// TestUpgradeInitialisesLegacyPendingExpiry upgrades a version-3 database
// with an old pending upload: it gets now + 3600 s (the longest possible
// URL lifetime), is not expired on the basis of created_at, and other rows
// get no expiry.
func TestUpgradeInitialisesLegacyPendingExpiry(t *testing.T) {
	s := schemaAt(t, 3)
	ctx := context.Background()
	old := time.Now().Add(-30 * 24 * time.Hour)
	for _, q := range []string{
		`INSERT INTO users (id) VALUES ('u1')`,
		`INSERT INTO media (id, owner_id, title, status, manifest_path, created_at, upload_content_type, upload_size_bytes)
		 VALUES ('m-legacy-pending', 'u1', 't', 'pending_upload', '', $1, 'video/mp4', 10)`,
		`INSERT INTO media (id, owner_id, title, status, manifest_path, created_at, published_at)
		 VALUES ('m-legacy-ready', 'u1', 't', 'ready', 'master.m3u8', $1, $1)`,
	} {
		var args []any
		if strings.Contains(q, "$1") {
			args = append(args, old)
		}
		if _, err := s.DB.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	before := time.Now()
	applied, err := postgres.Migrate(ctx, s.DB)
	if err != nil || len(applied) != 1 || applied[0].Version != 4 {
		t.Fatalf("upgrade: %+v %v", applied, err)
	}
	store, err := postgres.Open(ctx, postgres.Options{URL: s.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	m, err := store.GetMedia(ctx, "m-legacy-pending")
	if err != nil {
		t.Fatal(err)
	}
	if lo, hi := before.Add(time.Hour-time.Minute), time.Now().Add(time.Hour+time.Minute); m.UploadURLExpiresAt.Before(lo) || m.UploadURLExpiresAt.After(hi) {
		t.Fatalf("legacy pending expiry = %v, want about now + 1h", m.UploadURLExpiresAt)
	}
	if r, _ := store.GetMedia(ctx, "m-legacy-ready"); !r.UploadURLExpiresAt.IsZero() {
		t.Fatalf("non-pending row got an expiry: %v", r.UploadURLExpiresAt)
	}
	// Neither "now" nor the default 12-hour grace expires it.
	for _, cutoff := range []time.Time{time.Now(), time.Now().Add(-12 * time.Hour)} {
		if ids, err := store.ExpireStalePendingUploads(ctx, cutoff, 100, time.Now()); err != nil || len(ids) != 0 {
			t.Fatalf("legacy pending upload expired at cutoff %v: %v %v", cutoff, ids, err)
		}
	}
}

func TestUploadURLExpiryConstraints(t *testing.T) {
	_, s := seeded(t, memory.SampleDataset())
	ctx := context.Background()
	for name, q := range map[string]string{
		"pending without expiry": `INSERT INTO media (id, owner_id, title, status, manifest_path, upload_content_type, upload_size_bytes)
			VALUES ('m-e', 'user-alice', 't', 'pending_upload', '', 'video/mp4', 10)`,
		"expiry not after creation": `INSERT INTO media (id, owner_id, title, status, manifest_path, upload_content_type, upload_size_bytes, created_at, upload_url_expires_at)
			VALUES ('m-e', 'user-alice', 't', 'pending_upload', '', 'video/mp4', 10, now(), now() - interval '1 second')`,
		"expiry without declaration": `INSERT INTO media (id, owner_id, title, status, manifest_path, published_at, upload_url_expires_at)
			VALUES ('m-e', 'user-alice', 't', 'ready', 'master.m3u8', now(), now() + interval '1 hour')`,
	} {
		if _, err := s.DB.ExecContext(ctx, q); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestCleanupDatabaseErrors(t *testing.T) {
	pg, _ := seeded(t, memory.SampleDataset())
	if err := pg.Close(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := pg.ExpireStalePendingUploads(ctx, time.Now(), 10, time.Now()); err == nil || errors.Is(err, repository.ErrNotFound) {
		t.Errorf("expire on a closed database: %v", err)
	}
	if err := pg.RecordUploadURL(ctx, "vid-alice-001", time.Now()); err == nil || errors.Is(err, repository.ErrNotFound) || errors.Is(err, repository.ErrStatusConflict) {
		t.Errorf("record on a closed database: %v", err)
	}
}

// rolesSQLPath is the provisioning script shipped for operators.
const rolesSQLPath = "../../../deployments/postgres/roles.sql"

// psqlVar matches psql variable interpolations :"name" (identifier) and
// :'name' (literal).
var psqlVar = regexp.MustCompile(`:"([a-z_]+)"|:'([a-z_]+)'`)

// applyRolesSQL runs deployments/postgres/roles.sql the way psql would:
// meta-commands are skipped and :"var" / :'var' are replaced with quoted
// values, so the test exercises the shipped file itself.
func applyRolesSQL(t *testing.T, db *sql.DB, vars map[string]string) {
	t.Helper()
	raw, err := os.ReadFile(rolesSQLPath)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, line := range strings.Split(string(raw), "\n") {
		if before, _, found := strings.Cut(line, "--"); found {
			line = before
		}
		if strings.HasPrefix(strings.TrimSpace(line), `\`) {
			continue
		}
		lines = append(lines, line)
	}
	script := psqlVar.ReplaceAllStringFunc(strings.Join(lines, "\n"), func(m string) string {
		sub := psqlVar.FindStringSubmatch(m)
		if name := sub[1]; name != "" {
			v, ok := vars[name]
			if !ok {
				t.Fatalf("roles.sql uses unknown variable %q", name)
			}
			return `"` + strings.ReplaceAll(v, `"`, `""`) + `"`
		}
		v, ok := vars[sub[2]]
		if !ok {
			t.Fatalf("roles.sql uses unknown variable %q", sub[2])
		}
		return `'` + strings.ReplaceAll(v, `'`, `''`) + `'`
	})
	for _, stmt := range strings.Split(script, ";") {
		if stmt = strings.TrimSpace(stmt); stmt == "" {
			continue
		}
		if _, err := db.ExecContext(context.Background(), stmt); err != nil {
			t.Fatalf("roles.sql: %v\n%s", err, stmt)
		}
	}
}

// roleURL returns base with the connection user replaced (test servers use
// trust authentication, so no password is involved).
func roleURL(t *testing.T, base, role string) string {
	t.Helper()
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.User(role)
	return u.String()
}

func isInsufficientPrivilege(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "42501"
}

// TestRuntimeRoleLeastPrivilege provisions the two roles with the shipped
// roles.sql and checks that the runtime role can do exactly what the API
// does — every read and write path, through the real adapter — and nothing
// else: no ownership or declaration changes, no DELETE, no writes to users,
// grants or schema_migrations, no DDL, no TEMP and no migrations.
func TestRuntimeRoleLeastPrivilege(t *testing.T) {
	s := pgtest.New(t)
	ctx := context.Background()
	admin := s.DB
	var dbName string
	if err := admin.QueryRowContext(ctx, `SELECT current_database()`).Scan(&dbName); err != nil {
		t.Fatal(err)
	}
	suffix := strings.TrimPrefix(s.Name, "t_")
	migrator, runtime := "mig_"+suffix, "app_"+suffix
	for _, r := range []string{migrator, runtime} {
		if _, err := admin.ExecContext(ctx, `CREATE ROLE "`+r+`" LOGIN`); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		// Hand everything back to the admin user (pgtest drops the schema
		// afterwards), remove remaining privileges, then the roles.
		for _, q := range []string{
			`REASSIGN OWNED BY "` + migrator + `", "` + runtime + `" TO CURRENT_USER`,
			`DROP OWNED BY "` + migrator + `", "` + runtime + `"`,
			`DROP ROLE "` + migrator + `"`, `DROP ROLE "` + runtime + `"`,
		} {
			if _, err := admin.ExecContext(context.Background(), q); err != nil {
				t.Errorf("cleanup %q: %v", q, err)
			}
		}
	})
	vars := map[string]string{"db": dbName, "schema": s.Name, "migrator": migrator, "runtime": runtime}

	// Bootstrap (documented prerequisite), then migrate and seed as the
	// migration role, then apply the privileges.
	if _, err := admin.ExecContext(ctx, `ALTER SCHEMA "`+s.Name+`" OWNER TO "`+migrator+`"`); err != nil {
		t.Fatal(err)
	}
	migDB, err := postgres.OpenDB(postgres.Options{URL: roleURL(t, s.URL, migrator)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = migDB.Close() })
	if _, err := postgres.Migrate(ctx, migDB); err != nil {
		t.Fatalf("migrate as the migration role: %v", err)
	}
	ds := memory.SampleDataset()
	if _, err := postgres.Import(ctx, migDB, postgres.Dataset{Users: ds.Users, Media: ds.Media, Grants: ds.Grants}); err != nil {
		t.Fatalf("seed as the migration role: %v", err)
	}
	applyRolesSQL(t, admin, vars)
	applyRolesSQL(t, admin, vars) // idempotent

	rtURL := roleURL(t, s.URL, runtime)
	store, err := postgres.Open(ctx, postgres.Options{URL: rtURL})
	if err != nil {
		t.Fatalf("open as the runtime role (includes the schema check): %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	rtDB, err := postgres.OpenDB(postgres.Options{URL: rtURL})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rtDB.Close() })

	// Every runtime path succeeds and behaves exactly like the memory
	// adapter: reads, create, every lifecycle transition, source keys.
	mem, _ := memory.New(memory.SampleDataset())
	memTrace := repotest.Script(t, mem)
	rtTrace := repotest.Script(t, store)
	if len(rtTrace) != len(memTrace) {
		t.Fatalf("trace lengths differ: %d vs %d", len(rtTrace), len(memTrace))
	}
	for i := range memTrace {
		if !reflect.DeepEqual(memTrace[i], rtTrace[i]) {
			t.Errorf("as runtime role, step %q differs\n memory:  %+v\n runtime: %+v", memTrace[i].Name, memTrace[i], rtTrace[i])
		}
	}
	// Capped create, renewal, completion and cleanup.
	created := time.Now().Add(-48 * time.Hour)
	pend := func(id string) repository.Media {
		return repository.Media{ID: id, OwnerID: "user-carol", Title: "t", Status: repository.MediaStatusPendingUpload,
			CreatedAt: created, UploadContentType: "video/mp4", UploadSizeBytes: 10, UploadURLExpiresAt: created.Add(time.Minute)}
	}
	for _, id := range []string{"vid-rt-stale", "vid-rt-done"} {
		if _, err := store.CreatePendingUpload(ctx, pend(id), 5); err != nil {
			t.Fatalf("CreatePendingUpload as runtime: %v", err)
		}
	}
	if err := store.RecordUploadURL(ctx, "vid-rt-done", time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("RecordUploadURL as runtime: %v", err)
	}
	if _, err := store.TransitionMedia(ctx, repository.MediaTransition{MediaID: "vid-rt-done", From: repository.MediaStatusPendingUpload,
		To: repository.MediaStatusUploaded, SourceObjectKey: "uploads/vid-rt-done/source.mp4", SourceVersionID: "v1",
		SourceETag: `"e"`, SourceSizeBytes: 10, SourceContentType: "video/mp4", At: time.Now()}); err != nil {
		t.Fatalf("complete as runtime: %v", err)
	}
	// (The contract script above also leaves stale pending uploads behind.)
	if ids, err := store.ExpireStalePendingUploads(ctx, time.Now(), 100, time.Now()); err != nil ||
		!slices.Contains(ids, "vid-rt-stale") || slices.Contains(ids, "vid-rt-done") {
		t.Fatalf("cleanup as runtime: %v %v", ids, err)
	}
	if m, err := store.GetMedia(ctx, "vid-rt-stale"); err != nil || m.FailureReason != repository.FailureReasonUploadExpired {
		t.Fatalf("expired as runtime: %+v %v", m, err)
	}
	if err := store.Ping(ctx); err != nil {
		t.Fatal(err)
	}

	// Everything else is denied.
	denied := map[string]string{
		"change owner":            `UPDATE media SET owner_id = 'user-bob' WHERE id = 'vid-alice-001'`,
		"change title":            `UPDATE media SET title = 'x' WHERE id = 'vid-alice-001'`,
		"change declaration":      `UPDATE media SET upload_size_bytes = 1 WHERE id = 'vid-rt-done'`,
		"change creation time":    `UPDATE media SET created_at = now() WHERE id = 'vid-alice-001'`,
		"delete media":            `DELETE FROM media WHERE id = 'vid-alice-001'`,
		"truncate":                `TRUNCATE media`,
		"insert user":             `INSERT INTO users (id) VALUES ('intruder')`,
		"update user":             `UPDATE users SET disabled = false WHERE id = 'user-dave'`,
		"insert grant":            `INSERT INTO access_grants (user_id, media_id) VALUES ('user-carol', 'vid-alice-001')`,
		"delete grant":            `DELETE FROM access_grants`,
		"write schema_migrations": `DELETE FROM schema_migrations`,
		"create table":            `CREATE TABLE intruder (id int)`,
		"create table in public":  `CREATE TABLE public.intruder (id int)`,
		"alter table":             `ALTER TABLE media ADD COLUMN intruder int`,
		"drop table":              `DROP TABLE access_grants`,
		"create index":            `CREATE INDEX intruder_idx ON media (title)`,
		"create temp table":       `CREATE TEMP TABLE intruder (id int)`,
		"insert unlisted column":  `INSERT INTO media (id, owner_id, title, status, manifest_path, published_at) VALUES ('m-x', 'user-carol', 't', 'ready', 'master.m3u8', now())`,
	}
	for name, q := range denied {
		if _, err := rtDB.ExecContext(ctx, q); !isInsufficientPrivilege(err) {
			t.Errorf("%s: err = %v, want insufficient_privilege (42501)", name, err)
		}
	}
	// Seeding needs the migration role.
	if _, err := postgres.Import(ctx, rtDB, postgres.Dataset{Users: []repository.User{{ID: "intruder"}}}); !isInsufficientPrivilege(err) {
		t.Errorf("seed as runtime: %v", err)
	}
	// Applying a migration is refused: hide the latest one from the
	// bookkeeping (as the admin) and let the runtime role try to apply it.
	ms, _ := postgres.Migrations()
	latest := ms[len(ms)-1]
	if _, err := admin.ExecContext(ctx, `DELETE FROM schema_migrations WHERE version = $1`, latest.Version); err != nil {
		t.Fatal(err)
	}
	if _, err := postgres.Migrate(ctx, rtDB); !isInsufficientPrivilege(err) {
		t.Errorf("migrate as runtime: %v, want insufficient_privilege", err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO schema_migrations (version, name, checksum) VALUES ($1, $2, $3)`,
		latest.Version, latest.Name, latest.Checksum); err != nil {
		t.Fatal(err)
	}

	// Re-running roles.sql removes privileges granted outside it, including
	// column privileges.
	for _, q := range []string{
		`GRANT DELETE ON media TO "` + runtime + `"`,
		`GRANT UPDATE (owner_id) ON media TO "` + runtime + `"`,
		`GRANT INSERT ON users TO "` + runtime + `"`,
		`GRANT CREATE ON SCHEMA "` + s.Name + `" TO "` + runtime + `"`,
	} {
		if _, err := admin.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	applyRolesSQL(t, admin, vars)
	for name, q := range map[string]string{
		"delete after re-run":       `DELETE FROM media WHERE id = 'vid-alice-001'`,
		"owner change after re-run": `UPDATE media SET owner_id = 'user-bob' WHERE id = 'vid-alice-001'`,
		"insert user after re-run":  `INSERT INTO users (id) VALUES ('intruder')`,
		"create table after re-run": `CREATE TABLE intruder (id int)`,
	} {
		if _, err := rtDB.ExecContext(ctx, q); !isInsufficientPrivilege(err) {
			t.Errorf("%s: err = %v, want insufficient_privilege", name, err)
		}
	}
	// And the runtime role still works afterwards.
	if _, err := store.GetMedia(ctx, "vid-alice-001"); err != nil {
		t.Fatalf("runtime read after re-run: %v", err)
	}
}
