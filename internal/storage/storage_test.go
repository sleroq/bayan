package storage

import (
	"bytes"
	"encoding/gob"
	"reflect"
	"testing"

	"github.com/corona10/goimagehash"
	"github.com/go-telegram/bot/models"
	"github.com/sleroq/bayan/internal/match"
)

func testStorage(t *testing.T) *Storage {
	t.Helper()
	s, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.db.Close(); err != nil {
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
		if err := ensurePictureColumns(s.db); err != nil {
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

	if err := ensurePictureColumns(s.db); err == nil {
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
