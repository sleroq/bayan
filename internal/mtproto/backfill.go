package mtproto

import (
	"context"
	"errors"
	"time"

	"github.com/gotd/td/tgerr"
	"github.com/sleroq/bayan/internal/storage"
	"github.com/sleroq/bayan/internal/telemetry"
	"go.uber.org/zap"
)

// Telegram throttled the fourth 100-message lookup in a 30-second window.
// Leave capacity for interactive lookups on the same bot account.
const backfillInterval = 15 * time.Second

func (c *Client) BackfillDeletions(ctx context.Context, store *storage.Storage, tel *telemetry.Telemetry, logger *zap.Logger) {
	if err := store.InitDeletionBackfill(ctx); err != nil {
		tel.IncDeletionError()
		logger.Error("initializing deletion backfill", zap.Error(err))
		return
	}
	delay := backfillInterval
	for ctx.Err() == nil {
		done, err := reportProgress(ctx, store, tel, logger)
		if done {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		if err == nil {
			err = c.backfillBatch(ctx, store)
		}
		if err != nil && ctx.Err() == nil {
			if _, flood := tgerr.AsFloodWait(err); flood {
				delay = min(time.Minute, 2*delay)
			}
			tel.IncDeletionError()
			logger.Warn("deletion backfill deferred", zap.Duration("interval", delay), zap.Error(err))
		}
	}
}

func reportProgress(ctx context.Context, store *storage.Storage, tel *telemetry.Telemetry, logger *zap.Logger) (bool, error) {
	progress, err := store.DeletionProgress(ctx)
	if err != nil {
		return false, err
	}
	tel.SetDeletionBackfill(progress.Total, progress.Processed, progress.Removed)
	if progress.Processed != progress.Total {
		return false, nil
	}
	logger.Info("deletion backfill complete",
		zap.Int64("processed", progress.Processed), zap.Int64("deleted", progress.Removed))
	return true, nil
}

func (c *Client) backfillBatch(ctx context.Context, store *storage.Storage) error {
	c.mu.Lock()
	busy := c.foreground > 0 || time.Since(c.lastForeground) < backfillInterval || time.Now().Before(c.floodUntil)
	c.mu.Unlock()
	if busy {
		return nil
	}
	batch, err := store.NextDeletionBatch(ctx)
	if err != nil || batch == nil {
		return err
	}
	if len(batch.IDs) == 0 {
		return store.FinishDeletionBatch(ctx, batch, nil)
	}

	lookupCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	gone, err := c.checkDeleted(lookupCtx, batch.ChatID, batch.IDs)
	if err == nil {
		return store.FinishDeletionBatch(ctx, batch, gone)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	c.mu.Lock()
	until := c.floodUntil
	c.mu.Unlock()
	if time.Now().Before(until) {
		return errors.Join(err, store.PauseDeletionBackfill(ctx, until))
	}
	return errors.Join(err, store.RetryDeletionBatch(ctx, batch))
}
