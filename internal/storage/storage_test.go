package storage

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/gob"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/corona10/goimagehash"
	"github.com/go-telegram/bot/models"
	"github.com/sleroq/bayan/internal/match"
)

func testStorage(t *testing.T) *Storage {
	t.Helper()
	return testStorageAt(t, ":memory:")
}

func testStorageAt(t *testing.T, path string) *Storage {
	t.Helper()
	s, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s
}

func testMessage(id int) *models.Message {
	return &models.Message{ID: id, Date: id, Chat: models.Chat{ID: 1}, From: &models.User{ID: 2}}
}

func picture(p, d uint64) match.Picture {
	return match.Picture{
		PHash: goimagehash.NewImageHash(p, goimagehash.PHash),
		DHash: goimagehash.NewImageHash(d, goimagehash.DHash),
	}
}

func fullPicture() match.Picture {
	pic := picture(0x8000_0000_0000_0001, 0xffff_ffff_ffff_fffe)
	pic.Bands = bytes.Repeat([]byte{0, 1, 2, 255}, 208)
	pic.Keypoints = append([]byte{1}, bytes.Repeat([]byte{42}, 18)...)
	pic.TextLen = 321
	pic.TextHash = bytes.Repeat([]byte{34}, 64)
	return pic
}

func insertLegacyPicture(t *testing.T, s *Storage, id int, legacy match.Picture) {
	t.Helper()
	var p, d bytes.Buffer
	if err := legacy.PHash.Dump(&p); err != nil {
		t.Fatal(err)
	}
	if len(legacy.Bands) == 0 {
		if err := legacy.DHash.Dump(&d); err != nil {
			t.Fatal(err)
		}
	} else {
		v1 := pictureDetail{legacy.DHash.GetHash(), legacy.DHash.GetKind(), legacy.Bands}
		if err := gob.NewEncoder(&d).Encode(v1); err != nil {
			t.Fatal(err)
		}
	}
	_, err := s.db.Exec(`insert into messages (id, userId, chatId, sentDate, isVideo, pHash, dHash)
		values (?, 2, 1, ?, 0, ?, ?)`, id, id, p.Bytes(), d.Bytes())
	if err != nil {
		t.Fatal(err)
	}
}

func TestSQLiteSettings(t *testing.T) {
	t.Chdir(t.TempDir())
	const path = "bot's #1 ?mode=ro & %2F.db"
	s := testStorageAt(t, path)
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	// Hold the connections concurrently so the pool must open a second one.
	for range 2 {
		conn, err := s.db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := conn.Close(); err != nil {
				t.Error(err)
			}
		})
		for pragma, want := range map[string]string{
			"journal_mode": "wal", "busy_timeout": "5000", "synchronous": "1", "foreign_keys": "1",
		} {
			var got string
			if err := conn.QueryRowContext(t.Context(), "pragma "+pragma).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != want {
				t.Errorf("pragma %s = %s, want %s", pragma, got, want)
			}
		}
	}
}

