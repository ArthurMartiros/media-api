package repository_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"media-api/internal/repository"
)

const (
	P  = repository.MediaStatusPendingUpload
	U  = repository.MediaStatusUploaded
	PR = repository.MediaStatusProcessing
	R  = repository.MediaStatusReady
	F  = repository.MediaStatusFailed
	D  = repository.MediaStatusDisabled
)

var at = time.Date(2026, 11, 20, 10, 0, 0, 987654321, time.UTC)

// TestTransitionTable pins the complete lifecycle: every one of the 36
// (from, to) pairs is either listed here as allowed or must be rejected.
func TestTransitionTable(t *testing.T) {
	allowed := map[[2]repository.MediaStatus]bool{
		{P, U}: true, {P, F}: true, {P, D}: true,
		{U, PR}: true, {U, F}: true, {U, D}: true,
		{PR, R}: true, {PR, F}: true, {PR, D}: true,
		{R, D}: true,
		{F, P}: true, {F, D}: true,
		{D, R}: true,
	}
	for _, from := range repository.MediaStatuses {
		for _, to := range repository.MediaStatuses {
			if got := repository.CanTransition(from, to); got != allowed[[2]repository.MediaStatus{from, to}] {
				t.Errorf("CanTransition(%s, %s) = %v", from, to, got)
			}
		}
	}
	if repository.CanTransition("bogus", R) || repository.CanTransition(R, "bogus") {
		t.Error("unknown statuses accepted")
	}
	if len(repository.MediaStatuses) != 6 {
		t.Errorf("statuses = %v", repository.MediaStatuses)
	}
}

