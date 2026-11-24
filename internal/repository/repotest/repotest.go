// Package repotest is the shared behavioural contract for repository
// adapters that implement repository.MediaWriter. Each adapter's tests run
// RunWriterContract against a fresh store; the PostgreSQL tests also
// compare Script traces with the memory adapter for exact parity.
//
// It is imported only by tests.
package repotest

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"media-api/internal/repository"
	"media-api/internal/repository/memory"
)

// WriteStore is an adapter under test.
type WriteStore interface {
	repository.Store
	repository.MediaWriter
}

// Factory returns a fresh store loaded with ds.
type Factory func(t *testing.T, ds memory.Dataset) WriteStore

// Base is the reference time used by Script. It deliberately carries
// nanoseconds and a non-UTC zone so time normalization is exercised.
var Base = time.Date(2026, 11, 20, 11, 0, 0, 123456789, time.FixedZone("CET", 3600))

// Step is one recorded operation of Script.
type Step struct {
	Name  string
	Media repository.Media
	IDs   []string
	Err   string // ErrClass of the returned error
}

// ErrClass names the repository sentinel an error matches, so adapters can
// be compared without depending on message wording.
func ErrClass(err error) string {
	for _, c := range []struct {
		name string
		err  error
	}{
		{"status_conflict", repository.ErrStatusConflict},
		{"invalid_transition", repository.ErrInvalidTransition},
		{"conflict", repository.ErrConflict},
		{"invalid_media", repository.ErrInvalidMedia},
		{"not_found", repository.ErrNotFound},
	} {
		if errors.Is(err, c.err) {
			return c.name
		}
	}
	if err != nil {
		return "other: " + err.Error()
	}
	return ""
}

// Declared upload used by Script: every pending record declares this
// content type and size, and verified uploads report the same values.
const (
	declaredType = "video/mp4"
	declaredSize = int64(4096)
)

func pending(id, owner, title string, at time.Time) repository.Media {
	return repository.Media{ID: id, OwnerID: owner, Title: title, Description: "d " + id, DurationSeconds: 7,
		Status: repository.MediaStatusPendingUpload, CreatedAt: at,
		UploadContentType: declaredType, UploadSizeBytes: declaredSize,
		UploadURLExpiresAt: at.Add(15 * time.Minute)}
}

// sortedKeys keeps Script deterministic, so traces can be compared step by
// step across adapters.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// withSource fills the verified-object fields of a pending_upload →
// uploaded transition as a completed S3 upload would report them.
func withSource(tr *repository.MediaTransition, key, version string) {
	tr.SourceObjectKey = key
	tr.SourceVersionID = version
	tr.SourceETag = `"etag-` + version + `"`
	tr.SourceSizeBytes = declaredSize
	tr.SourceContentType = declaredType
}