func TestMemoryStorageLifecycle(t *testing.T) {
	s := testStorage(t)
	if s.db.Stats().MaxOpenConnections != 1 {
		t.Error("private :memory: database must use a single connection")
	}
	if err := s.Ping(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := s.Ping(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("ping with canceled context: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Ping(t.Context()); err == nil {
		t.Error("ping succeeded after close")
	}
}

func BenchmarkPictureCandidates(b *testing.B) {
	s, err := New(":memory:")
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	_, err = s.db.Exec(`with recursive ids(id) as (values(1) union all select id+1 from ids where id < 71000)
		insert into messages(id,userId,chatId,sentDate,isVideo,pHash,dHash,pHashInt,dHashInt)
		select id,2,1,0,0,x'',x'',-1,-1 from ids`)
	if err != nil {
		b.Fatal(err)
	}
	pic := picture(0, 0)
	b.ReportAllocs()
	for b.Loop() {
		_, stats, err := s.pictureCandidates(b.Context(), 1, pic, 71001, BestAutomatic)
		if err != nil || stats.RowsScanned != 71000 {
			b.Fatalf("stats=%+v err=%v", stats, err)
		}
	}
}

func TestCanceledMediaScans(t *testing.T) {
	s := testStorage(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := s.FindSimilarPictures(ctx, 1, picture(0, 0), 2, BestAutomatic); !errors.Is(err, context.Canceled) {
		t.Errorf("picture scan: %v", err)
	}
	if _, _, err := s.FindSimilarVideos(ctx, 1, nil, nil, 2, BestAutomatic); !errors.Is(err, context.Canceled) {
		t.Errorf("video scan: %v", err)
	}
}

func TestPictureHashCoveringIndex(t *testing.T) {
	s := testStorage(t)
	var id, parent, unused int
	var plan string
	err := s.db.QueryRow("explain query plan "+selectPictureHashes, 1).Scan(&id, &parent, &unused, &plan)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan, "USING COVERING INDEX idx_messages_chat_video_id") {
		t.Errorf("expected index-only hash scan, got %s", plan)
	}
}

func TestLegacyEventMigration(t *testing.T) {
	s := testStorage(t)
	_, err := s.db.Exec(`drop table bayan_events;
 create table bayan_events(chatId integer, messageId integer, userId integer, matchedMessageId integer, distance integer, createdAt timestamp, primary key(chatId,messageId));
 insert into bayan_events values (1,2,3,1,4,0);`)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := ensureEventKind(s.db); err != nil {
			t.Fatal(err)
		}
	}

	var kind string
	if err := s.db.QueryRow("select kind from bayan_events where messageId=2").Scan(&kind); err != nil {
		t.Fatal(err)
	}
	if kind != "duplicate" {
		t.Errorf("legacy event labeled %q", kind)
	}
}

func TestTemplateDoesNotHideDuplicate(t *testing.T) {
	s := testStorage(t)
	for i := range 4 {
		if err := s.SaveMessagePicture(testMessage(i+1), picture(0, 0)); err != nil {
			t.Fatal(err)
		}
	}
	filter := func(msg *MessagePicture) (match.Result, error) {
		if msg.ID == 4 {
			return match.Result{Kind: match.Related, Distance: 0}, nil
		}
		return match.Result{Kind: match.Duplicate, Distance: 1 + msg.ID/3}, nil
	}
	got, err := s.FindMsgPictureFilter(1, BestAutomatic, filter)
	if err != nil {
		t.Fatal(err)
	}
	checkNewestBest(t, got)

	all, err := s.FindMsgPictureFilter(1, AllSimilar, filter)
	if err != nil {
		t.Fatal(err)
	}
	var ids []int
	for _, hit := range all {
		ids = append(ids, hit.Msg.ID)
	}
	if !reflect.DeepEqual(ids, []int{2, 1, 3, 4}) {
		t.Errorf("comparison order: %v", ids)
	}
}

func TestPictureGobCompatibility(t *testing.T) {
	s := testStorage(t)
	legacy := picture(0x1234, 0xabcd)
	insertLegacyPicture(t, s, 1, legacy)

	current := fullPicture()
	if err := s.SaveMessagePicture(testMessage(2), current); err != nil {
		t.Fatal(err)
	}

	var rawP, rawD []byte
	if err := s.db.QueryRow(`select pHash, dHash from messages where id = 2`).Scan(&rawP, &rawD); err != nil {
		t.Fatal(err)
	}
	v1, err := loadPicture(rawP, rawD)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(v1.PHash, current.PHash) || !bytes.Equal(v1.Bands, current.Bands) {
		t.Error("legacy gob lost pHash or bands")
	}
	decoded, err := goimagehash.LoadImageHash(bytes.NewReader(rawD))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded, current.DHash) {
		t.Errorf("legacy reader got dHash %v, want %v", decoded, current.DHash)
	}

	checkStoredPictures(t, s, map[int]match.Picture{1: legacy, 2: current})
}