func TestTransitionValidate(t *testing.T) {
	ok := func(from, to repository.MediaStatus) repository.MediaTransition {
		return repository.MediaTransition{MediaID: "m1", From: from, To: to, At: at}
	}
	valid := []repository.MediaTransition{
		ok(P, D), ok(U, PR), ok(R, D), ok(F, P), ok(D, R), ok(PR, R),
		func() repository.MediaTransition { tr := ok(P, U); verified(&tr); return tr }(),
		func() repository.MediaTransition {
			tr := ok(P, U)
			verified(&tr)
			tr.SourceVersionID, tr.AllowMissingVersionID = "", true
			return tr
		}(),
		func() repository.MediaTransition { tr := ok(U, F); tr.FailureReason = "bad codec"; return tr }(),
		func() repository.MediaTransition { tr := ok(PR, R); tr.ManifestPath = "hls/master.m3u8"; return tr }(),
	}
	for _, tr := range valid {
		if err := tr.Validate(); err != nil {
			t.Errorf("%s → %s: %v", tr.From, tr.To, err)
		}
	}

	invalid := map[string]func(*repository.MediaTransition){
		"bad media id":         func(tr *repository.MediaTransition) { tr.MediaID = "a/b" },
		"wildcard media id":    func(tr *repository.MediaTransition) { tr.MediaID = "a*" },
		"unknown status":       func(tr *repository.MediaTransition) { tr.To = "deleted" },
		"not allowed":          func(tr *repository.MediaTransition) { tr.To = R },
		"no time":              func(tr *repository.MediaTransition) { tr.At = time.Time{} },
		"uploaded without key": func(tr *repository.MediaTransition) { tr.To = U },
		"uploaded bad key":     func(tr *repository.MediaTransition) { tr.To = U; verified(tr); tr.SourceObjectKey = "../etc" },
		"uploaded key only": func(tr *repository.MediaTransition) {
			tr.To = U
			tr.SourceObjectKey = "uploads/m1/source.mp4"
		},
		"uploaded no version": func(tr *repository.MediaTransition) { tr.To = U; verified(tr); tr.SourceVersionID = "" },
		"uploaded bad version": func(tr *repository.MediaTransition) {
			tr.To = U
			verified(tr)
			tr.SourceVersionID = "v 1"
		},
		"uploaded long version": func(tr *repository.MediaTransition) {
			tr.To = U
			verified(tr)
			tr.SourceVersionID = strings.Repeat("v", 1025)
		},
		"uploaded no etag":            func(tr *repository.MediaTransition) { tr.To = U; verified(tr); tr.SourceETag = "" },
		"uploaded etag control":       func(tr *repository.MediaTransition) { tr.To = U; verified(tr); tr.SourceETag = "\"a\x01\"" },
		"uploaded no size":            func(tr *repository.MediaTransition) { tr.To = U; verified(tr); tr.SourceSizeBytes = 0 },
		"uploaded size too big":       func(tr *repository.MediaTransition) { tr.To = U; verified(tr); tr.SourceSizeBytes = 5<<30 + 1 },
		"uploaded no type":            func(tr *repository.MediaTransition) { tr.To = U; verified(tr); tr.SourceContentType = "" },
		"uploaded bad type":           func(tr *repository.MediaTransition) { tr.To = U; verified(tr); tr.SourceContentType = "Video/MP4" },
		"etag on other":               func(tr *repository.MediaTransition) { tr.SourceETag = "\"e\"" },
		"version on other":            func(tr *repository.MediaTransition) { tr.SourceVersionID = "v1" },
		"size on other":               func(tr *repository.MediaTransition) { tr.SourceSizeBytes = 1 },
		"type on other":               func(tr *repository.MediaTransition) { tr.SourceContentType = "video/mp4" },
		"unversioned opt-in on other": func(tr *repository.MediaTransition) { tr.AllowMissingVersionID = true },
		"key on other transition":     func(tr *repository.MediaTransition) { tr.SourceObjectKey = "uploads/x" },
		"failed without reason":       func(tr *repository.MediaTransition) { tr.To = F },
		"failed blank reason":         func(tr *repository.MediaTransition) { tr.To = F; tr.FailureReason = "  " },
		"failed control chars":        func(tr *repository.MediaTransition) { tr.To = F; tr.FailureReason = "a\x00b" },
		"failed C1 control":           func(tr *repository.MediaTransition) { tr.To = F; tr.FailureReason = "a\u0085b" },
		"failed oversized reason":     func(tr *repository.MediaTransition) { tr.To = F; tr.FailureReason = strings.Repeat("é", 1001) },
		"failed invalid utf8":         func(tr *repository.MediaTransition) { tr.To = F; tr.FailureReason = "\xff" },
		"reason on other":             func(tr *repository.MediaTransition) { tr.FailureReason = "x" },
		"manifest outside publish": func(tr *repository.MediaTransition) {
			tr.From, tr.To, tr.ManifestPath = D, R, "master.m3u8"
		},
		"bad manifest": func(tr *repository.MediaTransition) {
			tr.From, tr.To, tr.ManifestPath = PR, R, "../master.m3u8"
		},
	}
	for name, mutate := range invalid {
		tr := ok(P, D)
		mutate(&tr)
		if err := tr.Validate(); !errors.Is(err, repository.ErrInvalidTransition) {
			t.Errorf("%s: err = %v, want ErrInvalidTransition", name, err)
		}
	}
	reason := ok(P, F)
	reason.FailureReason = strings.Repeat("é", 1000)
	if err := reason.Validate(); err != nil {
		t.Errorf("1000-character reason rejected: %v", err)
	}
}

func pendingMedia() repository.Media {
	return repository.Media{ID: "m1", OwnerID: "u1", Title: "T", Status: P, CreatedAt: at.Add(-time.Hour),
		UploadContentType: "video/mp4", UploadSizeBytes: 4096, UploadURLExpiresAt: at}
}

// verified fills a pending_upload → uploaded transition with metadata that
// matches pendingMedia's declaration.
func verified(tr *repository.MediaTransition) {
	tr.SourceObjectKey = "uploads/m1/source.mp4"
	tr.SourceVersionID = "3HL4kqtJlcpXroDTDmJ+rmSpXd3dIbrHY"
	tr.SourceETag = `"d41d8cd98f00b204e9800998ecf8427e"`
	tr.SourceSizeBytes = 4096
	tr.SourceContentType = "video/mp4"
}

