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

	const user = `1. <a href="tg://user?id=7">Аня &amp; Ко</a> — `
	const post = "\n\n<b>Самые повторяемые посты:</b>\n" + `1. <a href="https://t.me/c/123/11">№11</a> — `
	const index = "\n\nВсего в индексе: картинок — 11, видео — 11"
	const all = user + "13.6% (3/22)" + post + "3" + index
	const month = user + "9.5% (2/21)" + post + "2" + index
	const week = user + "5% (1/20)" + post + "1" + index
	const empty = "Для рейтинга нужно от 20 медиапостов и хотя бы один баян за период."

	for _, tc := range []struct {
		cmd       string
		chat      int64
		want      string
		ephemeral bool
	}{
		{"/stats", chatID, all, false},
		{"/stats month", chatID, month, true},
		{"/stats 30d", chatID, month, false},
		{"/stats week", chatID, week, false},
		{"/stats@bot", chatID, all, false},
		{"/stats@bayan 7d", chatID, week, false},
		{"/stats all", chatID, all, false},
		{"/stats", -123, empty + "\n\nВсего в индексе: картинок — 0, видео — 0", false},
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
			if text := statsReply(t, b, msg); text != tc.want {
				t.Errorf("got %q, want %q", text, tc.want)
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
	// Nineteen originals this week, plus one duplicate in each time window.
	duplicates := []int{1, 15, 60}
	for i := range 19 + len(duplicates) {
		days := 2
		if i < len(duplicates) {
			days = duplicates[i]
		}
		sent := time.Now().AddDate(0, 0, -days)
		_, err := db.Exec(`insert into messages(id,userId,chatId,sentDate,isVideo,pHash,dHash)
			values (?, 7, ?, ?, ?, x'', x'')`, 20+i, chatID, sent.Unix(), i%2)
		if err != nil {
			t.Fatal(err)
		}
		if i >= len(duplicates) {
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