func checkStoredPictures(t *testing.T, s *Storage, want map[int]match.Picture) map[int]match.Picture {
	t.Helper()
	got := make(map[int]match.Picture)
	_, err := s.FindMsgPictureFilter(1, AllSimilar, func(msg *MessagePicture) (match.Result, error) {
		got[msg.ID] = msg.Picture
		return match.Result{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("stored pictures: got %+v, want %+v", got, want)
	}
	return got
}

func TestLegacyPictureMigration(t *testing.T) {
	s := testStorage(t)
	_, err := s.db.Exec(`drop table messages;
		create table messages (
			id integer not null, userId integer not null, chatId integer not null,
			sentDate timestamp not null, isVideo integer not null,
			pHash blob not null, dHash blob not null, primary key (id, chatId)
		)`)
	if err != nil {
		t.Fatal(err)
	}
	full := fullPicture()
	legacy := match.Picture{PHash: full.PHash, DHash: full.DHash}
	v1 := legacy
	v1.Bands = full.Bands
	insertLegacyPicture(t, s, 1, legacy)
	insertLegacyPicture(t, s, 2, v1)
	if err := s.SaveMessageVideo(testMessage(3), videoFrames(full.PHash), videoFrames(full.DHash)); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := ensureMessageColumns(s.db); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SaveMessagePicture(testMessage(4), full); err != nil {
		t.Fatal(err)
	}

	checkMigratedPictures(t, s, map[int]match.Picture{1: legacy, 2: v1, 4: full})

	inserted, err := s.BackfillBayanEvents()
	if err != nil {
		t.Fatal(err)
	}
	if inserted != 2 {
		t.Errorf("inserted %d events, want 2 (messages 2 and 4)", inserted)
	}
}

func TestLegacyPictureMigrationCommitsBeforeInvalidBatch(t *testing.T) {
	s := testStorage(t)
	pic := picture(1, 2)
	for id := 1; id <= backfillBatchSize; id++ {
		insertLegacyPicture(t, s, id, pic)
	}
	pic.DHash = pic.PHash
	insertLegacyPicture(t, s, backfillBatchSize+1, pic)

	if err := ensureMessageColumns(s.db); err == nil {
		t.Fatal("expected migration to reject PHash in dHash")
	}
	var migrated int
	if err := s.db.QueryRow("select count(*) from messages where pHashInt = 1 and dHashInt = 2").Scan(&migrated); err != nil {
		t.Fatal(err)
	}
	if migrated != backfillBatchSize {
		t.Fatalf("committed %d pictures, want %d", migrated, backfillBatchSize)
	}
}

func checkMigratedPictures(t *testing.T, s *Storage, want map[int]match.Picture) {
	t.Helper()
	var untouched bool
	err := s.db.QueryRow(`select pHashInt is null and dHashInt is null and detail is null
		from messages where id = 3 and isVideo = 1`).Scan(&untouched)
	if err != nil || !untouched {
		t.Fatalf("video changed during migration: untouched=%v err=%v", untouched, err)
	}
	var detail []byte
	if err := s.db.QueryRow("select detail from messages where id = 1").Scan(&detail); err != nil || detail != nil {
		t.Fatalf("pre-bands picture detail: got %x, %v; want NULL", detail, err)
	}
	// Prove reads no longer depend on either gob, even for NULL detail.
	if _, err := s.db.Exec(`update messages set pHash = x'', dHash = x'' where isVideo = 0`); err != nil {
		t.Fatal(err)
	}
	got := checkStoredPictures(t, s, want)
	for _, id := range []int{1, 2} {
		score, err := match.Compare(got[4], got[id])
		if err != nil || !score.Duplicate() {
			t.Errorf("message %d: got %+v, %v; want duplicate", id, score, err)
		}
	}
}

func TestPictureDetailEncoding(t *testing.T) {
	minimal, err := encodePictureDetail(picture(1, 2))
	if err != nil || minimal != nil {
		t.Fatalf("minimal detail: got %v, %v; want nil, nil", minimal, err)
	}
	pic := match.Picture{Bands: []byte{5}, Keypoints: []byte{6, 7}, TextLen: 0x1234, TextHash: []byte{8}}
	data, err := encodePictureDetail(pic)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, []byte{1, 0x34, 0x12, 1, 0, 5, 2, 0, 6, 7, 1, 0, 8}) {
		t.Fatalf("unexpected detail encoding: %x", data)
	}
	for i := range data {
		if err := decodePictureDetail(data[:i], &match.Picture{}); err == nil {
			t.Errorf("accepted detail truncated to %d bytes", i)
		}
	}
	data[0]++
	if err := decodePictureDetail(data, &match.Picture{}); err == nil {
		t.Error("accepted unknown detail version")
	}
}

func TestFindMsgPictureFilterBestAutomatic(t *testing.T) {
	s := testStorage(t)
	for i, p := range []uint64{1, 2, 15} {
		if err := s.SaveMessagePicture(testMessage(i+1), picture(p, 0)); err != nil {
			t.Fatal(err)
		}
	}
	target := picture(0, 0)
	got, err := s.FindMsgPictureFilter(1, BestAutomatic, func(msg *MessagePicture) (match.Result, error) {
		score, err := match.Compare(target, msg.Picture)
		return score.Automatic(), err
	})
	if err != nil {
		t.Fatal(err)
	}
	checkNewestBest(t, got)
}

func TestFindSimilarPicturesParity(t *testing.T) {
	s := testStorage(t)
	insertLegacyPicture(t, s, 1, picture(1, 0))
	if _, err := s.db.Exec(`update messages set dHashInt = -1 where id = 1`); err != nil {
		t.Fatal(err)
	}
	for i, pic := range []match.Picture{
		picture(2, 0x3fff), picture(0x3ff, 0), picture(0, 0x7fff),
		picture(^uint64(0), 0), picture(0x1ff, 0), picture(0, 0), picture(0, 0),
	} {
		if err := s.SaveMessagePicture(testMessage(i+2), pic); err != nil {
			t.Fatal(err)
		}
	}
	other := testMessage(2)
	other.Chat.ID = 2
	target := picture(0, 0)
	if err := s.SaveMessagePicture(other, target); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveMessageVideo(testMessage(9), videoFrames(target.PHash), videoFrames(target.DHash)); err != nil {
		t.Fatal(err)
	}

	best := checkPictureParity(t, s, target, BestAutomatic, ScanStats{RowsScanned: 8, Candidates: 3})
	checkNewestBest(t, best)
	checkPictureParity(t, s, target, AllSimilar, ScanStats{RowsScanned: 8, Candidates: 6})
}

func checkPictureParity(t *testing.T, s *Storage, target match.Picture, mode SearchMode, wantStats ScanStats) []*SimilarMessage {
	t.Helper()
	const current = 7
	filter := func(msg *MessagePicture) (match.Result, error) {
		if msg.ID == current || (mode == BestAutomatic && msg.ID > current) {
			return match.Result{}, nil
		}
		score, err := match.Compare(target, msg.Picture)
		if mode == AllSimilar {
			return score.Comparison(), err
		}
		return score.Automatic(), err
	}
	want, err := s.FindMsgPictureFilter(1, mode, filter)
	if err != nil {
		t.Fatal(err)
	}
	got, stats, err := s.FindSimilarPictures(t.Context(), 1, target, current, mode)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) || stats != wantStats {
		t.Errorf("mode %d: got %v, %+v; want %v, %+v", mode, got, stats, want, wantStats)
	}
	return got
}

