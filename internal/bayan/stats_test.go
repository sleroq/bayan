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
	b := seedStats(t, chatID)

	for _, tc := range []struct {
		cmd        string
		chat       int64
		period     string
		duplicates int
		ephemeral  bool
	}{
		{"/stats", chatID, "всё время", 3, false},
		{"/stats month", chatID, "30 дней", 2, true},
		{"/stats 30d", chatID, "30 дней", 2, false},
		{"/stats week", chatID, "7 дней", 1, false},
		{"/stats@bot", chatID, "всё время", 3, false},
		{"/stats@bayan 7d", chatID, "7 дней", 1, false},
		{"/stats all", chatID, "всё время", 3, false},
		{"/stats", -123, "всё время", 0, false},
	} {
		t.Run(tc.cmd, func(t *testing.T) {
			msg := &models.Message{
				ID: 42, Text: tc.cmd, Chat: models.Chat{ID: tc.chat},
				From: &models.User{ID: 8, FirstName: "Олег"},
			}
			if tc.ephemeral {
				msg.ID = 0
				msg.EphemeralMessageID = 42
			}
			text := statsReply(t, b, msg)
			want := fmt.Sprintf("За %s: баянов — %d", tc.period, tc.duplicates)
			if !strings.Contains(text, want) {
				t.Errorf("missing %q in %q", want, text)
			}
			if tc.duplicates == 0 {
				if text != "За всё время: баянов — 0, похожих — 0\nВсего в индексе: картинок — 0, видео — 0" {
					t.Errorf("unexpected empty stats: %s", text)
				}
				return
			}
			rate := map[int]string{1: "20% (1/5)", 2: "33.3% (2/6)", 3: "42.9% (3/7)"}
			if !strings.HasPrefix(text, `1. <a href="tg://user?id=7">Аня &amp; Ко</a> — `+rate[tc.duplicates]+"\n") ||
				!strings.Contains(text, `<a href="https://t.me/c/123/11">Пост №11</a>`) {
				t.Errorf("unexpected ranking: %s", text)
			}
		})
	}

}

func TestStatsRefreshesCachedName(t *testing.T) {
	const chatID = -1000000000123
	b := seedStats(t, chatID)
	b.senders.put(senderKey{chatID, 7}, "Аня")
	msg := &models.Message{
		ID: 43, Text: "/stats", Chat: models.Chat{ID: chatID},
		From: &models.User{ID: 7, FirstName: "Анна"},
	}
	if text := statsReply(t, b, msg); !strings.HasPrefix(text, `1. <a href="tg://user?id=7">Анна</a>`) {
		t.Errorf("expected updated sender name: %s", text)
	}
}

func TestStatsIgnoresLongerCommand(t *testing.T) {
	b := bayanBot{store: testStore(t), logger: zap.NewNop()}
	if reply := statsReply(t, &b, &models.Message{ID: 42, Text: "/statsfoo"}); reply != "" {
		t.Errorf("unexpected reply to /statsfoo: %q", reply)
	}
}

func seedStats(t *testing.T, chatID int64) *bayanBot {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stats.db")
	store, err := storage.New(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	// Four original posts this week, plus one duplicate in each time window.
	for i, days := range []int{2, 3, 4, 5, 1, 15, 60} {
		sent := time.Now().AddDate(0, 0, -days)
		_, err := db.Exec(`insert into messages(id,userId,chatId,sentDate,isVideo,pHash,dHash)
			values (?, 7, ?, ?, ?, x'', x'')`, 20+i, chatID, sent.Unix(), i%2)
		if err != nil {
			t.Fatal(err)
		}
		if i < 4 {
			continue
		}
		_, err = db.Exec(`insert into bayan_events(chatId,messageId,userId,matchedMessageId,distance,createdAt,kind)
			values (?, ?, 7, 11, 0, ?, 'duplicate')`, chatID, 20+i, sent)
		if err != nil {
			t.Fatal(err)
		}
	}
	return &bayanBot{store: store, logger: zap.NewNop()}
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
			reply, params := fmt.Sprintf(`{"message_id":%d}`, msg.ID), ""
			if msg.EphemeralMessageID != 0 {
				reply, params = `{"ephemeral_message_id":42}`, `{"receiver_user_id":8}`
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
		bot.WithNotAsyncHandlers(), bot.WithMiddlewares(b.rememberSender), commandHandler("stats", b.statsCmd))
	if err != nil {
		t.Fatal(err)
	}
	api.ProcessUpdate(t.Context(), &models.Update{Message: msg})
	server.Close()
	return text
}
