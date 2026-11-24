package media

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"time"

	"media-api/internal/config"
	"media-api/internal/objectstore"
	"media-api/internal/repository"
)

// Bounds of one cleanup run.
const (
	// CleanupRunTimeout bounds one run (all its batches).
	CleanupRunTimeout = 30 * time.Second
	// CleanupMaxBatches bounds the batches of one run; the rest waits for
	// the next tick.
	CleanupMaxBatches = 50
)

// PendingUploadCleaner fails pending uploads that were abandoned: those
// whose latest upload URL expired more than the grace period ago. It runs
// in the background on every replica; the repository makes concurrent
// runs safe (each record is expired at most once, and records locked by a
// completion in progress are skipped).
type PendingUploadCleaner struct {
	writer     repository.MediaWriter
	logger     *slog.Logger
	now        func() time.Time
	grace      time.Duration
	interval   time.Duration
	batchSize  int
	runTimeout time.Duration
	maxBatches int
}

// CleanerDeps are PendingUploadCleaner dependencies.
type CleanerDeps struct {
	Writer repository.MediaWriter
	Logger *slog.Logger
	Now    func() time.Time
	// Interval and RunTimeout override the configured interval and
	// CleanupRunTimeout for tests; zero keeps the defaults.
	Interval   time.Duration
	RunTimeout time.Duration
}

// NewPendingUploadCleaner builds the cleaner for a validated configuration
// with uploads enabled.
func NewPendingUploadCleaner(cfg *config.Config, d CleanerDeps) (*PendingUploadCleaner, error) {
	if err := objectstore.CheckUploadConfig(cfg); err != nil {
		return nil, err
	}
	if d.Writer == nil {
		return nil, errors.New("media: cleanup requires a media writer")
	}
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	s := cfg.ObjectStore.S3
	c := &PendingUploadCleaner{
		writer: d.Writer, logger: d.Logger, now: d.Now,
		grace: s.PendingUploadGrace, interval: s.PendingCleanupInterval, batchSize: s.PendingCleanupBatchSize,
		runTimeout: CleanupRunTimeout, maxBatches: CleanupMaxBatches,
	}
	if d.Interval > 0 {
		c.interval = d.Interval
	}
	if d.RunTimeout > 0 {
		c.runTimeout = d.RunTimeout
	}
	return c, nil
}

// Run cleans up periodically until ctx is cancelled. The first run starts
// after a random delay within one interval, so replicas started together
// do not all run at once. It returns when ctx is done; an in-flight run
// is cancelled with it.
func (c *PendingUploadCleaner) Run(ctx context.Context) {
	// #nosec G404 -- start-up jitter only spreads replicas' first runs; it has no security role.
	delay := time.Duration(rand.Int64N(int64(c.interval)))
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		_, _ = c.RunOnce(ctx)
		timer.Reset(c.interval)
	}
}

// RunOnce expires stale pending uploads in batches until a batch comes
// back short, CleanupMaxBatches is reached or the run timeout passes. It
// returns how many records it expired. Errors are logged by category only
// and returned; the next run retries.
func (c *PendingUploadCleaner) RunOnce(ctx context.Context) (int, error) {
	rctx, cancel := context.WithTimeout(ctx, c.runTimeout)
	defer cancel()
	now := c.now()
	cutoff := now.Add(-c.grace)
	total := 0
	for batch := 0; batch < c.maxBatches; batch++ {
		ids, err := c.writer.ExpireStalePendingUploads(rctx, cutoff, c.batchSize, now)
		total += len(ids)
		if err != nil {
			if ctx.Err() == nil { // not a shutdown
				c.logger.ErrorContext(ctx, "stale pending-upload cleanup failed",
					slog.String("operation", "expire_pending"), slog.Int("expired", total),
					slog.String("error_category", errorCategory(err)))
			}
			c.logSummary(ctx, total)
			return total, err
		}
		if len(ids) > 0 {
			c.logger.DebugContext(ctx, "expired stale pending uploads", slog.Any("media_ids", ids))
		}
		if len(ids) < c.batchSize {
			break
		}
	}
	c.logSummary(ctx, total)
	return total, nil
}

func (c *PendingUploadCleaner) logSummary(ctx context.Context, total int) {
	if total > 0 {
		c.logger.InfoContext(ctx, "stale pending uploads expired",
			slog.Int("expired", total), slog.String("failure_reason", repository.FailureReasonUploadExpired))
	}
}