func TestFindSimilarPicturesChunks(t *testing.T) {
	s := testStorage(t)
	_, err := s.db.Exec(`with recursive ids(i) as (values(1) union all select i+1 from ids where i < 502)
		insert into messages(id,userId,chatId,sentDate,isVideo,pHash,dHash,pHashInt,dHashInt)
		select i,2,1,i,0,x'',x'',i>2,0 from ids`)
	if err != nil {
		t.Fatal(err)
	}
	target := picture(0, 0)
	got, stats, err := s.FindSimilarPictures(t.Context(), 1, target, 503, AllSimilar)
	if err != nil || len(got) != 502 || stats.Candidates != 502 {
		t.Fatalf("got %d hits, stats %+v, err %v", len(got), stats, err)
	}
	for rank, id := range map[int]int{0: 2, 1: 1, 2: 502, 501: 3} {
		if got[rank].Msg.ID != id {
			t.Errorf("rank %d: got %d, want %d", rank, got[rank].Msg.ID, id)
		}
	}
	checkPictureEarlyExit(t, s, target)
}

func checkPictureEarlyExit(t *testing.T, s *Storage, target match.Picture) {
	t.Helper()
	// An exact duplicate must stop verification before the next corrupt row.
	if _, err := s.db.Exec(`update messages set detail = x'ff' where id = 1`); err != nil {
		t.Fatal(err)
	}
	best, _, err := s.FindSimilarPictures(t.Context(), 1, target, 503, BestAutomatic)
	if err != nil || len(best) != 1 || best[0].Msg.ID != 2 {
		t.Fatalf("best = %v, err %v", best, err)
	}
}

