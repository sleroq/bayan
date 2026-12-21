package storage

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Snapshot once, even across restarts. Separate cursors for pictures and videos
// let each page seek directly into idx_messages_chat_video_id.
func (s *Storage) InitDeletionBackfill(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `create table if not exists deletion_backfill as
		select chatId, isVideo, max(id) as nextId, count(*) as total,
		0 as processed, 0 as removed, 0 as nextAttempt, 0 as failures
		from messages where id > 0 and deleted = 0 group by chatId, isVideo`)
	return err
}

type DeletionProgress struct {
	Total, Processed, Removed int64
}

func (s *Storage) DeletionProgress(ctx context.Context) (DeletionProgress, error) {
	var p DeletionProgress
	err := s.db.QueryRowContext(ctx, `select coalesce(sum(total), 0), coalesce(sum(processed), 0),
		coalesce(sum(removed), 0) from deletion_backfill`).Scan(&p.Total, &p.Processed, &p.Removed)
	return p, err
}

type DeletionBatch struct {
	ChatID   int64
	IDs      []int
	isVideo  bool
	nextID   int
	failures int
}

const deletionBatchSize = 100

// A nil batch means no work is due. Failed chats keep their cursor but do not
// hold up other chats.
func (s *Storage) NextDeletionBatch(ctx context.Context) (*DeletionBatch, error) {
	var b DeletionBatch
	err := s.db.QueryRowContext(ctx, `select chatId, isVideo, nextId, failures from deletion_backfill
		where nextId > 0 and processed < total and nextAttempt <= ? order by nextAttempt, total desc limit 1`, time.Now().Unix()).Scan(
		&b.ChatID, &b.isVideo, &b.nextID, &b.failures)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `select id from messages where chatId=? and isVideo=?
		and id > 0 and id <= ? and deleted = 0 order by id desc limit ?`, b.ChatID, b.isVideo, b.nextID, deletionBatchSize)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		b.IDs = append(b.IDs, id)
	}
	return &b, rows.Err()
}

func (s *Storage) RetryDeletionBatch(ctx context.Context, b *DeletionBatch) error {
	delay := time.Minute << min(b.failures, 10)
	_, err := s.db.ExecContext(ctx, `update deletion_backfill set failures=failures+1, nextAttempt=?
		where chatId=? and isVideo=?`, time.Now().Add(delay).Unix(), b.ChatID, b.isVideo)
	return err
}

func (s *Storage) PauseDeletionBackfill(ctx context.Context, until time.Time) error {
	const query = `update deletion_backfill set nextAttempt = max(nextAttempt, ?) where nextId > 0`
	_, err := s.db.ExecContext(ctx, query, until.Unix()+1)
	return err
}

// Commit the verified deletions and the cursor together, without holding a
// database transaction during the Telegram request.
func (s *Storage) FinishDeletionBatch(ctx context.Context, b *DeletionBatch, gone []int) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var removed int64
	if len(gone) > 0 {
		params, args := messageIDs(gone, b.ChatID)
		query := `update messages set deleted=1 where chatId=? and deleted=0 and id in (` + params + `)`
		result, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return err
		}
		removed, err = result.RowsAffected()
		if err != nil {
			return err
		}
	}

	next := 0
	if len(b.IDs) == deletionBatchSize {
		next = b.IDs[len(b.IDs)-1] - 1
	}
	_, err = tx.ExecContext(ctx, `update deletion_backfill set nextId=?, nextAttempt=?, failures=0,
		processed=case when ?=0 then total else min(total, processed+?) end, removed=removed+?
		where chatId=? and isVideo=?`, next, time.Now().Unix(), next, len(b.IDs), removed, b.ChatID, b.isVideo)
	if err != nil {
		return err
	}
	return tx.Commit()
}
