package storage

import (
	"bytes"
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

func insertLegacyPicture(t *testing.T, s *Storage, legacy match.Picture) {
	t.Helper()
	var p, d bytes.Buffer
	if err := legacy.PHash.Dump(&p); err != nil {
		t.Fatal(err)
	}
	if err := legacy.DHash.Dump(&d); err != nil {
		t.Fatal(err)
	}
	_, err := s.db.Exec(`insert into messages (id, userId, chatId, sentDate, isVideo, pHash, dHash)
		values (1, 2, 1, 1, 0, ?, ?)`, p.Bytes(), d.Bytes())
	if err != nil {
		t.Fatal(err)
	}
}

func TestPictureGobCompatibility(t *testing.T) {
	s := testStorage(t)
	legacy := picture(0x1234, 0xabcd)
	insertLegacyPicture(t, s, legacy)

	current := picture(0x5678, 0xfedc)
	current.Bands = []byte{0, 1, 2, 255}
	if err := s.SaveMessagePicture(testMessage(2), current); err != nil {
		t.Fatal(err)
	}

	var raw []byte
	if err := s.db.QueryRow(`select dHash from messages where id = 2`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	decoded, err := goimagehash.LoadImageHash(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded, current.DHash) {
		t.Errorf("legacy reader got dHash %v, want %v", decoded, current.DHash)
	}

	got := make(map[int]match.Picture)
	_, err = s.FindMsgPictureFilter(1, 0, func(msg *MessagePicture) (int, bool, error) {
		got[msg.ID] = msg.Picture
		return 0, true, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[int]match.Picture{1: legacy, 2: current} {
		if !reflect.DeepEqual(got[id], want) {
			t.Errorf("message %d: got %+v, want %+v", id, got[id], want)
		}
	}
}

func TestFindMsgPictureFilterLimitOne(t *testing.T) {
	s := testStorage(t)
	for i, p := range []uint64{1, 2, 15} {
		if err := s.SaveMessagePicture(testMessage(i+1), picture(p, 0)); err != nil {
			t.Fatal(err)
		}
	}
	target := picture(0, 0)
	got, err := s.FindMsgPictureFilter(1, 1, func(msg *MessagePicture) (int, bool, error) {
		score, err := match.Compare(target, msg.Picture)
		return score.P, score.Duplicate(), err
	})
	if err != nil {
		t.Fatal(err)
	}
	checkNewestBest(t, got)
}

func videoFrames(h *goimagehash.ImageHash) *VideoHashes {
	return &VideoHashes{FrameA: h, FrameB: h, FrameC: h, FrameD: h}
}

func TestFindMsgVideoFilterLimitOne(t *testing.T) {
	s := testStorage(t)
	for i, p := range []uint64{1, 2, 15} {
		pic := picture(p, 0)
		if err := s.SaveMessageVideo(testMessage(i+1), videoFrames(pic.PHash), videoFrames(pic.DHash)); err != nil {
			t.Fatal(err)
		}
	}
	target := videoFrames(picture(0, 0).PHash)
	got, err := s.FindMsgVideoFilter(1, 1, func(msg *MessageVideo) (int, bool, error) {
		distance, err := averageVideoHashDistance(target, &msg.PHashes)
		return distance, distance < 10, err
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