func TestFindSimilarPicturesLiveBackfill(t *testing.T) {
	path := filepath.Join(t.TempDir(), "live.db")
	s := testStorageAt(t, path)
	writer, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Close() }()
	target := fullPicture()
	if err := s.SaveMessagePicture(testMessage(1), picture(0, 0)); err != nil {
		t.Fatal(err)
	}
	// The rejected row should never have its detail decoded.
	if _, err := writer.Exec(`update messages set detail = x'ff'`); err != nil {
		t.Fatal(err)
	}
	got, stats, err := s.FindSimilarPictures(t.Context(), 1, target, 2, BestAutomatic)
	if err != nil || got != nil || stats != (ScanStats{RowsScanned: 1}) {
		t.Fatalf("before backfill: %v, %+v, %v", got, stats, err)
	}

	checkLiveUpdate(t, s, writer, target, match.Duplicate)
	changed := target
	changed.TextHash = make([]byte, len(target.TextHash))
	checkLiveUpdate(t, s, writer, changed, match.Related)
}

func checkLiveUpdate(t *testing.T, s *Storage, writer *sql.DB, pic match.Picture, kind match.Kind) {
	t.Helper()
	detail, err := encodePictureDetail(pic)
	if err != nil {
		t.Fatal(err)
	}
	_, err = writer.Exec(`update messages set pHashInt = ?, dHashInt = ?, detail = ?`,
		int64(pic.PHash.GetHash()), int64(pic.DHash.GetHash()), detail)
	if err != nil {
		t.Fatal(err)
	}
	hits, _, err := s.FindSimilarPictures(t.Context(), 1, fullPicture(), 2, BestAutomatic)
	if err != nil || len(hits) != 1 || hits[0].Kind != kind {
		t.Fatalf("after backfill: %v, %v; want %s", hits, err, kind)
	}
}

func videoFrames(h *goimagehash.ImageHash) *VideoHashes {
	return &VideoHashes{FrameA: h, FrameB: h, FrameC: h, FrameD: h}
}

func TestFindMsgVideoFilterBestAutomatic(t *testing.T) {
	s := testStorage(t)
	for i, p := range []uint64{1, 2, 15} {
		pic := picture(p, 0)
		if err := s.SaveMessageVideo(testMessage(i+1), videoFrames(pic.PHash), videoFrames(pic.DHash)); err != nil {
			t.Fatal(err)
		}
	}
	target := videoFrames(picture(0, 0).PHash)
	got, err := s.FindMsgVideoFilter(1, BestAutomatic, func(msg *MessageVideo) (match.Result, error) {
		distance, err := averageVideoHashDistance(target, &msg.PHashes)
		return match.Video(distance), err
	})
	if err != nil {
		t.Fatal(err)
	}
	checkNewestBest(t, got)
}