// Script runs a fixed sequence of writes and reads against s, which must
// be loaded with memory.SampleDataset, and returns what every step
// returned. Expected failures are listed in scriptWant; every other step
// must succeed.
func Script(t *testing.T, s WriteStore) []Step {
	t.Helper()
	ctx := context.Background()
	var trace []Step
	at := func(min int) time.Time { return Base.Add(time.Duration(min) * time.Minute) }
	create := func(name string, m repository.Media) {
		got, err := s.CreateMedia(ctx, m)
		trace = append(trace, Step{Name: name, Media: got, Err: ErrClass(err)})
	}
	move := func(name string, tr repository.MediaTransition) {
		got, err := s.TransitionMedia(ctx, tr)
		trace = append(trace, Step{Name: name, Media: got, Err: ErrClass(err)})
	}
	getAs := func(name, id string) {
		got, err := s.GetMedia(ctx, id)
		trace = append(trace, Step{Name: name, Media: got, Err: ErrClass(err)})
	}
	get := func(id string) { getAs("get "+id, id) }
	tr := func(id string, from, to repository.MediaStatus, min int) repository.MediaTransition {
		return repository.MediaTransition{MediaID: id, From: from, To: to, At: at(min)}
	}
	const (
		P  = repository.MediaStatusPendingUpload
		U  = repository.MediaStatusUploaded
		PR = repository.MediaStatusProcessing
		R  = repository.MediaStatusReady
		F  = repository.MediaStatusFailed
		D  = repository.MediaStatusDisabled
	)
	key1 := "uploads/vid-new-001/source.mp4"

	// Creation.
	create("create", pending("vid-new-001", "user-alice", "New upload", at(0)))
	create("create duplicate", pending("vid-new-001", "user-alice", "Again", at(0)))
	create("create duplicate of seeded", pending("vid-alice-001", "user-alice", "Again", at(0)))
	create("create unknown owner", pending("vid-new-x", "ghost", "t", at(0)))
	ready := pending("vid-new-x", "user-alice", "t", at(0))
	ready.Status = R
	create("create not pending", ready)
	withManifest := pending("vid-new-x", "user-alice", "t", at(0))
	withManifest.ManifestPath = "master.m3u8"
	create("create with lifecycle field", withManifest)
	create("create bad id", pending("../x", "user-alice", "t", at(0)))
	create("create empty title", pending("vid-new-x", "user-alice", "", at(0)))
	create("create no time", pending("vid-new-x", "user-alice", "t", time.Time{}))
	createCases := map[string]func(*repository.Media){
		"create without declaration":         func(m *repository.Media) { m.UploadContentType, m.UploadSizeBytes = "", 0 },
		"create declaration without size":    func(m *repository.Media) { m.UploadSizeBytes = 0 },
		"create declaration without type":    func(m *repository.Media) { m.UploadContentType = "" },
		"create declaration negative size":   func(m *repository.Media) { m.UploadSizeBytes = -1 },
		"create declaration oversized":       func(m *repository.Media) { m.UploadSizeBytes = 5<<30 + 1 },
		"create declaration unsupported":     func(m *repository.Media) { m.UploadContentType = "text/html" },
		"create declaration with parameters": func(m *repository.Media) { m.UploadContentType = "video/mp4; codecs=avc1" },
		"create with verified metadata": func(m *repository.Media) {
			m.SourceETag, m.SourceSizeBytes, m.SourceContentType = `"e"`, declaredSize, declaredType
		},
		"create with version id": func(m *repository.Media) { m.SourceVersionID = "v1" },
	}
	for _, name := range sortedKeys(createCases) {
		mutate := createCases[name]
		m := pending("vid-new-x", "user-alice", "t", at(0))
		mutate(&m)
		create(name, m)
	}
	get("vid-new-001")
	get("vid-new-x")

	// Invalid and stale transitions change nothing.
	move("skip to ready", tr("vid-new-001", P, R, 1))
	move("uploaded without key", tr("vid-new-001", P, U, 1))
	bad := tr("vid-new-001", P, U, 1)
	withSource(&bad, "uploads/vid-new-001/../x", "v1")
	move("uploaded bad key", bad)
	keyOnly := tr("vid-new-001", P, U, 1)
	keyOnly.SourceObjectKey = key1
	move("uploaded without verified metadata", keyOnly)
	uploadCases := map[string]func(*repository.MediaTransition){
		"uploaded size mismatch":    func(x *repository.MediaTransition) { x.SourceSizeBytes = declaredSize + 1 },
		"uploaded type mismatch":    func(x *repository.MediaTransition) { x.SourceContentType = "video/webm" },
		"uploaded without version":  func(x *repository.MediaTransition) { x.SourceVersionID = "" },
		"uploaded without etag":     func(x *repository.MediaTransition) { x.SourceETag = "" },
		"uploaded bad etag":         func(x *repository.MediaTransition) { x.SourceETag = `"a b"` },
		"uploaded bad version":      func(x *repository.MediaTransition) { x.SourceVersionID = "v\x00" },
		"uploaded unsupported type": func(x *repository.MediaTransition) { x.SourceContentType = "text/html" },
		"uploaded zero size":        func(x *repository.MediaTransition) { x.SourceSizeBytes = 0 },
	}
	for _, name := range sortedKeys(uploadCases) {
		mutate := uploadCases[name]
		x := tr("vid-new-001", P, U, 1)
		withSource(&x, key1, "v1")
		mutate(&x)
		move(name, x)
	}
	metaElsewhere := tr("vid-new-001", P, F, 1)
	metaElsewhere.FailureReason = "x"
	metaElsewhere.SourceETag = `"e"`
	move("verified metadata on other transition", metaElsewhere)
	flagElsewhere := tr("vid-new-001", P, D, 1)
	flagElsewhere.AllowMissingVersionID = true
	move("unversioned flag on other transition", flagElsewhere)
	move("stale from", tr("vid-new-001", U, PR, 1))
	move("same status", tr("vid-new-001", P, P, 1))
	missing := tr("vid-missing", P, F, 1)
	missing.FailureReason = "x"
	move("missing media", missing)
	getAs("get vid-new-001 after rejected writes", "vid-new-001")

	// Happy path.
	up := tr("vid-new-001", P, U, 1)
	withSource(&up, key1, "v1")
	move("uploaded", up)
	move("uploaded again (stale)", up)
	move("processing", tr("vid-new-001", U, PR, 2))
	move("ready without manifest", tr("vid-new-001", PR, R, 3))
	pub := tr("vid-new-001", PR, R, 3)
	pub.ManifestPath = "hls/master.m3u8"
	move("ready", pub)
	move("disable", tr("vid-new-001", R, D, 4))
	move("re-enable", tr("vid-new-001", D, R, 5))
	get("vid-new-001")

	// Source keys are unique.
	create("create second", pending("vid-new-002", "user-bob", "Second", at(6)))
	dup := tr("vid-new-002", P, U, 7)
	withSource(&dup, key1, "v2")
	move("duplicate source key", dup)
	get("vid-new-002")

	// Failure and retry.
	noReason := tr("vid-new-002", P, F, 8)
	move("failed without reason", noReason)
	ctrl := tr("vid-new-002", P, F, 8)
	ctrl.FailureReason = "line1\nline2"
	move("failed control chars", ctrl)
	fail := tr("vid-new-002", P, F, 8)
	fail.FailureReason = "upload expired"
	move("failed", fail)
	move("retry", tr("vid-new-002", F, P, 9))
	move("disable never published", tr("vid-new-002", P, D, 10))
	move("re-enable never published", tr("vid-new-002", D, R, 11))
	get("vid-new-002")

	// A released source key can be reused.
	create("create third", pending("vid-new-003", "user-alice", "Third", at(12)))
	create("create fourth", pending("vid-new-004", "user-alice", "Fourth", at(12)))
	key2 := "uploads/shared/source.mov"
	k := tr("vid-new-003", P, U, 13)
	withSource(&k, key2, "v3")
	move("third uploaded", k)
	f := tr("vid-new-003", U, F, 14)
	f.FailureReason = "corrupt source"
	move("third failed", f)
	move("third disabled keeps reason", tr("vid-new-003", F, D, 15))
	k4 := tr("vid-new-004", P, U, 16)
	withSource(&k4, key2, "v4")
	move("fourth reuses key while held", k4)
	create("create fifth", pending("vid-new-005", "user-alice", "Fifth", at(17)))
	k5 := tr("vid-new-005", P, U, 18)
	withSource(&k5, "uploads/vid-new-005/a.mp4", "v5")
	move("fifth uploaded", k5)
	f5 := tr("vid-new-005", U, F, 19)
	f5.FailureReason = "transcode error"
	move("fifth failed", f5)
	move("fifth retry releases key", tr("vid-new-005", F, P, 20))
	k5b := tr("vid-new-004", P, U, 21)
	withSource(&k5b, "uploads/vid-new-005/a.mp4", "v6")
	move("fourth takes released key", k5b)

	// Unversioned buckets (local emulators) need an explicit opt-in.
	create("create sixth", pending("vid-new-006", "user-alice", "Sixth", at(21)))
	u6 := tr("vid-new-006", P, U, 21)
	withSource(&u6, "uploads/vid-new-006/source.mp4", "")
	u6.AllowMissingVersionID = true
	move("uploaded unversioned with opt-in", u6)

	// Seeded (pre-lifecycle) media keeps working.
	move("legacy processing to ready", tr("vid-alice-003", PR, R, 22))
	move("legacy disable", tr("vid-alice-001", R, D, 23))
	move("legacy re-enable", tr("vid-alice-001", D, R, 24))
	for _, id := range []string{"vid-alice-001", "vid-alice-002", "vid-alice-003", "vid-new-003", "vid-new-004", "vid-new-005"} {
		get(id)
	}

	// New media is listed like seeded media.
	ids, err := s.ListAccessibleMediaIDs(ctx, "user-alice", "", 100, at(30))
	trace = append(trace, Step{Name: "list alice", IDs: ids, Err: ErrClass(err)})
	ids, err = s.ListAccessibleMediaIDs(ctx, "user-alice", "vid-alice-003", 2, at(30))
	trace = append(trace, Step{Name: "list alice after cursor", IDs: ids, Err: ErrClass(err)})
	return trace
}