func TestApplyTransition(t *testing.T) {
	m := pendingMedia()

	if _, err := repository.ApplyTransition(m, repository.MediaTransition{MediaID: "m1", From: U, To: PR, At: at}); !errors.Is(err, repository.ErrStatusConflict) {
		t.Fatalf("stale from: %v", err)
	}
	if _, err := repository.ApplyTransition(m, repository.MediaTransition{MediaID: "other", From: P, To: D, At: at}); !errors.Is(err, repository.ErrInvalidTransition) {
		t.Fatalf("mismatched record: %v", err)
	}

	upTr := repository.MediaTransition{MediaID: "m1", From: P, To: U, At: at}
	verified(&upTr)
	upTr.SourceObjectKey = "uploads/m1/a.mp4"
	up, err := repository.ApplyTransition(m, upTr)
	if err != nil || up.Status != U || up.SourceObjectKey != "uploads/m1/a.mp4" || up.SourceVersionID != upTr.SourceVersionID ||
		up.SourceETag != upTr.SourceETag || up.SourceSizeBytes != 4096 || up.SourceContentType != "video/mp4" ||
		up.UploadContentType != "video/mp4" || up.UploadSizeBytes != 4096 {
		t.Fatalf("uploaded: %+v %v", up, err)
	}
	// The verified object must match the declaration exactly.
	for name, mutate := range map[string]func(*repository.MediaTransition){
		"size":         func(tr *repository.MediaTransition) { tr.SourceSizeBytes = 4097 },
		"content type": func(tr *repository.MediaTransition) { tr.SourceContentType = "video/webm" },
	} {
		tr := upTr
		mutate(&tr)
		if _, err := repository.ApplyTransition(m, tr); !errors.Is(err, repository.ErrInvalidTransition) {
			t.Errorf("%s mismatch accepted: %v", name, err)
		}
	}
	undeclared := m
	undeclared.UploadContentType, undeclared.UploadSizeBytes = "", 0
	if _, err := repository.ApplyTransition(undeclared, upTr); !errors.Is(err, repository.ErrInvalidTransition) {
		t.Errorf("upload without declaration accepted: %v", err)
	}
	if m.Status != P || m.SourceObjectKey != "" {
		t.Fatal("ApplyTransition mutated its input")
	}
	proc, _ := repository.ApplyTransition(up, repository.MediaTransition{MediaID: "m1", From: U, To: PR, At: at})
	if _, err := repository.ApplyTransition(proc, repository.MediaTransition{MediaID: "m1", From: PR, To: R, At: at}); !errors.Is(err, repository.ErrInvalidTransition) {
		t.Fatalf("publish without manifest: %v", err)
	}
	ready, err := repository.ApplyTransition(proc, repository.MediaTransition{MediaID: "m1", From: PR, To: R, ManifestPath: "master.m3u8", At: at})
	if err != nil || ready.ManifestPath != "master.m3u8" || !ready.PublishedAt.Equal(repository.NormalizeTime(at)) ||
		ready.PublishedAt.Nanosecond() != 987654000 || ready.SourceObjectKey != "uploads/m1/a.mp4" {
		t.Fatalf("ready: %+v %v", ready, err)
	}
	disabled, _ := repository.ApplyTransition(ready, repository.MediaTransition{MediaID: "m1", From: R, To: D, At: at.Add(time.Hour)})
	again, err := repository.ApplyTransition(disabled, repository.MediaTransition{MediaID: "m1", From: D, To: R, At: at.Add(2 * time.Hour)})
	if err != nil || !again.PublishedAt.Equal(ready.PublishedAt) {
		t.Fatalf("re-enable must keep the first publication time: %+v %v", again, err)
	}

	// Never-published media cannot leave disabled.
	gone, _ := repository.ApplyTransition(m, repository.MediaTransition{MediaID: "m1", From: P, To: D, At: at})
	if _, err := repository.ApplyTransition(gone, repository.MediaTransition{MediaID: "m1", From: D, To: R, At: at}); !errors.Is(err, repository.ErrInvalidTransition) {
		t.Fatalf("re-enable unpublished: %v", err)
	}

	// Failure keeps the source; retry clears it and the reason; disabling a
	// failed item keeps the reason for diagnosis.
	failed, _ := repository.ApplyTransition(up, repository.MediaTransition{MediaID: "m1", From: U, To: F, FailureReason: "bad codec", At: at})
	if failed.FailureReason != "bad codec" || failed.SourceObjectKey == "" {
		t.Fatalf("failed: %+v", failed)
	}
	retry, _ := repository.ApplyTransition(failed, repository.MediaTransition{MediaID: "m1", From: F, To: P, At: at})
	if retry.FailureReason != "" || retry.SourceObjectKey != "" || retry.Status != P || retry.SourceVersionID != "" ||
		retry.SourceETag != "" || retry.SourceSizeBytes != 0 || retry.SourceContentType != "" ||
		retry.UploadContentType != "video/mp4" || retry.UploadSizeBytes != 4096 {
		t.Fatalf("retry: %+v", retry)
	}
	if failed.SourceVersionID == "" || failed.SourceETag == "" {
		t.Fatalf("failure dropped the verified source: %+v", failed)
	}
	dead, err := repository.ApplyTransition(failed, repository.MediaTransition{MediaID: "m1", From: F, To: D, At: at})
	if err != nil || dead.FailureReason != "bad codec" {
		t.Fatalf("disable failed: %+v %v", dead, err)
	}

	// Legacy processing media already has a manifest and may publish as is.
	legacy := repository.Media{ID: "m2", OwnerID: "u1", Title: "T", Status: PR, ManifestPath: "master.m3u8"}
	if r, err := repository.ApplyTransition(legacy, repository.MediaTransition{MediaID: "m2", From: PR, To: R, At: at}); err != nil || r.ManifestPath != "master.m3u8" {
		t.Fatalf("legacy publish: %+v %v", r, err)
	}
}

