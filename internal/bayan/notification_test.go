package bayan

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/sleroq/bayan/internal/match"
	"github.com/sleroq/bayan/internal/storage"
)

func TestTemplateNotificationAndEvent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bayan.db")
	store, err := storage.New(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	b := bayanBot{store: store}
	msg := &models.Message{ID: 42, Chat: models.Chat{ID: -1000000000123}, From: &models.User{ID: 7}}
	hit := &storage.SimilarMessage{
		Msg:    &storage.Message{ID: 11, ChatID: int(msg.Chat.ID)},
		Result: match.Result{Kind: match.Related, Distance: 4},
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bottest/sendMessage" || r.FormValue("text") != `<a href="https://t.me/c/123/11">Похоже</a>` ||
			r.FormValue("parse_mode") != "HTML" || r.FormValue("disable_notification") != "true" || r.FormValue("link_preview_options") != `{"is_disabled":true}` {
			t.Errorf("unexpected notification: %s %s", r.URL.Path, r.FormValue("text"))
		}
		_, _ = fmt.Fprint(w, `{"ok":true,"result":{"message_id":43}}`)
	}))
	t.Cleanup(server.Close)
	api, err := bot.New("test", bot.WithSkipGetMe(), bot.WithServerURL(server.URL))
	if err != nil {
		t.Fatal(err)
	}
	if err := b.saveMatch(t.Context(), api, msg, hit); err != nil {
		t.Fatal(err)
	}

	checkRelatedEvent(t, path, msg)
}

func TestMessageURL(t *testing.T) {
	for _, tc := range []struct {
		chatID int
		want   string
	}{
		{-1000000000123, "https://t.me/c/123/42"},
		{-1000000000000, "https://t.me/c/0/42"},
		{-999999999999, ""},
		{-123, ""},
		{42, ""},
	} {
		msg := &storage.Message{ID: 42, ChatID: tc.chatID}
		if got := messageURL(msg); got != tc.want {
			t.Errorf("chat %d: got %q, want %q", tc.chatID, got, tc.want)
		}
		if tc.want == "" && messageLink(msg, "Баян") != "Баян" {
			t.Errorf("unexpected link for chat %d", tc.chatID)
		}
	}
}

func checkRelatedEvent(t *testing.T, path string, msg *models.Message) {
	t.Helper()
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var kind string
	var sender, original, distance int
	row := db.QueryRow(`select kind,userId,matchedMessageId,distance
 from bayan_events where chatId=? and messageId=?`, msg.Chat.ID, msg.ID)
	if err := row.Scan(&kind, &sender, &original, &distance); err != nil {
		t.Fatal(err)
	}
	if kind != "related" || sender != 7 || original != 11 || distance != 4 {
		t.Errorf("unexpected event: %q, sender %d, original %d, distance %d", kind, sender, original, distance)
	}
}