// scriptWant is the expected outcome of each Script step that must fail.
var scriptWant = map[string]string{
	"create duplicate":             "conflict",
	"create duplicate of seeded":   "conflict",
	"create unknown owner":         "invalid_media",
	"create not pending":           "invalid_media",
	"create with lifecycle field":  "invalid_media",
	"create bad id":                "invalid_media",
	"create empty title":           "invalid_media",
	"create no time":               "invalid_media",
	"get vid-new-x":                "not_found",
	"skip to ready":                "invalid_transition",
	"uploaded without key":         "invalid_transition",
	"uploaded bad key":             "invalid_transition",
	"stale from":                   "status_conflict",
	"same status":                  "invalid_transition",
	"missing media":                "not_found",
	"uploaded again (stale)":       "status_conflict",
	"ready without manifest":       "invalid_transition",
	"duplicate source key":         "conflict",
	"failed without reason":        "invalid_transition",
	"failed control chars":         "invalid_transition",
	"re-enable never published":    "invalid_transition",
	"fourth reuses key while held": "conflict",

	"create without declaration":            "invalid_media",
	"create declaration without size":       "invalid_media",
	"create declaration without type":       "invalid_media",
	"create declaration negative size":      "invalid_media",
	"create declaration oversized":          "invalid_media",
	"create declaration unsupported":        "invalid_media",
	"create declaration with parameters":    "invalid_media",
	"create with verified metadata":         "invalid_media",
	"create with version id":                "invalid_media",
	"uploaded without verified metadata":    "invalid_transition",
	"uploaded size mismatch":                "invalid_transition",
	"uploaded type mismatch":                "invalid_transition",
	"uploaded without version":              "invalid_transition",
	"uploaded without etag":                 "invalid_transition",
	"uploaded bad etag":                     "invalid_transition",
	"uploaded bad version":                  "invalid_transition",
	"uploaded unsupported type":             "invalid_transition",
	"uploaded zero size":                    "invalid_transition",
	"verified metadata on other transition": "invalid_transition",
	"unversioned flag on other transition":  "invalid_transition",
}