func TestValidateMedia(t *testing.T) {
	good := []repository.Media{
		pendingMedia(),
		{ID: "m", OwnerID: "u", Title: "t", Status: R, ManifestPath: "master.m3u8", PublishedAt: at},
		{ID: "m", OwnerID: "u", Title: "t", Status: R, ManifestPath: "master.m3u8"}, // legacy: no publication time
		{ID: "m", OwnerID: "u", Title: "t", Status: U, SourceObjectKey: "uploads/m/s.mp4", UploadContentType: "video/mp4", UploadSizeBytes: 9,
			SourceVersionID: "v1", SourceETag: `"e"`, SourceSizeBytes: 9, SourceContentType: "video/mp4"},
		// Unversioned (local) upload.
		{ID: "m", OwnerID: "u", Title: "t", Status: U, SourceObjectKey: "uploads/m/s.mp4", UploadContentType: "video/webm", UploadSizeBytes: 9,
			SourceETag: `"e"`, SourceSizeBytes: 9, SourceContentType: "video/webm"},
		// Processing and ready media keep their declaration and source.
		{ID: "m", OwnerID: "u", Title: "t", Status: R, ManifestPath: "master.m3u8", PublishedAt: at, SourceObjectKey: "uploads/m/s.mp4",
			UploadContentType: "video/mp4", UploadSizeBytes: 9, SourceVersionID: "v1", SourceETag: `"e"`, SourceSizeBytes: 9, SourceContentType: "video/mp4"},
		// Processing media from before 0003 may have a key but no verified metadata.
		{ID: "m", OwnerID: "u", Title: "t", Status: PR, SourceObjectKey: "uploads/m/s.mp4"},
		// A failed upload may keep its declaration without a source.
		{ID: "m", OwnerID: "u", Title: "t", Status: F, FailureReason: "x", UploadContentType: "video/mp4", UploadSizeBytes: 9},
		{ID: "m", OwnerID: "u", Title: "t", Status: F, FailureReason: "x"},
		{ID: "m", OwnerID: "u", Title: "t", Status: D, FailureReason: "x", PublishedAt: at},
		{ID: "m", OwnerID: "u", Title: "t", Status: PR, ManifestPath: "master.m3u8"},
	}
	for i, m := range good {
		if err := repository.ValidateMedia(m); err != nil {
			t.Errorf("good[%d]: %v", i, err)
		}
	}
	bad := map[string]repository.Media{
		"bad id":                 {ID: "a.b", OwnerID: "u", Title: "t", Status: P},
		"no owner":               {ID: "m", Title: "t", Status: P},
		"long owner":             {ID: "m", OwnerID: strings.Repeat("u", 256), Title: "t", Status: P},
		"no title":               {ID: "m", OwnerID: "u", Status: P},
		"long title":             {ID: "m", OwnerID: "u", Title: strings.Repeat("t", 501), Status: P},
		"negative duration":      {ID: "m", OwnerID: "u", Title: "t", Status: P, DurationSeconds: -1},
		"unknown status":         {ID: "m", OwnerID: "u", Title: "t", Status: "deleted"},
		"ready no manifest":      {ID: "m", OwnerID: "u", Title: "t", Status: R},
		"bad manifest":           {ID: "m", OwnerID: "u", Title: "t", Status: P, ManifestPath: "x.mp4"},
		"uploaded no key":        {ID: "m", OwnerID: "u", Title: "t", Status: U},
		"bad key":                {ID: "m", OwnerID: "u", Title: "t", Status: PR, SourceObjectKey: "a//b"},
		"pending no declaration": {ID: "m", OwnerID: "u", Title: "t", Status: P},
		"declared type only":     {ID: "m", OwnerID: "u", Title: "t", Status: PR, ManifestPath: "master.m3u8", UploadContentType: "video/mp4"},
		"declared size only":     {ID: "m", OwnerID: "u", Title: "t", Status: P, UploadSizeBytes: 9},
		"declared bad type":      {ID: "m", OwnerID: "u", Title: "t", Status: P, UploadContentType: "text/html", UploadSizeBytes: 9},
		"declared negative":      {ID: "m", OwnerID: "u", Title: "t", Status: P, UploadContentType: "video/mp4", UploadSizeBytes: -9},
		"declared too large":     {ID: "m", OwnerID: "u", Title: "t", Status: P, UploadContentType: "video/mp4", UploadSizeBytes: 5<<30 + 1},
		"uploaded unverified":    {ID: "m", OwnerID: "u", Title: "t", Status: U, SourceObjectKey: "k/x", UploadContentType: "video/mp4", UploadSizeBytes: 9},
		"verified partial":       {ID: "m", OwnerID: "u", Title: "t", Status: U, SourceObjectKey: "k/x", UploadContentType: "video/mp4", UploadSizeBytes: 9, SourceETag: `"e"`, SourceSizeBytes: 9},
		"version without etag":   {ID: "m", OwnerID: "u", Title: "t", Status: PR, SourceObjectKey: "k/x", SourceVersionID: "v1"},
		"verified without key":   {ID: "m", OwnerID: "u", Title: "t", Status: F, FailureReason: "x", UploadContentType: "video/mp4", UploadSizeBytes: 9, SourceETag: `"e"`, SourceSizeBytes: 9, SourceContentType: "video/mp4"},
		"verified undeclared":    {ID: "m", OwnerID: "u", Title: "t", Status: PR, SourceObjectKey: "k/x", SourceETag: `"e"`, SourceSizeBytes: 9, SourceContentType: "video/mp4"},
		"verified size differs":  {ID: "m", OwnerID: "u", Title: "t", Status: U, SourceObjectKey: "k/x", UploadContentType: "video/mp4", UploadSizeBytes: 9, SourceETag: `"e"`, SourceSizeBytes: 8, SourceContentType: "video/mp4"},
		"verified type differs":  {ID: "m", OwnerID: "u", Title: "t", Status: U, SourceObjectKey: "k/x", UploadContentType: "video/mp4", UploadSizeBytes: 9, SourceETag: `"e"`, SourceSizeBytes: 9, SourceContentType: "video/webm"},
		"etag with space":        {ID: "m", OwnerID: "u", Title: "t", Status: U, SourceObjectKey: "k/x", UploadContentType: "video/mp4", UploadSizeBytes: 9, SourceETag: `"a b"`, SourceSizeBytes: 9, SourceContentType: "video/mp4"},
		"version non-ascii":      {ID: "m", OwnerID: "u", Title: "t", Status: U, SourceObjectKey: "k/x", UploadContentType: "video/mp4", UploadSizeBytes: 9, SourceVersionID: "vé", SourceETag: `"e"`, SourceSizeBytes: 9, SourceContentType: "video/mp4"},
		"failed no reason":       {ID: "m", OwnerID: "u", Title: "t", Status: F},
		"reason on pending":      {ID: "m", OwnerID: "u", Title: "t", Status: P, FailureReason: "x"},
		"published while failed": {ID: "m", OwnerID: "u", Title: "t", Status: F, FailureReason: "x", PublishedAt: at},
	}
	for name, m := range bad {
		if err := repository.ValidateMedia(m); !errors.Is(err, repository.ErrInvalidMedia) {
			t.Errorf("%s: err = %v, want ErrInvalidMedia", name, err)
		}
	}
}

