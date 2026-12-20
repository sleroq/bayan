package storage

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"math"
	"math/bits"
	"net/url"
	"path/filepath"
	"slices"
	"sort"
	"time"

	"github.com/corona10/goimagehash"
	"github.com/go-telegram/bot/models"
	_ "github.com/mattn/go-sqlite3"
	"github.com/sleroq/bayan/internal/match"
)

type Storage struct {
	db *sql.DB
}

type MessagePicture struct {
	ID       int
	UserID   int
	ChatID   int
	SentDate time.Time
	match.Picture
}

type VideoHashes struct {
	FrameA *goimagehash.ImageHash
	FrameB *goimagehash.ImageHash
	FrameC *goimagehash.ImageHash
	FrameD *goimagehash.ImageHash
}

// Dump method writes a binary serialization into w io.Writer.
func (h *VideoHashes) Dump(w io.Writer) error {
	type H struct {
		Hash uint64
		Kind goimagehash.Kind
	}
	type D struct {
		FrameA H
		FrameB H
		FrameC H
		FrameD H
	}
	enc := gob.NewEncoder(w)
	err := enc.Encode(D{
		FrameA: H{Hash: h.FrameA.GetHash(), Kind: h.FrameA.GetKind()},
		FrameB: H{Hash: h.FrameB.GetHash(), Kind: h.FrameB.GetKind()},
		FrameC: H{Hash: h.FrameC.GetHash(), Kind: h.FrameC.GetKind()},
		FrameD: H{Hash: h.FrameD.GetHash(), Kind: h.FrameD.GetKind()},
	})
	if err != nil {
		return err
	}
	return nil
}

// LoadVideoHashes method loads a VideoHashes from io.Reader.
func LoadVideoHashes(b io.Reader) (*VideoHashes, error) {
	type H struct {
		Hash uint64
		Kind goimagehash.Kind
	}
	type D struct {
		FrameA H
		FrameB H
		FrameC H
		FrameD H
	}

	var d D
	dec := gob.NewDecoder(b)
	err := dec.Decode(&d)
	if err != nil {
		return nil, err
	}

	return &VideoHashes{
		FrameA: goimagehash.NewImageHash(d.FrameA.Hash, d.FrameA.Kind),
		FrameB: goimagehash.NewImageHash(d.FrameB.Hash, d.FrameB.Kind),
		FrameC: goimagehash.NewImageHash(d.FrameC.Hash, d.FrameC.Kind),
		FrameD: goimagehash.NewImageHash(d.FrameD.Hash, d.FrameD.Kind),
	}, nil
}

type Message struct {
	ID       int
	UserID   int
	ChatID   int
	SentDate time.Time
}

type MessageVideo struct {
	Msg     Message
	PHashes VideoHashes
	DHashes VideoHashes
}

type SimilarMessage struct {
	Msg *Message
	match.Result
}

type storedMessage struct {
	Message
	isVideo bool
	pHash   []byte
	picture match.Picture
}