// RunWriterContract checks the MediaWriter contract against stores built by
// newStore.
func RunWriterContract(t *testing.T, newStore Factory) {
	t.Run("script", func(t *testing.T) {
		s := newStore(t, memory.SampleDataset())
		trace := Script(t, s)
		byName := map[string]Step{}
		for _, st := range trace {
			if want := scriptWant[st.Name]; st.Err != want {
				t.Errorf("%s: err = %q, want %q", st.Name, st.Err, want)
			}
			if st.Err != "" && !reflect.DeepEqual(st.Media, repository.Media{}) {
				t.Errorf("%s: failed step returned a record", st.Name)
			}
			byName[st.Name] = st
		}
		checkScriptResults(t, byName)
	})
	t.Run("concurrent transitions apply once", func(t *testing.T) {
		testConcurrentTransitions(t, newStore(t, memory.SampleDataset()))
	})
	t.Run("pending upload limit", func(t *testing.T) {
		testPendingUploadLimit(t, newStore(t, memory.SampleDataset()))
	})
	t.Run("pending upload limit under concurrency", func(t *testing.T) {
		testPendingUploadLimitConcurrent(t, newStore(t, memory.SampleDataset()))
	})
	t.Run("expire stale pending uploads", func(t *testing.T) {
		testExpireStale(t, newStore(t, memory.SampleDataset()))
	})
	t.Run("expire in bounded batches", func(t *testing.T) {
		testExpireBatches(t, newStore(t, memory.SampleDataset()))
	})
	t.Run("record upload URL", func(t *testing.T) {
		testRecordUploadURL(t, newStore(t, memory.SampleDataset()))
	})
	t.Run("concurrent cleaners", func(t *testing.T) {
		testConcurrentCleaners(t, newStore(t, memory.SampleDataset()))
	})
	t.Run("completion racing cleanup", func(t *testing.T) {
		testCompletionRacingCleanup(t, newStore(t, memory.SampleDataset()))
	})
	t.Run("cancelled context", func(t *testing.T) {
		s := newStore(t, memory.SampleDataset())
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := s.CreateMedia(ctx, pending("vid-c", "user-alice", "t", Base)); !errors.Is(err, context.Canceled) {
			t.Errorf("CreateMedia: %v", err)
		}
		if _, err := s.ExpireStalePendingUploads(ctx, Base, 10, Base); !errors.Is(err, context.Canceled) {
			t.Errorf("ExpireStalePendingUploads: %v", err)
		}
		if err := s.RecordUploadURL(ctx, "vid-alice-001", Base); !errors.Is(err, context.Canceled) {
			t.Errorf("RecordUploadURL: %v", err)
		}
		tr := repository.MediaTransition{MediaID: "vid-alice-001", From: repository.MediaStatusReady, To: repository.MediaStatusDisabled, At: Base}
		if _, err := s.TransitionMedia(ctx, tr); !errors.Is(err, context.Canceled) {
			t.Errorf("TransitionMedia: %v", err)
		}
		if m, _ := s.GetMedia(context.Background(), "vid-alice-001"); m.Status != repository.MediaStatusReady {
			t.Error("cancelled transition was applied")
		}
	})
}

