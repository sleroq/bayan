package bayan

import (
	"context"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/sleroq/bayan/internal/match"
	"github.com/sleroq/bayan/internal/storage"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
)

func (b *bayanBot) handleUpdate(ctx context.Context, kind string, fn func(context.Context) error) {
	start := time.Now()
	ctx, span := b.tel.StartSpan(ctx, "telegram.update", attribute.String("update.type", kind))
	defer span.End()
	outcome := "ok"
	if err := fn(ctx); err != nil {
		outcome = "error"
		span.SetStatus(codes.Error, "update failed")
		b.logger.With(b.tel.TraceFields(ctx)...).Error("failed to process update", zap.String("type", kind), zap.Error(err))
	}
	b.tel.IncUpdate(kind, outcome)
	b.tel.ObserveStage("total", time.Since(start))
}

func (b *bayanBot) stage(ctx context.Context, name string) (context.Context, func()) {
	start := time.Now()
	ctx, span := b.tel.StartSpan(ctx, name)
	return ctx, func() {
		span.End()
		b.tel.ObserveStage(name, time.Since(start))
	}
}

func (b *bayanBot) findPictures(ctx context.Context, msg *models.Message, pic match.Picture, mode storage.SearchMode) ([]*storage.SimilarMessage, error) {
	ctx, done := b.stage(ctx, "db_scan")
	defer done()
	hits, stats, err := b.store.FindSimilarPictures(ctx, msg.Chat.ID, pic, msg.ID, mode)
	recordScan(ctx, "picture", stats)
	return hits, err
}

func (b *bayanBot) findVideos(ctx context.Context, msg *models.Message, p, d *storage.VideoHashes, mode storage.SearchMode) ([]*storage.SimilarMessage, error) {
	ctx, done := b.stage(ctx, "db_scan")
	defer done()
	hits, stats, err := b.store.FindSimilarVideos(ctx, msg.Chat.ID, p, d, msg.ID, mode)
	recordScan(ctx, "video", stats)
	return hits, err
}

func recordScan(ctx context.Context, mediaType string, stats storage.ScanStats) {
	trace.SpanFromContext(ctx).SetAttributes(attribute.String("media.type", mediaType),
		attribute.Int("db.rows_scanned", stats.RowsScanned), attribute.Int("db.candidates", stats.Candidates))
}
