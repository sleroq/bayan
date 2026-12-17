package storage

import (
	"context"
	"database/sql"
	"time"

	"github.com/sleroq/bayan/internal/match"
)

type IndexedMessage struct {
	MessageID int
	IsVideo   bool
	Match     *Detection
}

type Detection struct {
	Kind       match.Kind `json:"kind"`
	MessageID  *int       `json:"messageId"`
	Distance   *int       `json:"distance"`
	DetectedAt time.Time  `json:"detectedAt"`
}

// StatsSnapshot materializes a single SQLite read before any network writes.
func (s *Storage) StatsSnapshot(ctx context.Context, chatID int64) ([]IndexedMessage, error) {
	rows, err := s.db.QueryContext(ctx, `select m.id, m.isVideo, e.kind, e.matchedMessageId, e.distance, e.createdAt
 from messages m left join bayan_events e on e.chatId=m.chatId and e.messageId=m.id
 where m.chatId=? order by m.id`, chatID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var messages []IndexedMessage
	for rows.Next() {
		var msg IndexedMessage
		var kind sql.NullString
		var detected sql.NullTime
		var hit Detection
		if err := rows.Scan(&msg.MessageID, &msg.IsVideo, &kind, &hit.MessageID, &hit.Distance, &detected); err != nil {
			return nil, err
		}
		if kind.Valid {
			hit.Kind = match.Kind(kind.String)
			hit.DetectedAt = detected.Time.UTC()
			msg.Match = &hit
		}
		messages = append(messages, msg)
	}
	return messages, rows.Err()
}
