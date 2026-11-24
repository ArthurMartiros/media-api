package memory_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"media-api/internal/repository"
	"media-api/internal/repository/memory"
	"media-api/internal/repository/repotest"
)

var now = time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)

func TestSampleDatasetIsValid(t *testing.T) {
	if _, err := memory.New(memory.SampleDataset()); err != nil {
		t.Fatal(err)
	}
}

func TestGetters(t *testing.T) {
	s, _ := memory.New(memory.SampleDataset())
	ctx := context.Background()
	if u, err := s.GetUser(ctx, "user-alice"); err != nil || u.DisplayName != "Alice" {
		t.Fatalf("GetUser: %v %v", u, err)
	}
	if _, err := s.GetUser(ctx, "nobody"); !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("GetUser missing: %v", err)
	}
	if _, err := s.GetMedia(ctx, "nope"); !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("GetMedia missing: %v", err)
	}
	if _, err := s.GetGrant(ctx, "user-bob", "vid-alice-002"); err != nil {
		t.Fatalf("GetGrant: %v", err)
	}
	if _, err := s.GetGrant(ctx, "user-carol", "vid-alice-002"); !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("GetGrant missing: %v", err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.GetMedia(cancelled, "vid-alice-001"); err == nil {
		t.Fatal("cancelled context ignored")
	}
	if err := s.Ping(cancelled); err == nil {
		t.Fatal("Ping ignored cancelled context")
	}
}

func TestListAccessibleMediaIDs(t *testing.T) {
	s, _ := memory.New(memory.SampleDataset())
	ctx := context.Background()
	all, err := s.ListAccessibleMediaIDs(ctx, "user-alice", "", 100, now)
	if err != nil {
		t.Fatal(err)
	}
	// Alice owns 3; her grant on vid-bob-001 expired.
	if want := []string{"vid-alice-001", "vid-alice-002", "vid-alice-003"}; !slices.Equal(all, want) {
		t.Fatalf("alice = %v, want %v", all, want)
	}
	bob, _ := s.ListAccessibleMediaIDs(ctx, "user-bob", "", 100, now)
	if want := []string{"vid-alice-002", "vid-bob-001"}; !slices.Equal(bob, want) {
		t.Fatalf("bob = %v", bob)
	}
	page, _ := s.ListAccessibleMediaIDs(ctx, "user-alice", "vid-alice-001", 1, now)
	if !slices.Equal(page, []string{"vid-alice-002"}) {
		t.Fatalf("page = %v", page)
	}
	// Before the grant expired, Alice could see Bob's media.
	before, _ := s.ListAccessibleMediaIDs(ctx, "user-alice", "", 100, time.Date(2026, 1, 20, 0, 0, 0, 0, time.UTC))
	if !slices.Contains(before, "vid-bob-001") {
		t.Fatal("active grant not listed")
	}
	if none, _ := s.ListAccessibleMediaIDs(ctx, "user-carol", "", 10, now); len(none) != 0 {
		t.Fatalf("carol = %v", none)
	}
	if zero, _ := s.ListAccessibleMediaIDs(ctx, "user-alice", "", 0, now); zero != nil {
		t.Fatal("limit 0 returned items")
	}
}

func TestNewRejectsInvalidDatasets(t *testing.T) {
	base := memory.SampleDataset
	cases := map[string]func(*memory.Dataset){
		"empty user id":   func(d *memory.Dataset) { d.Users = append(d.Users, repository.User{}) },
		"duplicate user":  func(d *memory.Dataset) { d.Users = append(d.Users, d.Users[0]) },
		"bad media id":    func(d *memory.Dataset) { d.Media[0].ID = "../x" },
		"bad manifest":    func(d *memory.Dataset) { d.Media[0].ManifestPath = "../../secret" },
		"bad status":      func(d *memory.Dataset) { d.Media[0].Status = "public" },
		"unknown owner":   func(d *memory.Dataset) { d.Media[0].OwnerID = "ghost" },
		"duplicate media": func(d *memory.Dataset) { d.Media = append(d.Media, d.Media[0]) },
		"grant bad user":  func(d *memory.Dataset) { d.Grants[0].UserID = "ghost" },
		"grant bad media": func(d *memory.Dataset) { d.Grants[0].MediaID = "ghost" },
	}
	for name, mutate := range cases {
		ds := base()
		mutate(&ds)
		if _, err := memory.New(ds); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestLoadFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "data.json")
	b, _ := json.Marshal(memory.SampleDataset())
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := memory.LoadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetMedia(context.Background(), "vid-alice-001"); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(dir, "bad.json")
	_ = os.WriteFile(bad, []byte(`{"users":[],"unexpected":true}`), 0o600)
	if _, err := memory.LoadFile(bad); err == nil {
		t.Fatal("unknown field accepted")
	}
	if _, err := memory.LoadFile(filepath.Join(dir, "missing.json")); err == nil {
		t.Fatal("missing file accepted")
	}
}

func TestShippedExampleDatasetIsValid(t *testing.T) {
	if _, err := memory.LoadFile("../../../deployments/data/example-data.json"); err != nil {
		t.Fatalf("deployments/data/example-data.json: %v", err)
	}
}