func checkScriptResults(t *testing.T, by map[string]Step) {
	t.Helper()
	norm := repository.NormalizeTime
	at := func(min int) time.Time { return norm(Base.Add(time.Duration(min) * time.Minute)) }

	created := by["create"].Media
	if created.Status != repository.MediaStatusPendingUpload || !created.CreatedAt.Equal(at(0)) ||
		created.CreatedAt.Location() != time.UTC || created.CreatedAt.Nanosecond()%1000 != 0 {
		t.Errorf("created = %+v", created)
	}
	// Rejected writes left the record exactly as created.
	if got := by["get vid-new-001 after rejected writes"].Media; !reflect.DeepEqual(got, created) {
		t.Errorf("after rejected writes:\n got  %+v\n want %+v", got, created)
	}

	final := by["re-enable"].Media
	want := created
	want.Status = repository.MediaStatusReady
	want.SourceObjectKey = "uploads/vid-new-001/source.mp4"
	want.SourceVersionID, want.SourceETag = "v1", `"etag-v1"`
	want.SourceSizeBytes, want.SourceContentType = declaredSize, declaredType
	want.ManifestPath = "hls/master.m3u8"
	want.PublishedAt = at(3) // first publication, kept across disable/re-enable
	if !reflect.DeepEqual(final, want) {
		t.Errorf("after re-enable:\n got  %+v\n want %+v", final, want)
	}
	if !reflect.DeepEqual(by["get vid-new-001"].Media, final) {
		t.Error("GetMedia differs from the record TransitionMedia returned")
	}
	if d := by["disable"].Media; d.Status != repository.MediaStatusDisabled || !d.PublishedAt.Equal(at(3)) {
		t.Errorf("disabled = %+v", d)
	}

	if m := by["failed"].Media; m.FailureReason != "upload expired" {
		t.Errorf("failed = %+v", m)
	}
	if m := by["retry"].Media; m.FailureReason != "" || m.SourceObjectKey != "" || m.Status != repository.MediaStatusPendingUpload ||
		m.SourceVersionID != "" || m.SourceETag != "" || m.SourceSizeBytes != 0 || m.SourceContentType != "" ||
		m.UploadContentType != declaredType || m.UploadSizeBytes != declaredSize {
		t.Errorf("retry must clear the verified source and keep the declaration: %+v", m)
	}
	if m := by["uploaded"].Media; m.UploadContentType != declaredType || m.UploadSizeBytes != declaredSize ||
		m.SourceVersionID != "v1" || m.SourceETag != `"etag-v1"` || m.SourceSizeBytes != declaredSize || m.SourceContentType != declaredType {
		t.Errorf("uploaded = %+v", m)
	}
	if m := by["fifth failed"].Media; m.SourceVersionID != "v5" || m.SourceETag == "" {
		t.Errorf("failure must keep the verified source for diagnosis: %+v", m)
	}
	if m := by["uploaded unversioned with opt-in"].Media; m.SourceVersionID != "" || m.SourceETag == "" || m.Status != repository.MediaStatusUploaded {
		t.Errorf("unversioned upload = %+v", m)
	}
	if m := by["get vid-alice-002"].Media; m.UploadContentType != "" || m.UploadSizeBytes != 0 || m.SourceVersionID != "" || m.SourceETag != "" {
		t.Errorf("legacy media gained upload metadata: %+v", m)
	}
	if m := by["third disabled keeps reason"].Media; m.FailureReason != "corrupt source" || m.SourceObjectKey == "" {
		t.Errorf("disabled after failure = %+v", m)
	}
	if m := by["fourth takes released key"].Media; m.SourceObjectKey != "uploads/vid-new-005/a.mp4" {
		t.Errorf("released key = %+v", m)
	}

	seeded := memory.SampleDataset().Media[0] // vid-alice-001
	if m := by["legacy re-enable"].Media; !m.PublishedAt.Equal(seeded.CreatedAt) || m.ManifestPath != seeded.ManifestPath {
		t.Errorf("legacy media = %+v", m)
	}
	if m := by["legacy processing to ready"].Media; m.ManifestPath != "master.m3u8" || !m.PublishedAt.Equal(at(22)) {
		t.Errorf("legacy publish = %+v", m)
	}
	if m := by["get vid-alice-002"].Media; !m.PublishedAt.Equal(memory.SampleDataset().Media[1].CreatedAt) {
		t.Errorf("seeded ready media not treated as published: %+v", m)
	}

	wantIDs := []string{"vid-alice-001", "vid-alice-002", "vid-alice-003", "vid-new-001", "vid-new-003", "vid-new-004", "vid-new-005", "vid-new-006"}
	if got := by["list alice"].IDs; !slices.Equal(got, wantIDs) {
		t.Errorf("list = %v, want %v", got, wantIDs)
	}
	if got := by["list alice after cursor"].IDs; !slices.Equal(got, []string{"vid-new-001", "vid-new-003"}) {
		t.Errorf("list after cursor = %v", got)
	}
}

