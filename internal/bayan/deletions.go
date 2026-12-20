package bayan

import (
	"context"
	"slices"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/sleroq/bayan/internal/storage"
)

func (b *bayanBot) liveMatch(ctx context.Context, msg *models.Message, hits []*storage.SimilarMessage) (*storage.SimilarMessage, error) {
	if b.checkDeleted == nil {
		if msg.MediaGroupID != "" {
			return b.albumMatch(msg, hits), nil
		}
		return hits[0], nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for batch := range slices.Chunk(hits, pageSize) {
		deleted, err := b.deletedIDs(ctx, msg.Chat.ID, batch)
		if err != nil {
			return nil, err
		}
		batch = slices.DeleteFunc(batch, func(hit *storage.SimilarMessage) bool { return deleted[hit.Msg.ID] })
		if len(batch) == 0 {
			continue
		}
		if msg.MediaGroupID == "" {
			return batch[0], nil
		}
		if hit := b.albumMatch(msg, batch); hit != nil {
			return hit, nil
		}
	}
	return nil, nil
}

func (b *bayanBot) deletedIDs(ctx context.Context, chatID int64, hits []*storage.SimilarMessage) (map[int]bool, error) {
	ids := make([]int, len(hits))
	for i, hit := range hits {
		ids[i] = hit.Msg.ID
	}
	deleted, err := b.store.DeletedIDs(ctx, chatID, ids)
	if err != nil || b.checkDeleted == nil {
		return deleted, err
	}
	ids = slices.DeleteFunc(ids, func(id int) bool { return deleted[id] })
	if len(ids) == 0 {
		return deleted, nil
	}
	gone, err := b.checkDeleted(ctx, chatID, ids)
	if err != nil {
		return deleted, err
	}
	for _, id := range gone {
		deleted[id] = true
	}
	return deleted, b.store.MarkDeleted(ctx, chatID, gone)
}