func TestNewPendingMedia(t *testing.T) {
	m := pendingMedia()
	m.CreatedAt = time.Date(2026, 1, 2, 3, 4, 5, 6789, time.FixedZone("X", 7200))
	got, err := repository.NewPendingMedia(m)
	if err != nil || got.CreatedAt.Location() != time.UTC || got.CreatedAt.Nanosecond() != 6000 || !got.CreatedAt.Equal(m.CreatedAt.Truncate(time.Microsecond)) {
		t.Fatalf("got %+v %v", got, err)
	}
	for name, mutate := range map[string]func(*repository.Media){
		"ready":              func(m *repository.Media) { m.Status = R; m.ManifestPath = "master.m3u8" },
		"manifest":           func(m *repository.Media) { m.ManifestPath = "master.m3u8" },
		"key":                func(m *repository.Media) { m.SourceObjectKey = "k" },
		"no declaration":     func(m *repository.Media) { m.UploadContentType, m.UploadSizeBytes = "", 0 },
		"bad declared type":  func(m *repository.Media) { m.UploadContentType = "video/x-matroska" },
		"zero declared size": func(m *repository.Media) { m.UploadSizeBytes = 0 },
		"version":            func(m *repository.Media) { m.SourceVersionID = "v1" },
		"etag":               func(m *repository.Media) { m.SourceETag = `"e"` },
		"source size":        func(m *repository.Media) { m.SourceSizeBytes = 4096 },
		"source type":        func(m *repository.Media) { m.SourceContentType = "video/mp4" },
		"reason":             func(m *repository.Media) { m.FailureReason = "x" },
		"published":          func(m *repository.Media) { m.PublishedAt = at },
		"no time":            func(m *repository.Media) { m.CreatedAt = time.Time{} },
		"bad id":             func(m *repository.Media) { m.ID = "*" },
	} {
		m := pendingMedia()
		mutate(&m)
		if _, err := repository.NewPendingMedia(m); !errors.Is(err, repository.ErrInvalidMedia) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestWithLegacyDefaults(t *testing.T) {
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	r := repository.WithLegacyDefaults(repository.Media{Status: R, CreatedAt: created}, at)
	if !r.PublishedAt.Equal(created) {
		t.Fatalf("ready: %+v", r)
	}
	later := created.Add(time.Hour)
	if r := repository.WithLegacyDefaults(repository.Media{Status: R, CreatedAt: created, PublishedAt: later}, at); !r.PublishedAt.Equal(later) {
		t.Fatal("explicit publication time overwritten")
	}
	for _, s := range []repository.MediaStatus{P, U, PR, F, D} {
		if r := repository.WithLegacyDefaults(repository.Media{Status: s, CreatedAt: created}, at); !r.PublishedAt.IsZero() {
			t.Errorf("%s got a publication time", s)
		}
	}
}

// TestPendingUploadHasNoSource pins that a pending upload carries only its
// declaration: a source key or any single verified field is rejected,
// while the same fields stay valid on every later status.
func TestPendingUploadHasNoSource(t *testing.T) {
	if err := repository.ValidateMedia(pendingMedia()); err != nil {
		t.Fatalf("valid pending upload rejected: %v", err)
	}
	cases := map[string]func(*repository.Media){
		"source key":          func(m *repository.Media) { m.SourceObjectKey = "uploads/m1/source.mp4" },
		"version id":          func(m *repository.Media) { m.SourceVersionID = "v1" },
		"etag":                func(m *repository.Media) { m.SourceETag = `"e"` },
		"source size":         func(m *repository.Media) { m.SourceSizeBytes = 4096 },
		"source content type": func(m *repository.Media) { m.SourceContentType = "video/mp4" },
		// Complete and matching verified metadata is still not allowed.
		"complete verified source": func(m *repository.Media) {
			m.SourceObjectKey, m.SourceVersionID, m.SourceETag = "uploads/m1/source.mp4", "v1", `"e"`
			m.SourceSizeBytes, m.SourceContentType = 4096, "video/mp4"
		},
	}
	for name, mutate := range cases {
		m := pendingMedia()
		mutate(&m)
		err := repository.ValidateMedia(m)
		if !errors.Is(err, repository.ErrInvalidMedia) || !strings.Contains(err.Error(), "pending uploads must not have a source") {
			t.Errorf("%s: err = %v", name, err)
		}
	}

	// The same complete source remains valid after pending.
	src := func(status repository.MediaStatus) repository.Media {
		m := pendingMedia()
		m.Status = status
		m.SourceObjectKey, m.SourceVersionID, m.SourceETag = "uploads/m1/source.mp4", "v1", `"e"`
		m.SourceSizeBytes, m.SourceContentType = 4096, "video/mp4"
		switch status {
		case F:
			m.FailureReason = "x"
		case R:
			m.ManifestPath, m.PublishedAt = "master.m3u8", at
		case D:
			m.FailureReason = "x"
		}
		return m
	}
	for _, status := range []repository.MediaStatus{U, PR, R, F, D} {
		if err := repository.ValidateMedia(src(status)); err != nil {
			t.Errorf("%s with a verified source rejected: %v", status, err)
		}
	}
	// Processing media from before the upload workflow may hold a key only.
	legacy := repository.Media{ID: "m", OwnerID: "u", Title: "t", Status: PR, SourceObjectKey: "uploads/m/source.mp4"}
	if err := repository.ValidateMedia(legacy); err != nil {
		t.Errorf("legacy processing media rejected: %v", err)
	}
}

// TestPendingUploadURLExpiry pins the URL-expiry rules: required while
// pending, only for declared uploads, after creation, and defaulted
// conservatively for legacy records.
func TestPendingUploadURLExpiry(t *testing.T) {
	missing := pendingMedia()
	missing.UploadURLExpiresAt = time.Time{}
	if err := repository.ValidateMedia(missing); !errors.Is(err, repository.ErrInvalidMedia) {
		t.Errorf("pending without URL expiry: %v", err)
	}
	early := pendingMedia()
	early.UploadURLExpiresAt = early.CreatedAt
	if err := repository.ValidateMedia(early); !errors.Is(err, repository.ErrInvalidMedia) {
		t.Errorf("URL expiry not after creation: %v", err)
	}
	undeclared := repository.Media{ID: "m", OwnerID: "u", Title: "t", Status: PR, ManifestPath: "master.m3u8", CreatedAt: at, UploadURLExpiresAt: at.Add(time.Hour)}
	if err := repository.ValidateMedia(undeclared); !errors.Is(err, repository.ErrInvalidMedia) {
		t.Errorf("URL expiry without declaration: %v", err)
	}
	// Kept after the media leaves pending.
	failed := pendingMedia()
	failed.Status, failed.FailureReason = F, repository.FailureReasonUploadExpired
	if err := repository.ValidateMedia(failed); err != nil {
		t.Errorf("failed upload keeping its URL expiry: %v", err)
	}
	if _, err := repository.NewPendingMedia(missing); !errors.Is(err, repository.ErrInvalidMedia) {
		t.Errorf("creation without URL expiry: %v", err)
	}
	// Legacy pending records: now + the longest possible URL lifetime, never
	// derived from created_at.
	legacy := repository.Media{Status: P, CreatedAt: at.Add(-30 * 24 * time.Hour)}
	if got := repository.WithLegacyDefaults(legacy, at).UploadURLExpiresAt; !got.Equal(at.Add(repository.LegacyUploadURLLifetime)) {
		t.Errorf("legacy default = %v", got)
	}
	kept := pendingMedia()
	if got := repository.WithLegacyDefaults(kept, at.Add(time.Hour)).UploadURLExpiresAt; !got.Equal(kept.UploadURLExpiresAt) {
		t.Errorf("recorded expiry overwritten: %v", got)
	}
}