func TestDeletedVideoMatches(t *testing.T) {
	s := testStorage(t)
	pic := picture(0, 0)
	p, d := videoFrames(pic.PHash), videoFrames(pic.DHash)
	for _, id := range []int{1, 2, 4} {
		if err := s.SaveMessageVideo(testMessage(id), p, d); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.MarkDeleted(t.Context(), 1, []int{2}); err != nil {
		t.Fatal(err)
	}
	hits, _, err := s.FindSimilarVideos(t.Context(), 1, p, d, 3, AllAutomatic)
	if err != nil || len(hits) != 1 || hits[0].Msg.ID != 1 {
		t.Fatalf("automatic: hits=%v err=%v", hits, err)
	}
	hits, _, err = s.FindSimilarVideos(t.Context(), 1, p, d, 3, AllSimilar)
	if err != nil || len(hits) != 3 || hits[1].Msg.ID != 2 {
		t.Fatalf("comparison: hits=%v err=%v", hits, err)
	}
}

func TestFindSimilarVideos(t *testing.T) {
	s := testStorage(t)
	for i, pic := range []match.Picture{
		picture(0x1ff, 0x7fff), // Duplicate even with dHash distance 15.
		picture(0x3ff, 0x3fff), // Comparison only.
		picture(0x3ff, 0x7fff), picture(0x3fff, 0),
		picture(0, 0), picture(0, 0), // Current and newer.
	} {
		if err := s.SaveMessageVideo(testMessage(i+1), videoFrames(pic.PHash), videoFrames(pic.DHash)); err != nil {
			t.Fatal(err)
		}
	}
	target := picture(0, 0)
	p, d := videoFrames(target.PHash), videoFrames(target.DHash)
	all, stats, err := s.FindSimilarVideos(t.Context(), 1, p, d, 5, AllSimilar)
	if err != nil || len(all) != 3 || stats != (ScanStats{RowsScanned: 6, Candidates: 5}) {
		t.Fatalf("comparison: %v, stats %+v, err %v", all, stats, err)
	}
	for i, want := range []struct {
		id     int
		result match.Result
	}{{6, match.Video(0)}, {1, match.Video(9)}, {2, match.Result{Kind: match.Similar, Distance: 10}}} {
		if all[i].Msg.ID != want.id || all[i].Result != want.result {
			t.Fatalf("comparison %d: %+v, want %+v", i, all[i], want)
		}
	}
	checkAutomaticVideos(t, s, p, all)
}

func checkAutomaticVideos(t *testing.T, s *Storage, p *VideoHashes, all []*SimilarMessage) {
	t.Helper()
	// No dHash, including the query's, is needed for automatic video matches.
	if _, err := s.db.Exec(`update messages set dHash = x''`); err != nil {
		t.Fatal(err)
	}
	best, stats, err := s.FindSimilarVideos(t.Context(), 1, p, nil, 5, BestAutomatic)
	if err != nil || !reflect.DeepEqual(best, all[1:2]) || stats != (ScanStats{RowsScanned: 6, Candidates: 4}) {
		t.Fatalf("automatic: %v, stats %+v, err %v", best, stats, err)
	}
	best, stats, err = s.FindSimilarVideos(t.Context(), 1, p, nil, 7, BestAutomatic)
	if err != nil || !reflect.DeepEqual(best, all[:1]) || stats.RowsScanned != 1 {
		t.Fatalf("exact match: %v, stats %+v, err %v", best, stats, err)
	}
}

func TestGetMessagePicture(t *testing.T) {
	s := testStorage(t)
	legacy, pic := picture(1, 2), fullPicture()
	insertLegacyPicture(t, s, 1, legacy)
	if err := s.SaveMessagePicture(testMessage(2), pic); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[int]match.Picture{1: legacy, 2: pic} {
		got, ok, err := s.GetMessagePicture(t.Context(), 1, id)
		if err != nil || !ok || !reflect.DeepEqual(got, want) {
			t.Errorf("picture %d: %+v, found %t, err %v", id, got, ok, err)
		}
	}
}

func TestGetMessageVideo(t *testing.T) {
	s := testStorage(t)
	pic := fullPicture()
	p, d := videoFrames(pic.PHash), videoFrames(pic.DHash)
	if err := s.SaveMessageVideo(testMessage(3), p, d); err != nil {
		t.Fatal(err)
	}
	gotP, gotD, ok, err := s.GetMessageVideo(t.Context(), 1, 3)
	if err != nil || !ok || !reflect.DeepEqual(gotP, p) || !reflect.DeepEqual(gotD, d) {
		t.Errorf("video: %+v, %+v, found %t, err %v", gotP, gotD, ok, err)
	}
}

func TestGetMessageMediaMiss(t *testing.T) {
	s := testStorage(t)
	pic := fullPicture()
	if err := s.SaveMessagePicture(testMessage(2), pic); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveMessageVideo(testMessage(3), videoFrames(pic.PHash), videoFrames(pic.DHash)); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		chat               int64
		pictureID, videoID int
	}{{1, 3, 2}, {2, 2, 3}, {1, 4, 4}} {
		if _, ok, err := s.GetMessagePicture(t.Context(), tc.chat, tc.pictureID); err != nil || ok {
			t.Errorf("unexpected picture in chat %d: found %t, err %v", tc.chat, ok, err)
		}
		if _, _, ok, err := s.GetMessageVideo(t.Context(), tc.chat, tc.videoID); err != nil || ok {
			t.Errorf("unexpected video in chat %d: found %t, err %v", tc.chat, ok, err)
		}
	}
}

