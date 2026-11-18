package memory_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"media-api/internal/repository"
	"media-api/internal/repository/memory"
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