func TestWriterContract(t *testing.T) {
	repotest.RunWriterContract(t, func(t *testing.T, ds memory.Dataset) repotest.WriteStore {
		s, err := memory.New(ds)
		if err != nil {
			t.Fatal(err)
		}
		return s
	})
}

func TestLegacyDatasetsStayCompatible(t *testing.T) {
	// The shipped example file predates the lifecycle fields.
	s, err := memory.LoadFile(filepath.Join("..", "..", "..", "deployments", "data", "example-data.json"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := s.GetMedia(context.Background(), "vid-demo-001")
	if err != nil || m.Status != repository.MediaStatusReady || !m.PublishedAt.Equal(m.CreatedAt) ||
		m.SourceObjectKey != "" || m.FailureReason != "" {
		t.Fatalf("legacy ready media = %+v %v", m, err)
	}
	sample, _ := memory.New(memory.SampleDataset())
	if m, _ := sample.GetMedia(context.Background(), "vid-alice-003"); !m.PublishedAt.IsZero() {
		t.Fatal("unpublished (processing) media got a publication time")
	}
}

func TestNewRejectsInvalidLifecycleState(t *testing.T) {
	base := func() memory.Dataset {
		return memory.Dataset{Users: []repository.User{{ID: "u"}}}
	}
	cases := map[string]repository.Media{
		"uploaded without key":    {ID: "m", OwnerID: "u", Title: "t", Status: repository.MediaStatusUploaded},
		"failed without reason":   {ID: "m", OwnerID: "u", Title: "t", Status: repository.MediaStatusFailed},
		"reason on ready":         {ID: "m", OwnerID: "u", Title: "t", Status: repository.MediaStatusReady, ManifestPath: "master.m3u8", FailureReason: "x"},
		"published while pending": {ID: "m", OwnerID: "u", Title: "t", Status: repository.MediaStatusPendingUpload, PublishedAt: now},
		"ready without manifest":  {ID: "m", OwnerID: "u", Title: "t", Status: repository.MediaStatusReady},
		"bad source key":          {ID: "m", OwnerID: "u", Title: "t", Status: repository.MediaStatusUploaded, SourceObjectKey: "/abs"},
		"unknown status":          {ID: "m", OwnerID: "u", Title: "t", Status: "deleted", ManifestPath: "master.m3u8"},
		"empty title":             {ID: "m", OwnerID: "u", Status: repository.MediaStatusPendingUpload, UploadContentType: "video/mp4", UploadSizeBytes: 1},
		"pending undeclared":      {ID: "m", OwnerID: "u", Title: "t", Status: repository.MediaStatusPendingUpload},
		"uploaded unverified":     {ID: "m", OwnerID: "u", Title: "t", Status: repository.MediaStatusUploaded, SourceObjectKey: "k/x", UploadContentType: "video/mp4", UploadSizeBytes: 1},
	}
	for name, m := range cases {
		ds := base()
		ds.Media = []repository.Media{m}
		if _, err := memory.New(ds); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	ds := base()
	ds.Media = []repository.Media{
		uploadedMedia("a", "k/x"),
		uploadedMedia("b", "k/x"),
	}
	if _, err := memory.New(ds); err == nil {
		t.Error("duplicate source keys accepted")
	}
	ds.Media[1].SourceObjectKey = "k/y"
	ds.Media = append(ds.Media, repository.Media{ID: "c", OwnerID: "u", Title: "t", Status: repository.MediaStatusPendingUpload,
		UploadContentType: "video/webm", UploadSizeBytes: 10})
	if _, err := memory.New(ds); err != nil {
		t.Errorf("valid lifecycle dataset rejected: %v", err)
	}
}

func uploadedMedia(id, key string) repository.Media {
	return repository.Media{ID: id, OwnerID: "u", Title: "t", Status: repository.MediaStatusUploaded, SourceObjectKey: key,
		UploadContentType: "video/mp4", UploadSizeBytes: 10,
		SourceVersionID: "v-" + id, SourceETag: `"e-` + id + `"`, SourceSizeBytes: 10, SourceContentType: "video/mp4"}
}

// TestDatasetUploadFieldsRoundTrip checks the JSON names of the upload
// fields and that legacy datasets (without them) still load unchanged.
func TestDatasetUploadFieldsRoundTrip(t *testing.T) {
	m := uploadedMedia("a", "uploads/a/source.mp4")
	js, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"uploadContentType":"video/mp4"`, `"uploadSizeBytes":10`, `"sourceVersionId":"v-a"`,
		`"sourceEtag":"\"e-a\""`, `"sourceSizeBytes":10`, `"sourceContentType":"video/mp4"`} {
		if !strings.Contains(string(js), field) {
			t.Errorf("JSON %s lacks %s", js, field)
		}
	}
	legacy, _ := json.Marshal(memory.SampleDataset().Media[0])
	for _, field := range []string{"uploadContentType", "uploadSizeBytes", "sourceVersionId", "sourceEtag", "sourceSizeBytes", "sourceContentType"} {
		if strings.Contains(string(legacy), field) {
			t.Errorf("legacy media serializes empty %s", field)
		}
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "data.json")
	ds := memory.Dataset{Users: []repository.User{{ID: "u"}}, Media: []repository.Media{m}}
	b, _ := json.Marshal(ds)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := memory.LoadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetMedia(context.Background(), "a"); got != m {
		t.Fatalf("round trip = %+v", got)
	}
}