func checkNewestBest(t *testing.T, got []*SimilarMessage) {
	t.Helper()
	if len(got) != 1 {
		t.Fatalf("got %d matches, want 1", len(got))
	}
	if got[0].Msg.ID != 2 || got[0].Distance != 1 {
		t.Errorf("got message %d at distance %d, want message 2 at distance 1", got[0].Msg.ID, got[0].Distance)
	}
}

func TestBackfillBayanEventsChoosesClosestWithCompatibleDHash(t *testing.T) {
	s := testStorage(t)
	for i, pic := range []match.Picture{
		picture(1, 0),      // Closest eligible match for message 4.
		picture(15, 0),     // More recent but weaker.
		picture(0, 0x7fff), // Exact pHash, but global dHash distance is 15.
		picture(0, 0),
	} {
		if err := s.SaveMessagePicture(testMessage(i+1), pic); err != nil {
			t.Fatal(err)
		}
	}
	inserted, err := s.BackfillBayanEvents()
	if err != nil {
		t.Fatal(err)
	}
	if inserted != 2 {
		t.Errorf("inserted %d events, want 2 (messages 2 and 4)", inserted)
	}
	var id, distance int
	row := s.db.QueryRow(`select matchedMessageId, distance from bayan_events where chatId = 1 and messageId = 4`)
	err = row.Scan(&id, &distance)
	if err != nil {
		t.Fatal(err)
	}
	if id != 1 || distance != 1 {
		t.Errorf("got message %d at distance %d, want message 1 at distance 1", id, distance)
	}
}

