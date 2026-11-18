package memory

import (
	"time"

	"media-api/internal/repository"
)

// SampleDataset returns deterministic development data:
//
//   - user-alice owns vid-alice-001 (ready) and vid-alice-002 (ready),
//     plus vid-alice-003 (processing).
//   - user-bob owns vid-bob-001 and has been granted vid-alice-002.
//   - user-carol exists but has no media and no grants.
//   - user-dave is disabled and owns vid-dave-001.
//   - vid-bob-001 is additionally granted to alice with an expired grant.
//
// Media IDs map to CloudFront paths /media/{id}/master.m3u8.
func SampleDataset() Dataset {
	created := time.Date(2026, 1, 15, 9, 0, 0, 0, time.UTC)
	return Dataset{
		Users: []repository.User{
			{ID: "user-alice", Email: "alice@example.com", DisplayName: "Alice"},
			{ID: "user-bob", Email: "bob@example.com", DisplayName: "Bob"},
			{ID: "user-carol", Email: "carol@example.com", DisplayName: "Carol"},
			{ID: "user-dave", Email: "dave@example.com", DisplayName: "Dave", Disabled: true},
		},
		Media: []repository.Media{
			{ID: "vid-alice-001", OwnerID: "user-alice", Title: "Product launch keynote", Description: "Internal keynote recording.", DurationSeconds: 1820, Status: repository.MediaStatusReady, ManifestPath: "master.m3u8", CreatedAt: created},
			{ID: "vid-alice-002", OwnerID: "user-alice", Title: "Onboarding walkthrough", Description: "Shared with Bob.", DurationSeconds: 640, Status: repository.MediaStatusReady, ManifestPath: "master.m3u8", CreatedAt: created.Add(24 * time.Hour)},
			{ID: "vid-alice-003", OwnerID: "user-alice", Title: "Quarterly review (processing)", Description: "Still transcoding.", DurationSeconds: 0, Status: repository.MediaStatusProcessing, ManifestPath: "master.m3u8", CreatedAt: created.Add(48 * time.Hour)},
			{ID: "vid-bob-001", OwnerID: "user-bob", Title: "Field report", Description: "Bob's private upload.", DurationSeconds: 300, Status: repository.MediaStatusReady, ManifestPath: "master.m3u8", CreatedAt: created.Add(72 * time.Hour)},
			{ID: "vid-dave-001", OwnerID: "user-dave", Title: "Archived clip", Description: "Owner account disabled.", DurationSeconds: 120, Status: repository.MediaStatusReady, ManifestPath: "master.m3u8", CreatedAt: created.Add(96 * time.Hour)},
		},
		Grants: []repository.Grant{
			{UserID: "user-bob", MediaID: "vid-alice-002"},
			{UserID: "user-alice", MediaID: "vid-bob-001", ExpiresAt: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)},
		},
	}
}