func testConcurrentTransitions(t *testing.T, s WriteStore) {
	ctx := context.Background()
	if _, err := s.CreateMedia(ctx, pending("vid-race", "user-alice", "Race", Base)); err != nil {
		t.Fatal(err)
	}
	const n = 8
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		winners []string
		classes = map[string]int{}
	)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			key := fmt.Sprintf("uploads/vid-race/attempt-%d.mp4", i)
			tr := repository.MediaTransition{
				MediaID: "vid-race", From: repository.MediaStatusPendingUpload, To: repository.MediaStatusUploaded,
				At: Base.Add(time.Second),
			}
			withSource(&tr, key, fmt.Sprintf("v%d", i))
			_, err := s.TransitionMedia(ctx, tr)
			mu.Lock()
			defer mu.Unlock()
			classes[ErrClass(err)]++
			if err == nil {
				winners = append(winners, key)
			}
		}()
	}
	wg.Wait()
	if len(winners) != 1 || classes["status_conflict"] != n-1 {
		t.Fatalf("winners %v, outcomes %v; want exactly one success and %d status conflicts", winners, classes, n-1)
	}
	m, err := s.GetMedia(ctx, "vid-race")
	if err != nil || m.SourceObjectKey != winners[0] || m.Status != repository.MediaStatusUploaded {
		t.Fatalf("stored %+v %v, winner %s", m, err, winners[0])
	}
}

func testPendingUploadLimit(t *testing.T, s WriteStore) {
	ctx := context.Background()
	create := func(id, owner string) error {
		_, err := s.CreatePendingUpload(ctx, pending(id, owner, "t", Base), 2)
		return err
	}
	for _, id := range []string{"vid-lim-1", "vid-lim-2"} {
		if err := create(id, "user-alice"); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
	}
	if err := create("vid-lim-3", "user-alice"); !errors.Is(err, repository.ErrPendingUploadLimit) {
		t.Fatalf("third pending upload: %v", err)
	}
	if _, err := s.GetMedia(ctx, "vid-lim-3"); !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("refused media was stored: %v", err)
	}
	// The cap is per owner.
	if err := create("vid-lim-bob", "user-bob"); err != nil {
		t.Fatalf("other owner: %v", err)
	}
	// Only pending uploads count: completing one frees a slot.
	tr := repository.MediaTransition{MediaID: "vid-lim-1", From: repository.MediaStatusPendingUpload, To: repository.MediaStatusUploaded, At: Base}
	withSource(&tr, "uploads/vid-lim-1/source.mp4", "v1")
	if _, err := s.TransitionMedia(ctx, tr); err != nil {
		t.Fatal(err)
	}
	if err := create("vid-lim-3", "user-alice"); err != nil {
		t.Fatalf("after completing one: %v", err)
	}
	// Seeded (non-pending) media never counts; invalid limits are refused.
	for _, limit := range []int{0, -1} {
		if _, err := s.CreatePendingUpload(ctx, pending("vid-lim-x", "user-carol", "t", Base), limit); !errors.Is(err, repository.ErrInvalidMedia) {
			t.Errorf("limit %d: %v", limit, err)
		}
	}
	// Validation is the same as CreateMedia.
	bad := pending("vid-lim-y", "user-carol", "t", Base)
	bad.UploadContentType = ""
	if _, err := s.CreatePendingUpload(ctx, bad, 5); !errors.Is(err, repository.ErrInvalidMedia) {
		t.Errorf("undeclared: %v", err)
	}
	if _, err := s.CreatePendingUpload(ctx, pending("vid-alice-001", "user-carol", "t", Base), 5); !errors.Is(err, repository.ErrConflict) {
		t.Errorf("duplicate ID: %v", err)
	}
}

func testPendingUploadLimitConcurrent(t *testing.T, s WriteStore) {
	const limit, n = 3, 12
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		ok      int
		limited int
		other   []error
	)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.CreatePendingUpload(context.Background(), pending(fmt.Sprintf("vid-conc-%02d", i), "user-carol", "t", Base), limit)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				ok++
			case errors.Is(err, repository.ErrPendingUploadLimit):
				limited++
			default:
				other = append(other, err)
			}
		}()
	}
	wg.Wait()
	if ok != limit || limited != n-limit || len(other) > 0 {
		t.Fatalf("created %d, limited %d, errors %v; want exactly %d created", ok, limited, other, limit)
	}
}

// pendingExpiring is a pending upload whose latest URL expires at exp.
func pendingExpiring(id, owner string, exp time.Time) repository.Media {
	m := pending(id, owner, "t", Base)
	m.UploadURLExpiresAt = exp
	return m
}

func mustCreate(t *testing.T, s WriteStore, m repository.Media) repository.Media {
	t.Helper()
	got, err := s.CreateMedia(context.Background(), m)
	if err != nil {
		t.Fatalf("create %s: %v", m.ID, err)
	}
	return got
}

func mustGet(t *testing.T, s WriteStore, id string) repository.Media {
	t.Helper()
	m, err := s.GetMedia(context.Background(), id)
	if err != nil {
		t.Fatalf("get %s: %v", id, err)
	}
	return m
}

func move(t *testing.T, s WriteStore, tr repository.MediaTransition) {
	t.Helper()
	if _, err := s.TransitionMedia(context.Background(), tr); err != nil {
		t.Fatalf("transition %s %s→%s: %v", tr.MediaID, tr.From, tr.To, err)
	}
}

