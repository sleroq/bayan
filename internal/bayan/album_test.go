package bayan

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/sleroq/bayan/internal/match"
	"github.com/sleroq/bayan/internal/storage"
)

func TestAlbumReplies(t *testing.T) {
	const chatID = -1000000000123
	duplicate := &storage.SimilarMessage{
		Msg:    &storage.Message{ChatID: chatID, ID: 7},
		Result: match.Result{Kind: match.Duplicate, Distance: 2},
	}
	related := &storage.SimilarMessage{
		Msg:    &storage.Message{ChatID: chatID, ID: 8},
		Result: match.Result{Kind: match.Related, Distance: 4},
	}

	for _, tc := range []struct {
		name        string
		first, last *storage.SimilarMessage
		target      int
		text        string
	}{
		{"silent", nil, nil, 0, ""},
		{"single", nil, related, 13, `<a href="https://t.me/c/123/8">Похоже</a> (расстояние: 4)`},
		{"grouped", duplicate, related, 11, `1. <a href="https://t.me/c/123/7">Баян</a> (расстояние: 2)
3. <a href="https://t.me/c/123/8">Похоже</a> (расстояние: 4)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var replies int
				b, api := mediaBot(t, func(req *http.Request) string {
					replies++
					checkAlbumReply(t, req, tc.target, tc.text)
					return `{"ok":true,"result":{"message_id":14}}`
				})
				b.showSimilarity = true
				b.albumDebounce = 100 * time.Millisecond
				begin := func(id int) func(*storage.SimilarMessage) {
					msg := &models.Message{Chat: models.Chat{ID: chatID}, ID: id, MediaGroupID: "album"}
					return b.beginAlbumItem(t.Context(), api, msg)
				}

				begin(13)(tc.last)
				time.Sleep(b.albumDebounce / 2)
				slow := begin(11)
				begin(12)(nil)
				time.Sleep(2 * b.albumDebounce)
				synctest.Wait()
				if replies != 0 || len(b.albums) != 1 {
					t.Fatal("album flushed with an item in flight")
				}
				slow(tc.first)
				b.albumWG.Wait()
				if len(b.albums) != 0 || replies > 1 || (replies == 0) != (tc.target == 0) {
					t.Fatalf("got %d replies, %d active albums", replies, len(b.albums))
				}
			})
		})
	}
}

func checkAlbumReply(t *testing.T, req *http.Request, target int, text string) {
	t.Helper()
	if req.Context().Err() != nil || req.FormValue("reply_parameters") != fmt.Sprintf(`{"message_id":%d}`, target) ||
		req.FormValue("text") != text || req.FormValue("parse_mode") != "HTML" ||
		req.FormValue("link_preview_options") != `{"is_disabled":true}` || req.FormValue("disable_notification") != "true" {
		t.Errorf("unexpected album reply: %v", req.Form)
	}
}

func TestAlbumDoesNotAnnounceFailedEvent(t *testing.T) {
	b, api := mediaBot(t, func(req *http.Request) string {
		if req.URL.Path != "/bottest/getFile" {
			t.Errorf("unexpected album reply: %s", req.URL.Path)
		}
		return `{"ok":true,"result":{"file_path":"doc.png"}}`
	})

	path := filepath.Join(t.TempDir(), "album.db")
	store, err := storage.New(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	b.store = store
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec("drop table bayan_events"); err != nil {
		t.Fatal(err)
	}

	msg := &models.Message{ID: 1, Chat: models.Chat{ID: -123}, Photo: []models.PhotoSize{{FileID: "photo"}}}
	if err := b.processMedia(t.Context(), api, msg, "picture"); err != nil {
		t.Fatal(err)
	}
	msg.ID, msg.MediaGroupID = 2, "album"
	b.albumDebounce = time.Millisecond
	err = b.processMedia(t.Context(), api, msg, "picture")
	b.albumWG.Wait()
	if err == nil {
		t.Fatal("expected event persistence failure")
	}
	if _, found, err := store.GetMessagePicture(t.Context(), msg.Chat.ID, msg.ID); err != nil || !found {
		t.Fatalf("expected picture indexing to succeed: found=%v err=%v", found, err)
	}
}

func TestAlbumDelayedSibling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, api := mediaBot(t, func(req *http.Request) string {
			t.Errorf("unexpected Telegram call: %s", req.URL.Path)
			return `{"ok":false}`
		})
		b.albumTTL = time.Minute
		msg := &models.Message{ID: 1, Chat: models.Chat{ID: -123}, MediaGroupID: "a"}
		b.beginAlbumItem(t.Context(), api, msg)(nil)
		b.albumWG.Wait()
		first := &storage.SimilarMessage{Msg: &storage.Message{ID: 1}, Result: match.Result{Kind: match.Duplicate}}
		matchFirst := func(id int) *storage.SimilarMessage {
			msg.ID = id
			finish := b.beginAlbumItem(t.Context(), api, msg)
			hit := b.albumMatch(msg, []*storage.SimilarMessage{first})
			finish(nil)
			b.albumWG.Wait()
			return hit
		}
		if matchFirst(2) != nil {
			t.Error("delayed sibling matched an earlier album member")
		}
		time.Sleep(b.albumTTL)
		if matchFirst(3) != first {
			t.Error("expired album still excluded the first item")
		}
	})
}

func TestAlbumSiblingExclusionAndShutdown(t *testing.T) {
	for _, prior := range []bool{false, true} {
		t.Run(fmt.Sprintf("prior=%t", prior), func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var replies int
			b, api := mediaBot(t, func(req *http.Request) string {
				if req.URL.Path == "/bottest/getFile" {
					return `{"ok":true,"result":{"file_path":"doc.png"}}`
				}
				replies++
				checkAlbumReply(t, req, 2, "1. Баян\n2. Баян")
				return `{"ok":true,"result":{"message_id":4}}`
			})
			b.albumDebounce = time.Hour
			chat := models.Chat{ID: -123}
			photo := []models.PhotoSize{{FileID: "photo"}}
			wantReplies, wantPictures := 0, 2
			if prior {
				b.processMessage(ctx, api, &models.Update{Message: &models.Message{Chat: chat, ID: 1, Photo: photo}})
				wantReplies, wantPictures = 1, 3
			}

			first := &models.Message{Chat: chat, ID: 2, MediaGroupID: "a", Photo: photo}
			doc := &models.Document{FileID: "png", MimeType: "image/png"}
			second := &models.Message{Chat: chat, ID: 3, MediaGroupID: "a", Document: doc}
			b.processMessage(ctx, api, &models.Update{Message: first})
			b.processMessage(ctx, api, &models.Update{Message: second})
			cancel()
			b.albumWG.Wait()
			stats, err := b.store.ChatStats(t.Context(), chat.ID, time.Time{}, 10)
			if err != nil || replies != wantReplies || stats.Pictures != wantPictures || stats.Duplicates != 2*wantReplies {
				t.Fatalf("replies=%d stats=%+v err=%v", replies, stats, err)
			}
			if prior && !slices.Equal(stats.TopPosts, []storage.MatchedPostStat{{MessageID: 1, Count: 2}}) {
				t.Fatalf("expected both matches to point outside the album: %+v", stats.TopPosts)
			}
		})
	}
}
