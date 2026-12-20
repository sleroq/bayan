package bayan

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/go-telegram/bot/models"
)

func TestDeletedSources(t *testing.T) {
	for _, tc := range []struct {
		name  string
		gone  []int
		reply string
	}{
		{"fall back to surviving match", []int{2}, `<a href="https://t.me/c/123/1">Баян</a>`},
		{"no surviving match", []int{2, 1}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const chatID = -1000000000123
			var reply string
			b, api := mediaBot(t, func(req *http.Request) string {
				if req.URL.Path == "/bottest/getFile" {
					return `{"ok":true,"result":{"file_path":"doc.png"}}`
				}
				reply = req.FormValue("text")
				return `{"ok":true,"result":{"message_id":50}}`
			})
			msg := &models.Message{
				Chat: models.Chat{ID: chatID}, From: &models.User{ID: 7},
				Photo: []models.PhotoSize{{FileID: "photo"}},
			}
			post := func(id int) {
				t.Helper()
				msg.ID = id
				if err := b.processMedia(t.Context(), api, msg, "picture"); err != nil {
					t.Fatal(err)
				}
			}
			post(1)
			post(2)
			reply = ""

			b.checkDeleted = func(_ context.Context, chat int64, ids []int) ([]int, error) {
				if chat != chatID || !slices.Equal(ids, []int{2, 1}) {
					t.Fatalf("unexpected lookup %d %v", chat, ids)
				}
				return tc.gone, nil
			}
			post(3)
			if reply != tc.reply {
				t.Fatalf("got %q, want %q", reply, tc.reply)
			}

			// Previously identified deletions remain visible even without MTProto.
			b.checkDeleted = nil
			b.senders.put(senderKey{chatID, 7}, "Author")
			command := &models.Message{ID: 4, Chat: msg.Chat, ReplyToMessage: msg}
			if err := b.compare(t.Context(), api, command); err != nil {
				t.Fatal(err)
			}
			if strings.Count(reply, "(deleted) · Author") != len(tc.gone) || strings.Contains(reply, "/c/123/2") {
				t.Fatalf("wrong history: %v", reply)
			}
		})
	}
}

func TestSourceLookupFailure(t *testing.T) {
	b, api := mediaBot(t, func(req *http.Request) string {
		if req.URL.Path != "/bottest/getFile" {
			t.Errorf("unexpected reply %v", req.URL)
		}
		return `{"ok":true,"result":{"file_path":"doc.png"}}`
	})
	ctx := t.Context()
	msg := &models.Message{ID: 1, Chat: models.Chat{ID: -123}, Photo: []models.PhotoSize{{FileID: "photo"}}}
	if err := b.processMedia(ctx, api, msg, "picture"); err != nil {
		t.Fatal(err)
	}
	b.checkDeleted = func(context.Context, int64, []int) ([]int, error) { return nil, context.DeadlineExceeded }
	msg.ID = 2
	if err := b.processMedia(ctx, api, msg, "picture"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected lookup failure, got %v", err)
	}
	deleted, err := b.store.DeletedIDs(ctx, -123, []int{1, 2})
	if err != nil || len(deleted) != 0 {
		t.Fatalf("deleted=%v err=%v", deleted, err)
	}
}
