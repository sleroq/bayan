package mtproto

import (
	"context"
	"errors"
	"time"

	"github.com/sleroq/bayan/internal/storage"
	"github.com/sleroq/bayan/internal/telemetry"
	"go.uber.org/zap"
)

func (c *Client) BackfillDeletions(ctx context.Context, store *storage.Storage, tel *telemetry.Telemetry, logger *zap.Logger) {
	if err := store.InitDeletionBackfill(ctx); err != nil {
		tel.IncDeletionError()
		logger.Error("initializing deletion backfill", zap.Error(err))
		return
	}
	for ctx.Err() == nil {
		progress, err := store.DeletionProgress(ctx)
		if err == nil {
			tel.SetDeletionBackfill(progress.Total, progress.Processed, progress.Removed)
			if progress.Processed == progress.Total {
				logger.Info("deletion backfill complete",
					zap.Int64("processed", progress.Processed), zap.Int64("deleted", progress.Removed))
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
		if err == nil {
			err = c.backfillBatch(ctx, store)
		}
		if err != nil && ctx.Err() == nil {
			tel.IncDeletionError()
			logger.Warn("deletion backfill deferred", zap.Error(err))
		}
	}
}

func (c *Client) backfillBatch(ctx context.Context, store *storage.Storage) error {
	c.mu.Lock()
	busy := c.foreground.Load() > 0 || time.Now().Before(c.floodUntil)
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
