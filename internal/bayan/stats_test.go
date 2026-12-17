package bayan

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/sleroq/bayan/internal/storage"
	"go.uber.org/zap"
)

func TestStatsCmd(t *testing.T) {
	const chatID = -1000000000123
	path := filepath.Join(t.TempDir(), "stats.db")
	store, err := storage.New(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	seedStats(t, path, chatID)
	b := bayanBot{store: store, logger: zap.NewNop()}

	for _, tc := range []struct {
		cmd        string
		chat       int64
		period     string
		duplicates int
		ephemeral  bool
	}{
		{"/stats", chatID, "30 дней", 2, false},
		{"/stats month", chatID, "30 дней", 2, true},
		{"/stats 30d", chatID, "30 дней", 2, false},
		{"/stats week", chatID, "7 дней", 1, false},
		{"/stats@bot", chatID, "30 дней", 2, false},
		{"/stats@bayan 7d", chatID, "7 дней", 1, false},
		{"/stats all", chatID, "всё время", 3, false},
		{"/stats", -123, "30 дней", 0, false},
	} {
		t.Run(tc.cmd, func(t *testing.T) {
			msg := &models.Message{ID: 42, Text: tc.cmd, Chat: models.Chat{ID: tc.chat}, From: &models.User{ID: 7}}
			if tc.ephemeral {
				msg.ID = 0
				msg.EphemeralMessageID = 42
			}
			text := statsReply(t, &b, msg)
			for _, want := range []string{"Статистика за " + tc.period, fmt.Sprintf("баянов — %d", tc.duplicates)} {
				if !strings.Contains(text, want) {
					t.Errorf("missing %q in %q", want, text)
				}
			}
			if tc.duplicates == 0 {
				if text != "<b>Статистика за 30 дней</b>\nВсего в индексе: картинок — 0, видео — 0\nЗа период: баянов — 0, похожих — 0" {
					t.Errorf("unexpected empty stats: %s", text)
				}
			} else if !strings.Contains(text, "1. Аня &amp; Ко") || !strings.Contains(text, `<a href="https://t.me/c/123/11">Пост №11</a>`) {
				t.Errorf("unexpected ranking: %s", text)
			}
		})
	}
}

func TestStatsIgnoresLongerCommand(t *testing.T) {
	b := bayanBot{store: testStore(t), logger: zap.NewNop()}
	if reply := statsReply(t, &b, &models.Message{ID: 42, Text: "/statsfoo"}); reply != "" {
		t.Errorf("unexpected reply to /statsfoo: %q", reply)
	}
}

func seedStats(t *testing.T, path string, chatID int64) {
	t.Helper()
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	for i, days := range []int{1, 15, 60} {
		_, err := db.Exec(`insert into bayan_events(chatId,messageId,userId,matchedMessageId,distance,createdAt,kind)
			values (?, ?, 7, 11, 0, ?, 'duplicate')`, chatID, 20+i, time.Now().AddDate(0, 0, -days))
		if err != nil {
			t.Fatal(err)
		}
	}
}

func statsReply(t *testing.T, b *bayanBot, msg *models.Message) string {
	t.Helper()
	var text string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bottest/getChatMember":
			_, _ = fmt.Fprint(w, `{"ok":true,"result":{"status":"member","user":{"id":7,"first_name":"Аня & Ко"}}}`)
		case "/bottest/sendMessage":
			text = r.FormValue("text")
			reply, params := `{"message_id":42}`, ""
			if msg.EphemeralMessageID != 0 {
				reply, params = `{"ephemeral_message_id":42}`, `{"receiver_user_id":7}`
			}
			if r.FormValue("reply_parameters") != reply || r.FormValue("ephemeral_message_parameters") != params || r.FormValue("parse_mode") != "HTML" {
				t.Errorf("unexpected reply parameters: %v", r.Form)
			}
			_, _ = fmt.Fprint(w, `{"ok":true,"result":{"message_id":43}}`)
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)
	api, err := bot.New("test", bot.WithSkipGetMe(), bot.WithServerURL(server.URL),
		bot.WithNotAsyncHandlers(), commandHandler("stats", b.statsCmd))
	if err != nil {
		t.Fatal(err)
	}
	api.ProcessUpdate(t.Context(), &models.Update{Message: msg})
	server.Close()
	return text
}