func testExpireStale(t *testing.T, s WriteStore) {
	ctx := context.Background()
	old := Base.Add(time.Minute)
	stale1 := mustCreate(t, s, pendingExpiring("vid-stale-1", "user-alice", old))
	stale2 := mustCreate(t, s, pendingExpiring("vid-stale-2", "user-bob", old.Add(time.Minute)))
	mustCreate(t, s, pendingExpiring("vid-recent", "user-alice", Base.Add(10*time.Hour)))
	// Old records in every other state must be left alone.
	mustCreate(t, s, pendingExpiring("vid-old-up", "user-alice", old))
	up := repository.MediaTransition{MediaID: "vid-old-up", From: repository.MediaStatusPendingUpload, To: repository.MediaStatusUploaded, At: Base}
	withSource(&up, "uploads/vid-old-up/source.mp4", "v1")
	move(t, s, up)
	mustCreate(t, s, pendingExpiring("vid-old-failed", "user-alice", old))
	move(t, s, repository.MediaTransition{MediaID: "vid-old-failed", From: repository.MediaStatusPendingUpload, To: repository.MediaStatusFailed, FailureReason: "other", At: Base})
	mustCreate(t, s, pendingExpiring("vid-old-off", "user-alice", old))
	move(t, s, repository.MediaTransition{MediaID: "vid-old-off", From: repository.MediaStatusPendingUpload, To: repository.MediaStatusDisabled, At: Base})
	before := map[string]repository.Media{}
	for _, id := range []string{"vid-old-up", "vid-old-failed", "vid-old-off", "vid-alice-001", "vid-alice-003", "vid-recent"} {
		before[id] = mustGet(t, s, id)
	}

	at := Base.Add(2 * time.Hour)
	ids, err := s.ExpireStalePendingUploads(ctx, Base.Add(time.Hour), 100, at)
	if err != nil || !slices.Equal(ids, []string{"vid-stale-1", "vid-stale-2"}) {
		t.Fatalf("expired %v, %v", ids, err)
	}
	for _, orig := range []repository.Media{stale1, stale2} {
		m := mustGet(t, s, orig.ID)
		want := orig
		want.Status, want.FailureReason = repository.MediaStatusFailed, repository.FailureReasonUploadExpired
		if !reflect.DeepEqual(m, want) {
			t.Errorf("%s after expiry:\n got  %+v\n want %+v", orig.ID, m, want)
		}
	}
	for id, b := range before {
		if m := mustGet(t, s, id); !reflect.DeepEqual(m, b) {
			t.Errorf("%s changed:\n got  %+v\n want %+v", id, m, b)
		}
	}
	// Nothing left to expire; expiry is idempotent.
	if ids, err := s.ExpireStalePendingUploads(ctx, Base.Add(time.Hour), 100, at); err != nil || len(ids) != 0 {
		t.Fatalf("second run: %v %v", ids, err)
	}
	// Expired uploads free their owner's pending-upload slots.
	if _, err := s.CreatePendingUpload(ctx, pendingExpiring("vid-after", "user-bob", Base.Add(time.Hour)), 1); err != nil {
		t.Fatalf("slot not freed: %v", err)
	}
	for _, limit := range []int{0, -1, repository.MaxExpireBatch + 1} {
		if _, err := s.ExpireStalePendingUploads(ctx, at, limit, at); !errors.Is(err, repository.ErrInvalidMedia) {
			t.Errorf("limit %d: %v", limit, err)
		}
	}
}

func testExpireBatches(t *testing.T, s WriteStore) {
	ctx := context.Background()
	var want []string
	for i := 5; i >= 1; i-- { // created newest first: order must come from the expiry
		id := fmt.Sprintf("vid-batch-%d", i)
		mustCreate(t, s, pendingExpiring(id, "user-carol", Base.Add(time.Duration(i)*time.Minute)))
		want = append([]string{id}, want...)
	}
	var got []string
	for _, n := range []int{2, 2, 1, 0} {
		ids, err := s.ExpireStalePendingUploads(ctx, Base.Add(time.Hour), 2, Base.Add(time.Hour))
		if err != nil || len(ids) != n {
			t.Fatalf("batch: %v %v, want %d", ids, err, n)
		}
		got = append(got, ids...)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("expired %v, want oldest first %v", got, want)
	}
}

