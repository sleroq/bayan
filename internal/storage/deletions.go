package storage

import (
	"context"
	"slices"
	"strings"
)

func messageIDs(ids []int, args ...any) (string, []any) {
	for _, id := range ids {
		args = append(args, id)
	}
	return strings.Repeat("?,", len(ids)-1) + "?", args
}

func (s *Storage) MarkDeleted(ctx context.Context, chatID int64, ids []int) error {
	return s.markDeleted(ctx, "chatId = ?", chatID, ids)
}

// Outside channels and supergroups, Telegram assigns message IDs across the
// bot's private chats and basic groups and sends deletions without a peer.
func (s *Storage) MarkNonChannelDeleted(ctx context.Context, ids []int) error {
	return s.markDeleted(ctx, "chatId > ?", -1000000000000, ids)
}

func (s *Storage) markDeleted(ctx context.Context, scope string, chatID int64, ids []int) error {
	for batch := range slices.Chunk(ids, 500) {
		params, args := messageIDs(batch, chatID)
		query := `update messages set deleted = 1 where ` + scope + ` and id in (` + params + `)`
		if _, err := s.db.ExecContext(ctx, query, args...); err != nil {
			return err
		}
	}
	return nil
}

func (s *Storage) DeletedIDs(ctx context.Context, chatID int64, ids []int) (map[int]bool, error) {
	deleted := make(map[int]bool)
	if len(ids) == 0 {
		return deleted, nil
	}
	params, args := messageIDs(ids, chatID)
	query := `select id from messages where chatId = ? and deleted = 1 and id in (` + params + `)`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		deleted[id] = true
	}
	return deleted, rows.Err()
}