func New(path string) (*Storage, error) {
	dsn := path
	if path != ":memory:" {
		abs, err := filepath.Abs(path)
		if err != nil {
			return nil, fmt.Errorf("resolving database path: %w", err)
		}
		dsn = (&url.URL{Scheme: "file", Path: filepath.ToSlash(abs)}).String()
	}
	// The driver applies these settings on every connection in the pool.
	db, err := sql.Open("sqlite3", dsn+"?_journal_mode=WAL&_busy_timeout=5000&_synchronous=NORMAL&_foreign_keys=ON")
	if err != nil {
		return nil, fmt.Errorf("opening sqlite database: %w", err)
	}
	if path == ":memory:" {
		// Each connection would otherwise have its own empty database.
		db.SetMaxOpenConns(1)
	}
	if err := initSchema(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Storage{db}, nil
}

func (s *Storage) Close() error {
	return s.db.Close()
}

func (s *Storage) Ping(ctx context.Context) error {
	return s.db.PingContext(ctx)
}

func initSchema(db *sql.DB) error {
	_, err := db.Exec(`
		create table if not exists messages (
			id integer not null,
			userId integer not null,
			chatId integer not null,
			sentDate timestamp not null,
			isVideo integer not null,
			pHash blob not null,
			dHash blob not null,
			primary key (id, chatId)
		);
	`)
	if err != nil {
		return fmt.Errorf("creating messages table: %w", err)
	}

	_, err = db.Exec(`
		create table if not exists bayan_events (
			chatId integer not null,
			messageId integer not null,
			userId integer not null,
			matchedMessageId integer,
			distance integer,
			createdAt timestamp not null,
			primary key (chatId, messageId)
		);
	`)
	if err != nil {
		return fmt.Errorf("creating bayan_events table: %w", err)
	}

	_, err = db.Exec(`
		create index if not exists idx_bayan_events_chat_user on bayan_events (chatId, userId);
	`)
	if err != nil {
		return fmt.Errorf("creating bayan_events chat user index: %w", err)
	}

	_, err = db.Exec(`
		create index if not exists idx_bayan_events_chat_created_at on bayan_events (chatId, createdAt);
	`)
	if err != nil {
		return fmt.Errorf("creating bayan_events chat createdAt index: %w", err)
	}

	if err := ensureMessageColumns(db); err != nil {
		return fmt.Errorf("migrating message columns: %w", err)
	}
	_, err = db.Exec(`
		create index if not exists idx_messages_chat_video_id on messages (chatId, isVideo, id desc, pHashInt, dHashInt);
		create index if not exists idx_messages_chat_sent on messages (chatId, sentDate, userId, id);
	`)
	if err != nil {
		return fmt.Errorf("creating message indexes: %w", err)
	}
	if err := ensureEventKind(db); err != nil {
		return fmt.Errorf("migrating bayan events: %w", err)
	}
	return nil
}

func ensureMessageColumns(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	for _, col := range []struct{ name, kind string }{
		{"pHashInt", "integer"}, {"dHashInt", "integer"}, {"detail", "blob"},
		{"deleted", "integer not null default 0"},
	} {
		var found bool
		err := tx.QueryRow("select exists(select 1 from pragma_table_info('messages') where name=?)", col.name).Scan(&found)
		if err != nil {
			return err
		}
		if found {
			continue
		}
		if _, err := tx.Exec("alter table messages add column " + col.name + " " + col.kind); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return backfillPictureHashes(db)
}

const backfillBatchSize = 1000

type pictureHashUpdate struct {
	rowID, pHash, dHash int64
	detail              []byte
}

func backfillPictureHashes(db *sql.DB) error {
	var after int64
	for {
		batch, err := readPictureBatch(db, after)
		if err != nil || len(batch) == 0 {
			return err
		}
		if err := updatePictureBatch(db, batch); err != nil {
			return err
		}
		if len(batch) < backfillBatchSize {
			return nil
		}
		after = batch[len(batch)-1].rowID
	}
}

func readPictureBatch(db *sql.DB, after int64) ([]pictureHashUpdate, error) {
	rows, err := db.Query(`select rowid, pHash, dHash from messages
		where isVideo = 0 and (pHashInt is null or dHashInt is null)
		and rowid > ? order by rowid limit ?`, after, backfillBatchSize)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var batch []pictureHashUpdate
	for rows.Next() {
		var rowID int64
		var pHash, dHash []byte
		if err := rows.Scan(&rowID, &pHash, &dHash); err != nil {
			return nil, err
		}
		pic, err := loadPicture(pHash, dHash)
		if err != nil {
			return nil, fmt.Errorf("loading picture row %d: %w", rowID, err)
		}
		if pic.PHash.GetKind() != goimagehash.PHash || pic.DHash.GetKind() != goimagehash.DHash {
			return nil, fmt.Errorf("picture row %d: expected PHash and DHash, got kinds %v and %v",
				rowID, pic.PHash.GetKind(), pic.DHash.GetKind())
		}
		detail, err := encodePictureDetail(pic)
		if err != nil {
			return nil, err
		}
		batch = append(batch, pictureHashUpdate{rowID, int64(pic.PHash.GetHash()), int64(pic.DHash.GetHash()), detail})
	}
	return batch, rows.Err()
}

func updatePictureBatch(db *sql.DB, batch []pictureHashUpdate) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	update, err := tx.Prepare(`update messages set pHashInt = ?, dHashInt = ?, detail = coalesce(detail, ?)
		where rowid = ?`)
	if err != nil {
		return err
	}
	defer func() { _ = update.Close() }()

	for _, row := range batch {
		if _, err := update.Exec(row.pHash, row.dHash, row.detail, row.rowID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func ensureEventKind(db *sql.DB) error {
	var found bool
	err := db.QueryRow("select exists(select 1 from pragma_table_info('bayan_events') where name='kind')").Scan(&found)
	if err != nil || found {
		return err
	}
	// Every event written before the migration was a duplicate notification.
	_, err = db.Exec(`alter table bayan_events add column kind text not null
 default 'duplicate' check(kind in ('duplicate','related'))`)
	return err
}

const insertEvent = `insert into bayan_events (chatId,messageId,userId,matchedMessageId,distance,createdAt,kind)
 values (?,?,?,?,?,?,?) on conflict(chatId,messageId) do nothing`

func (s *Storage) SaveBayanEvent(msg *models.Message, hit *SimilarMessage) error {
	_, err := s.db.Exec(insertEvent, msg.Chat.ID, msg.ID, senderID(msg), hit.Msg.ID, hit.Distance, time.Now(), hit.Kind)
	if err != nil {
		return fmt.Errorf("saving bayan event: %w", err)
	}
	return nil
}

func senderID(msg *models.Message) int64 {
	if msg.SenderChat != nil {
		return msg.SenderChat.ID
	}
	if msg.From != nil {
		return msg.From.ID
	}
	return 0
}

// BackfillBayanEvents recreates duplicate and related detections from stored hashes.
// It returns the number of events inserted; existing events are left unchanged.
func (s *Storage) BackfillBayanEvents() (int, error) {
	messages, err := s.loadBackfillMessages()
	if err != nil {
		return 0, err
	}

	tx, err := s.db.Begin()
	if err != nil {
		return 0, fmt.Errorf("starting bayan event backfill: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	insert, err := tx.Prepare(insertEvent)
	if err != nil {
		return 0, fmt.Errorf("preparing bayan event backfill insert: %w", err)
	}
	defer func() { _ = insert.Close() }()

	inserted, err := insertBackfillEvents(insert, messages)
	if err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("committing bayan event backfill: %w", err)
	}

	return inserted, nil
}

// Avoid copying the legacy gob blobs out of SQLite for migrated pictures.
const selectStoredMessages = `select id, userId, chatId, sentDate, isVideo, pHashInt, dHashInt, detail,
	case when isVideo = 1 or pHashInt is null or dHashInt is null then pHash end,
	case when pHashInt is null or dHashInt is null then dHash end
	from messages `

func (s *Storage) loadBackfillMessages() ([]storedMessage, error) {
	rows, err := s.db.Query(selectStoredMessages + `order by chatId asc, id asc`)
	if err != nil {
		return nil, fmt.Errorf("querying messages for bayan event backfill: %w", err)
	}

	var messages []storedMessage
	for rows.Next() {
		msg, err := scanStoredMessage(rows)
		if err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scanning message for bayan event backfill: %w", err)
		}
		messages = append(messages, msg)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("iterating messages for bayan event backfill: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("closing messages for bayan event backfill: %w", err)
	}

	return messages, nil
}

func storedMatch(current, candidate storedMessage) (match.Result, error) {
	if !current.isVideo {
		score, err := match.Compare(current.picture, candidate.picture)
		if err != nil {
			return match.Result{}, err
		}
		return score.Automatic(), nil
	}
	a, err := LoadVideoHashes(bytes.NewReader(current.pHash))
	if err != nil {
		return match.Result{}, err
	}
	b, err := LoadVideoHashes(bytes.NewReader(candidate.pHash))
	if err != nil {
		return match.Result{}, err
	}
	distance, err := averageVideoHashDistance(a, b)
	if err != nil {
		return match.Result{}, err
	}
	return match.Video(distance), nil
}

func bestPrevious(current storedMessage, history []storedMessage) (storedMessage, match.Result, error) {
	var best storedMessage
	var result match.Result
	for _, candidate := range slices.Backward(history) {
		if candidate.isVideo != current.isVideo {
			continue
		}
		hit, err := storedMatch(current, candidate)
		if err != nil {
			return best, result, fmt.Errorf("comparing messages for event backfill: %w", err)
		}
		if hit.PreferredTo(result) {
			best, result = candidate, hit
		}
		if exactDuplicate(result) {
			break
		}
	}
	return best, result, nil
}

func insertBackfillEvents(insert *sql.Stmt, messages []storedMessage) (int, error) {
	previous := make(map[int][]storedMessage)
	inserted := 0
	for _, current := range messages {
		best, hit, err := bestPrevious(current, previous[current.ChatID])
		if err != nil {
			return 0, err
		}
		previous[current.ChatID] = append(previous[current.ChatID], current)
		if hit.Kind == "" {
			continue
		}

		result, err := insert.Exec(current.ChatID, current.ID, current.UserID,
			best.ID, hit.Distance, current.SentDate, hit.Kind)
		if err != nil {
			return 0, fmt.Errorf("inserting bayan event backfill: %w", err)
		}
		count, err := result.RowsAffected()
		if err != nil {
			return 0, err
		}
		inserted += int(count)
	}
	return inserted, nil
}

func averageVideoHashDistance(a, b *VideoHashes) (int, error) {
	distanceA, err := a.FrameA.Distance(b.FrameA)
	if err != nil {
		return 0, err
	}
	distanceB, err := a.FrameB.Distance(b.FrameB)
	if err != nil {
		return 0, err
	}
	distanceC, err := a.FrameC.Distance(b.FrameC)
	if err != nil {
		return 0, err
	}
	distanceD, err := a.FrameD.Distance(b.FrameD)
	if err != nil {
		return 0, err
	}

	return (distanceA + distanceB + distanceC + distanceD) / 4, nil
}

// Gob ignores unknown fields. Legacy readers still see a goimagehash dHash;
// old rows decode with nil BandsV1 and use the two global hashes only.
type pictureDetail struct {
	Hash    uint64
	Kind    goimagehash.Kind
	BandsV1 []byte
}

const pictureDetailVersion = 1

func encodePictureDetail(pic match.Picture) ([]byte, error) {
	if pic.TextLen == 0 && len(pic.Bands) == 0 && len(pic.Keypoints) == 0 && len(pic.TextHash) == 0 {
		return nil, nil
	}

	if max(len(pic.Bands), len(pic.Keypoints), len(pic.TextHash)) > math.MaxUint16 {
		return nil, fmt.Errorf("picture detail field exceeds %d bytes", math.MaxUint16)
	}
	data := make([]byte, 1, 9+len(pic.Bands)+len(pic.Keypoints)+len(pic.TextHash))
	data[0] = pictureDetailVersion
	data = binary.LittleEndian.AppendUint16(data, pic.TextLen)
	for _, field := range [][]byte{pic.Bands, pic.Keypoints, pic.TextHash} {
		data = binary.LittleEndian.AppendUint16(data, uint16(len(field)))
		data = append(data, field...)
	}
	return data, nil
}

func decodePictureDetail(data []byte, pic *match.Picture) error {
	if len(data) < 3 {
		return io.ErrUnexpectedEOF
	}
	if data[0] != pictureDetailVersion {
		return fmt.Errorf("unknown picture detail version %d", data[0])
	}
	pic.TextLen = binary.LittleEndian.Uint16(data[1:])
	data = data[3:]
	for _, field := range []*[]byte{&pic.Bands, &pic.Keypoints, &pic.TextHash} {
		if len(data) < 2 {
			return io.ErrUnexpectedEOF
		}
		n := int(binary.LittleEndian.Uint16(data))
		data = data[2:]
		if n > len(data) {
			return io.ErrUnexpectedEOF
		}
		if n > 0 {
			*field = data[:n:n]
			data = data[n:]
		}
	}
	if len(data) != 0 {
		return fmt.Errorf("unexpected trailing picture detail: %d bytes", len(data))
	}
	return nil
}

func (s *Storage) SaveMessagePicture(msg *models.Message, pic match.Picture) error {
	detail, err := encodePictureDetail(pic)
	if err != nil {
		return err
	}

	var pHashDump bytes.Buffer
	err = pic.PHash.Dump(&pHashDump)
	if err != nil {
		return fmt.Errorf("dumping pHash: %w", err)
	}

	var dHashDump bytes.Buffer
	err = gob.NewEncoder(&dHashDump).Encode(pictureDetail{pic.DHash.GetHash(), pic.DHash.GetKind(), pic.Bands})
	if err != nil {
		return fmt.Errorf("dumping dHash: %w", err)
	}

	_, err = s.db.Exec(`
		insert or ignore into messages (
			id,
			userId,
			chatId,
			sentDate,
			isVideo,
			pHash,
			dHash,
			pHashInt,
			dHashInt,
			detail
		) values (
			:id,
			:userId,
			:chatId,
			:sentDate,
			0,
			:pHash,
			:dHash,
			:pHashInt,
			:dHashInt,
			:detail
		);`,
		sql.Named("id", msg.ID),
		sql.Named("userId", senderID(msg)),
		sql.Named("chatId", msg.Chat.ID),
		sql.Named("sentDate", msg.Date),
		sql.Named("pHash", pHashDump.Bytes()),
		sql.Named("dHash", dHashDump.Bytes()),
		sql.Named("pHashInt", int64(pic.PHash.GetHash())),
		sql.Named("dHashInt", int64(pic.DHash.GetHash())),
		sql.Named("detail", detail),
	)
	if err != nil {
		return fmt.Errorf("saving message to database: %w", err)
	}

	return nil
}

type SearchMode int

const (
	BestAutomatic SearchMode = iota
	AllAutomatic             // Keep ranked alternatives for albums and existence checks.
	AllSimilar
)

func (mode SearchMode) skip(id, currentID int) bool {
	return id == currentID || (mode != AllSimilar && id > currentID)
}

type ScanStats struct {
	RowsScanned int // Rows visited, including skipped message IDs.
	Candidates  int // Pictures selected for verification or videos scored.
}

func (s *Storage) GetMessagePicture(ctx context.Context, chatID int64, msgID int) (match.Picture, bool, error) {
	row := s.db.QueryRowContext(ctx, selectStoredMessages+`where chatId = ? and id = ? and isVideo = 0`, chatID, msgID)
	msg, err := scanStoredMessage(row)
	if errors.Is(err, sql.ErrNoRows) {
		return match.Picture{}, false, nil
	}
	if err != nil {
		return match.Picture{}, false, fmt.Errorf("loading picture %d: %w", msgID, err)
	}
	return msg.picture, true, nil
}

func (mode SearchMode) pictureCandidate(queryP, queryD uint64, p, d sql.NullInt64) bool {
	if !p.Valid || !d.Valid {
		return true // Legacy rows need the gob fallback.
	}
	if bits.OnesCount64(queryD^uint64(d.Int64)) >= 15 {
		return false
	}
	// For /compare, keypoints can confirm a match even at high perceptual distances.
	return mode == AllSimilar || bits.OnesCount64(queryP^uint64(p.Int64)) < 10
}

const selectPictureHashes = `select id, pHashInt, dHashInt from messages
	where chatId = ? and isVideo = 0 order by id desc`

func (s *Storage) pictureCandidates(ctx context.Context, chatID int64, pic match.Picture, currentID int, mode SearchMode) ([]int, ScanStats, error) {
	var stats ScanStats
	if err := ctx.Err(); err != nil {
		return nil, stats, err
	}
	// With a cancellable context go-sqlite3 starts a goroutine per Next.
	// Poll cancellation ourselves on full-chat picture and video scans.
	rows, err := s.db.Query(selectPictureHashes, chatID)
	if err != nil {
		return nil, stats, err
	}
	defer func() { _ = rows.Close() }()

	queryP, queryD := pic.PHash.GetHash(), pic.DHash.GetHash()
	var ids []int
	var id int
	var p, d sql.NullInt64
	for rows.Next() {
		if err := rows.Scan(&id, &p, &d); err != nil {
			return nil, stats, err
		}
		stats.RowsScanned++
		if stats.RowsScanned%4096 == 0 && ctx.Err() != nil {
			return nil, stats, ctx.Err()
		}
		if !mode.skip(id, currentID) && mode.pictureCandidate(queryP, queryD, p, d) {
			ids = append(ids, id)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, stats, err
	}
	stats.Candidates = len(ids)
	return ids, stats, rows.Err()
}

func (s *Storage) FindSimilarPictures(ctx context.Context, chatID int64, pic match.Picture, currentID int, mode SearchMode) ([]*SimilarMessage, ScanStats, error) {
	ids, stats, err := s.pictureCandidates(ctx, chatID, pic, currentID, mode)
	if err != nil {
		return nil, stats, fmt.Errorf("scanning picture hashes: %w", err)
	}
	if len(ids) == 0 {
		return nil, stats, nil
	}
	filter := func(msg *MessagePicture) (match.Result, error) {
		score, err := match.Compare(pic, msg.Picture)
		if err != nil {
			return match.Result{}, err
		}
		if mode == AllSimilar {
			return score.Comparison(), nil
		}
		return score.Automatic(), nil
	}

	var hits []*SimilarMessage
	for chunk := range slices.Chunk(ids, 500) {
		batch, err := s.matchPictureBatch(ctx, chatID, chunk, mode, filter)
		if err != nil {
			return nil, stats, err
		}
		hits = append(hits, batch...)
		if mode == BestAutomatic && len(batch) > 0 && exactDuplicate(batch[len(batch)-1].Result) {
			break
		}
	}
	return closest(hits, mode), stats, nil
}

func (s *Storage) matchPictureBatch(ctx context.Context, chatID int64, ids []int, mode SearchMode,
	filter func(*MessagePicture) (match.Result, error)) ([]*SimilarMessage, error) {
	params, args := messageIDs(ids, chatID, mode == AllSimilar)
	rows, err := s.db.QueryContext(ctx, selectStoredMessages+`where chatId = ? and isVideo = 0 and (? or deleted = 0)
		and id in (`+params+`) order by id desc`, args...)
	if err != nil {
		return nil, fmt.Errorf("querying picture candidates: %w", err)
	}
	return scanPictureRows(rows, mode, filter)
}

func exactDuplicate(hit match.Result) bool {
	return hit.Kind == match.Duplicate && hit.Distance == 0
}

func (s *Storage) FindMsgPictureFilter(chatID int64, mode SearchMode, filter func(msg *MessagePicture) (match.Result, error)) ([]*SimilarMessage, error) {
	rows, err := s.db.Query(selectStoredMessages+`
		where chatId = ? and isVideo = 0 and (? or deleted = 0)
		order by id desc;
	`, chatID, mode == AllSimilar)
	if err != nil {
		return nil, fmt.Errorf("querying messages: %w", err)
	}
	hits, err := scanPictureRows(rows, mode, filter)
	if err != nil {
		return nil, err
	}
	return closest(hits, mode), nil
}

func scanPictureRows(rows *sql.Rows, mode SearchMode, filter func(msg *MessagePicture) (match.Result, error)) (messages []*SimilarMessage, err error) {
	defer func() {
		if closeErr := rows.Close(); err == nil && closeErr != nil {
			err = fmt.Errorf("closing picture rows: %w", closeErr)
		}
	}()

	for rows.Next() {
		msg, err := scanPictureRow(rows)
		if err != nil {
			return nil, err
		}

		hit, err := filter(msg)
		if err != nil {
			return nil, fmt.Errorf("filtering message: %w", err)
		}

		if hit.Kind != "" {
			messages = append(messages, pictureSimilarMessage(*msg, hit))
		}
		if mode == BestAutomatic && exactDuplicate(hit) {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating picture rows: %w", err)
	}

	return messages, nil
}

func closest(messages []*SimilarMessage, mode SearchMode) []*SimilarMessage {
	if mode == BestAutomatic && len(messages) > 0 {
		best := messages[0]
		for _, hit := range messages[1:] {
			if hit.PreferredTo(best.Result) {
				best = hit
			}
		}
		return []*SimilarMessage{best}
	}
	// Rows arrive newest first. Stable sorting preserves that order for ties.
	sort.SliceStable(messages, func(i, j int) bool {
		return messages[i].PreferredTo(messages[j].Result)
	})
	return messages
}

func scanPictureRow(rows *sql.Rows) (*MessagePicture, error) {
	msg, err := scanStoredMessage(rows)
	if err != nil {
		return nil, fmt.Errorf("scanning message: %w", err)
	}
	return &MessagePicture{
		ID: msg.ID, UserID: msg.UserID, ChatID: msg.ChatID,
		SentDate: msg.SentDate, Picture: msg.picture,
	}, nil
}

func scanStoredMessage(rows interface{ Scan(...any) error }) (storedMessage, error) {
	var msg storedMessage
	var pHashInt, dHashInt sql.NullInt64
	var detail, dHash []byte
	err := rows.Scan(&msg.ID, &msg.UserID, &msg.ChatID, &msg.SentDate, &msg.isVideo,
		&pHashInt, &dHashInt, &detail, &msg.pHash, &dHash)
	if err != nil || msg.isVideo {
		return msg, err
	}
	if !pHashInt.Valid || !dHashInt.Valid {
		msg.picture, err = loadPicture(msg.pHash, dHash)
		return msg, err
	}

	// SQLite integers are signed; converting back to uint64 preserves all 64 bits.
	msg.picture.PHash = goimagehash.NewImageHash(uint64(pHashInt.Int64), goimagehash.PHash)
	msg.picture.DHash = goimagehash.NewImageHash(uint64(dHashInt.Int64), goimagehash.DHash)
	if len(detail) > 0 {
		err = decodePictureDetail(detail, &msg.picture)
	}
	return msg, err
}

func loadPicture(pHashBytes, dHashBytes []byte) (match.Picture, error) {
	var detail pictureDetail
	if err := gob.NewDecoder(bytes.NewReader(dHashBytes)).Decode(&detail); err != nil {
		return match.Picture{}, fmt.Errorf("loading dHash: %w", err)
	}
	p, err := goimagehash.LoadImageHash(bytes.NewReader(pHashBytes))
	if err != nil {
		return match.Picture{}, fmt.Errorf("loading pHash: %w", err)
	}
	return match.Picture{PHash: p, DHash: goimagehash.NewImageHash(detail.Hash, detail.Kind), Bands: detail.BandsV1}, nil
}

func pictureSimilarMessage(msg MessagePicture, hit match.Result) *SimilarMessage {
	return &SimilarMessage{
		Msg:    &Message{ID: msg.ID, UserID: msg.UserID, ChatID: msg.ChatID, SentDate: msg.SentDate},
		Result: hit,
	}
}

func (s *Storage) SaveMessageVideo(msg *models.Message, pHashes, dHashes *VideoHashes) error {
	var pHashDump bytes.Buffer
	err := pHashes.Dump(&pHashDump)
	if err != nil {
		return fmt.Errorf("dumping pHash: %w", err)
	}

	var dHashDump bytes.Buffer
	err = dHashes.Dump(&dHashDump)
	if err != nil {
		return fmt.Errorf("dumping dHash: %w", err)
	}

	_, err = s.db.Exec(`
		insert or ignore into messages (
			id,
			userId,
			chatId,
			sentDate,
		    isVideo,
			pHash,
			dHash
		) values (
			:id,
			:userId,
			:chatId,
			:sentDate,
		    1,
			:pHash,
			:dHash
		);`,
		sql.Named("id", msg.ID),
		sql.Named("userId", senderID(msg)),
		sql.Named("chatId", msg.Chat.ID),
		sql.Named("sentDate", msg.Date),
		sql.Named("pHash", pHashDump.Bytes()),
		sql.Named("dHash", dHashDump.Bytes()),
	)
	if err != nil {
		return fmt.Errorf("saving message to database: %w", err)
	}

	return nil
}

func (s *Storage) GetMessageVideo(ctx context.Context, chatID int64, msgID int) (*VideoHashes, *VideoHashes, bool, error) {
	var pHash, dHash []byte
	err := s.db.QueryRowContext(ctx, `select pHash, dHash from messages
		where chatId = ? and id = ? and isVideo = 1`, chatID, msgID).Scan(&pHash, &dHash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, false, nil
	}
	if err != nil {
		return nil, nil, false, fmt.Errorf("loading video %d: %w", msgID, err)
	}
	p, d, err := decodeVideoHashes(pHash, dHash)
	return p, d, err == nil, err
}

func decodeVideoHashes(pHash, dHash []byte) (*VideoHashes, *VideoHashes, error) {
	p, err := LoadVideoHashes(bytes.NewReader(pHash))
	if err != nil {
		return nil, nil, fmt.Errorf("loading pHash: %w", err)
	}
	d, err := LoadVideoHashes(bytes.NewReader(dHash))
	if err != nil {
		return nil, nil, fmt.Errorf("loading dHash: %w", err)
	}
	return p, d, nil
}

func (s *Storage) FindSimilarVideos(ctx context.Context, chatID int64, pHashes, dHashes *VideoHashes, currentID int, mode SearchMode) ([]*SimilarMessage, ScanStats, error) {
	var stats ScanStats
	filter := func(msg Message, pHash, dHash []byte) (match.Result, error) {
		stats.RowsScanned++
		if mode.skip(msg.ID, currentID) {
			return match.Result{}, nil
		}
		stats.Candidates++
		p, err := LoadVideoHashes(bytes.NewReader(pHash))
		if err != nil {
			return match.Result{}, fmt.Errorf("loading pHash: %w", err)
		}
		pDist, err := averageVideoHashDistance(pHashes, p)
		if err != nil {
			return match.Result{}, err
		}
		if auto := match.Video(pDist); mode != AllSimilar || auto.Kind != "" {
			return auto, nil
		}
		d, err := LoadVideoHashes(bytes.NewReader(dHash))
		if err != nil {
			return match.Result{}, fmt.Errorf("loading dHash: %w", err)
		}
		dDist, err := averageVideoHashDistance(dHashes, d)
		if err != nil {
			return match.Result{}, err
		}
		return (match.Distance{P: pDist, D: dDist}).Comparison(), nil
	}
	hits, err := s.findVideos(ctx, chatID, mode, mode == AllSimilar, filter)
	return hits, stats, err
}

func (s *Storage) FindMsgVideoFilter(chatID int64, mode SearchMode, filter func(msg *MessageVideo) (match.Result, error)) ([]*SimilarMessage, error) {
	decode := func(msg Message, pHash, dHash []byte) (match.Result, error) {
		p, d, err := decodeVideoHashes(pHash, dHash)
		if err != nil {
			return match.Result{}, err
		}
		return filter(&MessageVideo{Msg: msg, PHashes: *p, DHashes: *d})
	}
	return s.findVideos(context.Background(), chatID, mode, true, decode)
}

func (s *Storage) findVideos(ctx context.Context, chatID int64, mode SearchMode, withDHash bool,
	filter func(Message, []byte, []byte) (match.Result, error)) (messages []*SimilarMessage, err error) {
	query := `select id, userId, chatId, sentDate, pHash`
	if withDHash {
		query += `, dHash`
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	query += ` from messages where chatId = ? and isVideo = 1 and (? or deleted = 0) order by id desc`
	rows, err := s.db.Query(query, chatID, mode == AllSimilar)
	if err != nil {
		return nil, fmt.Errorf("querying messages: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); err == nil && closeErr != nil {
			err = fmt.Errorf("closing video rows: %w", closeErr)
		}
	}()

	messages, err = scanVideoRows(ctx, rows, mode, withDHash, filter)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return closest(messages, mode), nil
}

func scanVideoRows(ctx context.Context, rows *sql.Rows, mode SearchMode, withDHash bool,
	filter func(Message, []byte, []byte) (match.Result, error)) ([]*SimilarMessage, error) {
	var messages []*SimilarMessage
	var msg Message
	var pHash, dHash []byte
	dest := []any{&msg.ID, &msg.UserID, &msg.ChatID, &msg.SentDate, &pHash}
	if withDHash {
		dest = append(dest, &dHash)
	}
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, fmt.Errorf("scanning video: %w", err)
		}
		hit, err := filter(msg, pHash, dHash)
		if err != nil {
			return nil, fmt.Errorf("filtering message: %w", err)
		}

		if hit.Kind != "" {
			messages = append(messages, &SimilarMessage{Msg: new(msg), Result: hit})
		}
		if mode == BestAutomatic && exactDuplicate(hit) {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating video rows: %w", err)
	}
	return messages, nil
}

type DBStats struct {
	PicturesFull, PicturesLegacy, Videos int64
	EventsDuplicate, EventsRelated       int64
	SizeBytes                            int64
}

func (s *Storage) DBStats(ctx context.Context) (DBStats, error) {
	// Match the backfill script's NULL and bands-only v1 targets exactly.
	const query = `select
		count(*) filter (where isVideo = 0 and length(detail) > 841),
		count(*) filter (where isVideo = 0 and (detail is null or
			(length(detail) = 841 and substr(detail,1,5) = x'0100004003' and substr(detail,-4) = zeroblob(4)))),
		count(*) filter (where isVideo = 1),
		(select count(*) from bayan_events where kind = 'duplicate'),
		(select count(*) from bayan_events where kind = 'related'),
		(select page_count * page_size from pragma_page_count, pragma_page_size)
		from messages`
	var stats DBStats
	err := s.db.QueryRowContext(ctx, query).Scan(&stats.PicturesFull, &stats.PicturesLegacy, &stats.Videos,
		&stats.EventsDuplicate, &stats.EventsRelated, &stats.SizeBytes)
	if err != nil {
		return DBStats{}, fmt.Errorf("querying database stats: %w", err)
	}
	return stats, nil
}

const MinStatsPosts = 20

type UserStat struct {
	UserID, Duplicates, Posts int
}

type MatchedPostStat struct {
	MessageID, Count int
}

type ChatStats struct {
	Pictures, Videos, Duplicates, Related int
	TopUsers                              []UserStat
	TopPosts                              []MatchedPostStat
}

func (s *Storage) ChatStats(ctx context.Context, chatID int64, since time.Time) (ChatStats, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ChatStats{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var stats ChatStats
	err = tx.QueryRowContext(ctx, `select count(*) filter (where isVideo = 0), count(*) filter (where isVideo = 1)
		from messages where chatId = ?`, chatID).Scan(&stats.Pictures, &stats.Videos)
	if err != nil {
		return ChatStats{}, fmt.Errorf("counting chat messages: %w", err)
	}

	events := ` from bayan_events where chatId = ?`
	args := []any{chatID}
	if !since.IsZero() {
		// Normalize live and backfilled UTC offsets, but preserve the driver's
		// fractional seconds: SQLite's date functions round to milliseconds.
		events += ` and (unixepoch(createdAt), case when substr(createdAt,20,1) = '.'
			then cast(substr(createdAt,20,10) as real) else 0 end) >= (?, ?)`
		args = append(args, since.Unix(), float64(since.Nanosecond())/1e9)
	}
	const counts = `count(*) filter (where kind = 'duplicate') as duplicates,
		count(*) filter (where kind = 'related') as related`
	err = tx.QueryRowContext(ctx, `select `+counts+events, args...).Scan(&stats.Duplicates, &stats.Related)
	if err != nil {
		return ChatStats{}, fmt.Errorf("counting chat events: %w", err)
	}

	users, err := tx.QueryContext(ctx, `with duplicates as (
		select messageId`+events+` and kind = 'duplicate'
	)
	select m.userId, count(d.messageId) as bayans, count(*) as posts
	from messages m left join duplicates d on d.messageId = m.id
	where m.chatId = ? and m.sentDate >= ? and m.userId > 0
	group by m.userId
	having posts >= ? and bayans > 0
	order by 1.0 * bayans / posts desc, posts desc, m.userId`,
		append(args, chatID, since.Unix(), MinStatsPosts)...)
	if err != nil {
		return ChatStats{}, fmt.Errorf("querying top users: %w", err)
	}
	defer func() { _ = users.Close() }()
	for users.Next() {
		var user UserStat
		if err := users.Scan(&user.UserID, &user.Duplicates, &user.Posts); err != nil {
			return ChatStats{}, err
		}
		stats.TopUsers = append(stats.TopUsers, user)
	}
	if err := users.Err(); err != nil {
		return ChatStats{}, err
	}

	stats.TopPosts, err = topPosts(ctx, tx, events, args)
	if err != nil {
		return ChatStats{}, fmt.Errorf("querying top posts: %w", err)
	}
	return stats, nil
}

func topPosts(ctx context.Context, tx *sql.Tx, events string, args []any) ([]MatchedPostStat, error) {
	posts, err := tx.QueryContext(ctx, `select matchedMessageId, count(*)`+events+`
		and kind = 'duplicate' and matchedMessageId is not null
		group by matchedMessageId order by count(*) desc, matchedMessageId desc limit 5`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = posts.Close() }()
	var result []MatchedPostStat
	for posts.Next() {
		var post MatchedPostStat
		if err := posts.Scan(&post.MessageID, &post.Count); err != nil {
			return nil, err
		}
		result = append(result, post)
	}
	return result, posts.Err()
}