func testRecordUploadURL(t *testing.T, s WriteStore) {
	ctx := context.Background()
	mustCreate(t, s, pendingExpiring("vid-renew", "user-alice", Base.Add(15*time.Minute)))
	renewed := Base.Add(5 * time.Hour)
	if err := s.RecordUploadURL(ctx, "vid-renew", renewed); err != nil {
		t.Fatal(err)
	}
	// An older (slower) renewal cannot shorten it.
	if err := s.RecordUploadURL(ctx, "vid-renew", Base.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if m := mustGet(t, s, "vid-renew"); !m.UploadURLExpiresAt.Equal(NormalizeForTest(renewed)) {
		t.Fatalf("expiry = %v, want %v", m.UploadURLExpiresAt, renewed)
	}
	// A cutoff past the original but before the renewed expiry keeps it.
	if ids, _ := s.ExpireStalePendingUploads(ctx, Base.Add(4*time.Hour), 100, Base.Add(4*time.Hour)); slices.Contains(ids, "vid-renew") {
		t.Fatal("renewed upload expired")
	}
	if ids, _ := s.ExpireStalePendingUploads(ctx, renewed.Add(time.Second), 100, renewed); !slices.Contains(ids, "vid-renew") {
		t.Fatal("upload not expired after its renewed URL")
	}
	// Once not pending, renewal is refused.
	if err := s.RecordUploadURL(ctx, "vid-renew", renewed.Add(time.Hour)); !errors.Is(err, repository.ErrStatusConflict) {
		t.Fatalf("renewal of expired upload: %v", err)
	}
	if err := s.RecordUploadURL(ctx, "vid-alice-001", Base); !errors.Is(err, repository.ErrStatusConflict) {
		t.Fatalf("renewal of ready media: %v", err)
	}
	if err := s.RecordUploadURL(ctx, "vid-missing", Base); !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("missing media: %v", err)
	}
	if err := s.RecordUploadURL(ctx, "vid-alice-001", time.Time{}); !errors.Is(err, repository.ErrInvalidMedia) {
		t.Fatalf("zero expiry: %v", err)
	}
}

// NormalizeForTest is repository.NormalizeTime, named for readability.
func NormalizeForTest(t time.Time) time.Time { return repository.NormalizeTime(t) }

func testConcurrentCleaners(t *testing.T, s WriteStore) {
	const n, workers, batch = 20, 6, 3
	for i := range n {
		mustCreate(t, s, pendingExpiring(fmt.Sprintf("vid-cc-%02d", i), "user-carol", Base.Add(time.Duration(i+1)*time.Second)))
	}
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		seen = map[string]int{}
		errs []error
	)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				ids, err := s.ExpireStalePendingUploads(context.Background(), Base.Add(time.Hour), batch, Base.Add(time.Hour))
				mu.Lock()
				for _, id := range ids {
					seen[id]++
				}
				if err != nil {
					errs = append(errs, err)
				}
				mu.Unlock()
				if err != nil || len(ids) == 0 {
					return
				}
			}
		}()
	}
	wg.Wait()
	if len(errs) > 0 || len(seen) != n {
		t.Fatalf("expired %d distinct of %d, errors %v", len(seen), n, errs)
	}
	for id, c := range seen {
		if c != 1 {
			t.Errorf("%s expired %d times", id, c)
		}
	}
}

func testCompletionRacingCleanup(t *testing.T, s WriteStore) {
	for i := range 10 {
		id := fmt.Sprintf("vid-race-%02d", i)
		mustCreate(t, s, pendingExpiring(id, "user-carol", Base.Add(time.Minute)))
		tr := repository.MediaTransition{MediaID: id, From: repository.MediaStatusPendingUpload, To: repository.MediaStatusUploaded, At: Base.Add(time.Hour)}
		withSource(&tr, "uploads/"+id+"/source.mp4", "v1")
		var (
			wg      sync.WaitGroup
			doneErr error
			expired []string
			expErr  error
		)
		wg.Add(2)
		go func() { defer wg.Done(); _, doneErr = s.TransitionMedia(context.Background(), tr) }()
		go func() {
			defer wg.Done()
			expired, expErr = s.ExpireStalePendingUploads(context.Background(), Base.Add(time.Hour), 100, Base.Add(time.Hour))
		}()
		wg.Wait()
		if expErr != nil {
			t.Fatal(expErr)
		}
		m := mustGet(t, s, id)
		switch {
		case doneErr == nil && !slices.Contains(expired, id):
			if m.Status != repository.MediaStatusUploaded || m.SourceVersionID != "v1" {
				t.Fatalf("completion won but stored %+v", m)
			}
		case errors.Is(doneErr, repository.ErrStatusConflict) && slices.Contains(expired, id):
			if m.Status != repository.MediaStatusFailed || m.FailureReason != repository.FailureReasonUploadExpired || m.SourceETag != "" {
				t.Fatalf("cleanup won but stored %+v", m)
			}
		case errors.Is(doneErr, repository.ErrStatusConflict) && !slices.Contains(expired, id):
			// Exactly one of them must take the record.
			t.Fatalf("neither completion nor cleanup took %s: %+v", id, m)
		default:
			t.Fatalf("both won or unexpected: completion %v, expired %v, stored %+v", doneErr, expired, m)
		}
	}
}