func TestDBStats(t *testing.T) {
	s := testStorage(t)
	bands := picture(1, 2)
	bands.Bands = make([]byte, 832)
	keys := bands
	keys.Keypoints = []byte{1}
	text := bands
	text.TextHash = make([]byte, 64)
	for i, pic := range []match.Picture{picture(0, 0), bands, keys, text} {
		if err := s.SaveMessagePicture(testMessage(i+1), pic); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SaveMessageVideo(testMessage(5), videoFrames(bands.PHash), videoFrames(bands.DHash)); err != nil {
		t.Fatal(err)
	}
	for i, kind := range []match.Kind{match.Duplicate, match.Duplicate, match.Related} {
		msg := testMessage(i + 2)
		msg.Chat.ID = int64(i + 1)
		if err := s.SaveBayanEvent(msg, &SimilarMessage{Msg: &Message{ID: 1}, Result: match.Result{Kind: kind}}); err != nil {
			t.Fatal(err)
		}
	}
	var pages, size int64
	if err := s.db.QueryRow("pragma page_count").Scan(&pages); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow("pragma page_size").Scan(&size); err != nil {
		t.Fatal(err)
	}
	want := DBStats{
		PicturesFull: 2, PicturesLegacy: 2, Videos: 1,
		EventsDuplicate: 2, EventsRelated: 1, SizeBytes: pages * size,
	}
	got, err := s.DBStats(t.Context())
	if err != nil || got != want {
		t.Errorf("DBStats: got %+v, %v; want %+v", got, err, want)
	}
}

func TestChatStatsRankings(t *testing.T) {
	s := testStorage(t)
	savePost := func(chat, user, id int) {
		t.Helper()
		msg := testMessage(id)
		msg.Chat.ID = int64(chat)
		msg.From.ID = int64(user)
		if err := s.SaveMessagePicture(msg, picture(0, 0)); err != nil {
			t.Fatal(err)
		}
	}

	for i, event := range []struct {
		chat, user int
		post       any
		kind       match.Kind
	}{
		{1, 9, 10, match.Duplicate}, {1, 9, 11, match.Duplicate},
		{1, 8, 10, match.Duplicate}, {1, 8, 12, match.Duplicate}, {1, 8, 11, match.Related},
		{1, 7, 13, match.Duplicate}, {1, 6, 14, match.Duplicate}, {1, 5, 15, match.Duplicate},
		{1, 4, nil, match.Duplicate}, {2, 4, 11, match.Duplicate},
	} {
		savePost(event.chat, event.user, i)
		if _, err := s.db.Exec(insertEvent, event.chat, i, event.user, event.post, 1, time.Now(), event.kind); err != nil {
			t.Fatal(err)
		}
	}

	// User 7 has the highest rate but only 19 posts. At 5%, more posts win ties.
	id := 9 // Same message ID as the duplicate in chat 2.
	for _, extra := range []struct{ user, posts int }{{4, 19}, {5, 19}, {6, 20}, {7, 18}, {8, 38}, {9, 38}} {
		for range extra.posts {
			savePost(1, extra.user, id)
			id++
		}
	}

	want := ChatStats{
		Pictures: 161, Duplicates: 8, Related: 1,
		TopUsers: []UserStat{{9, 2, 40}, {4, 1, 20}, {5, 1, 20}, {8, 2, 41}, {6, 1, 21}},
		TopPosts: []MatchedPostStat{{10, 2}, {15, 1}, {14, 1}, {13, 1}, {12, 1}},
	}
	got, err := s.ChatStats(t.Context(), 1, time.Time{})
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("ChatStats: got %+v, %v; want %+v", got, err, want)
	}
}

func seedChatEvents(t *testing.T, s *Storage) time.Time {
	t.Helper()
	pic := picture(0, 0)
	for id := 1; id <= 3; id++ {
		if err := s.SaveMessagePicture(testMessage(id), pic); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SaveMessageVideo(testMessage(4), videoFrames(pic.PHash), videoFrames(pic.DHash)); err != nil {
		t.Fatal(err)
	}
	if n, err := s.BackfillBayanEvents(); err != nil || n != 2 {
		t.Fatalf("backfill: %d, %v", n, err)
	}
	hit := &SimilarMessage{Msg: &Message{ID: 1}, Result: match.Result{Kind: match.Related}}
	if err := s.SaveBayanEvent(testMessage(5), hit); err != nil {
		t.Fatal(err)
	}
	var live time.Time
	if err := s.db.QueryRow(`select createdAt from bayan_events where messageId = 5`).Scan(&live); err != nil {
		t.Fatal(err)
	}
	return live
}

func TestChatStatsEventTimes(t *testing.T) {
	s := testStorage(t)
	live := seedChatEvents(t, s)
	zone := time.FixedZone("+03", 3*60*60)
	for _, tc := range []struct {
		since               time.Time
		duplicates, related int
		posts               []MatchedPostStat
	}{
		{time.Time{}, 2, 1, []MatchedPostStat{{2, 1}, {1, 1}}},
		{time.Unix(3, 0).In(zone), 1, 1, []MatchedPostStat{{2, 1}}},
		{live.In(zone), 0, 1, nil},
		{live.Add(time.Nanosecond), 0, 0, nil},
	} {
		want := ChatStats{Pictures: 3, Videos: 1, Duplicates: tc.duplicates, Related: tc.related, TopPosts: tc.posts}
		got, err := s.ChatStats(t.Context(), 1, tc.since)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("since %v: got %+v, %v; want %+v", tc.since, got, err, want)
		}
	}
}
