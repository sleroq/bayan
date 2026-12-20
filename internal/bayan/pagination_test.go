package bayan

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/sleroq/bayan/internal/storage"
	"go.uber.org/zap"
)

type pageResponse struct{ text, markup string }

func checkPageTarget(t *testing.T, r *http.Request) {
	t.Helper()
	switch r.URL.Path {
	case "/bottest/sendMessage":
		if r.FormValue("reply_parameters") != `{"message_id":42}` {
			t.Errorf("unexpected send: %v", r.Form)
		}
	case "/bottest/editMessageText":
		if r.FormValue("message_id") != "43" {
			t.Errorf("wrong reply: %v", r.Form)
		}
	case "/bottest/editEphemeralMessageText":
		if r.FormValue("ephemeral_message_id") != "51" || r.FormValue("receiver_user_id") != "7" {
			t.Errorf("wrong ephemeral reply: %v", r.Form)
		}
	default:
		t.Errorf("unexpected API call %s", r.URL.Path)
	}
}

func (got pageResponse) check(t *testing.T, buttons, contains string) map[string]string {
	t.Helper()
	if !strings.Contains(got.text, contains) {
		t.Errorf("missing %q in %q", contains, got.text)
	}
	var keyboard models.InlineKeyboardMarkup
	if err := json.Unmarshal([]byte(got.markup), &keyboard); err != nil || len(keyboard.InlineKeyboard) != 1 {
		t.Fatalf("expected one row, got %q", got.markup)
	}
	var labels string
	data := make(map[string]string)
	for _, button := range keyboard.InlineKeyboard[0] {
		labels += button.Text
		data[button.Text] = button.CallbackData
	}
	if labels != buttons {
		t.Fatalf("buttons %q, want %q", labels, buttons)
	}
	return data
}

func pageAPI(t *testing.T, b *bayanBot) (*bot.Bot, <-chan pageResponse) {
	t.Helper()
	replies := make(chan pageResponse, 3)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bottest/answerCallbackQuery" {
			if r.FormValue("callback_query_id") != "click" {
				t.Errorf("unexpected callback: %v", r.Form)
			}
			replies <- pageResponse{text: r.FormValue("text")}
			_, _ = fmt.Fprint(w, `{"ok":true,"result":true}`)
			return
		}

		checkPageTarget(t, r)
		if r.FormValue("chat_id") != "-1000000000123" || r.FormValue("parse_mode") != "HTML" || r.FormValue("link_preview_options") != `{"is_disabled":true}` {
			t.Errorf("unexpected edit options: %v", r.Form)
		}
		replies <- pageResponse{r.FormValue("text"), r.FormValue("reply_markup")}
		if r.URL.Path == "/bottest/editEphemeralMessageText" {
			_, _ = fmt.Fprint(w, `{"ok":true,"result":true}`)
		} else {
			_, _ = fmt.Fprint(w, `{"ok":true,"result":{"message_id":43}}`)
		}
	}))
	t.Cleanup(server.Close)
	api, err := bot.New("test", bot.WithSkipGetMe(), bot.WithServerURL(server.URL), bot.WithNotAsyncHandlers(),
		bot.WithCallbackQueryDataHandler(pagePrefix, bot.MatchTypePrefix, b.pageCallback))
	if err != nil {
		t.Fatal(err)
	}
	return api, replies
}

func TestPageButtons(t *testing.T) {
	const chatID = -1000000000123
	b := bayanBot{logger: zap.NewNop(), store: testStore(t)}
	var hits []*storage.SimilarMessage
	stats := storage.ChatStats{Pictures: 420, TopPosts: []storage.MatchedPostStat{{MessageID: 8, Count: 3}}}
	for i := 1; i <= 21; i++ {
		b.senders.put(senderKey{chatID, i}, fmt.Sprintf("User %d", i))
		hits = append(hits, &storage.SimilarMessage{Msg: &storage.Message{ChatID: chatID, ID: i, UserID: i}})
		stats.TopUsers = append(stats.TopUsers, storage.UserStat{UserID: i, Duplicates: 22 - i, Posts: 30})
	}

	api, replies := pageAPI(t, &b)
	msg := &models.Message{ID: 42, Chat: models.Chat{ID: chatID}, From: &models.User{ID: 7}}
	reply := &models.Message{ID: 43, Chat: msg.Chat}
	press := func(data string) {
		t.Helper()
		api.ProcessUpdate(t.Context(), &models.Update{CallbackQuery: &models.CallbackQuery{
			ID: "click", From: *msg.From, Message: models.MaybeInaccessibleMessage{Message: reply}, Data: data,
		}})
		if len(replies) != 2 || <-replies != (pageResponse{}) {
			t.Fatalf("expected callback acknowledgement and edit for %q", data)
		}
	}
	check := func(buttons, contains string) map[string]string {
		t.Helper()
		if len(replies) != 1 {
			t.Fatalf("expected one reply, got %d", len(replies))
		}
		return (<-replies).check(t, buttons, contains)
	}

	if err := b.replyResults(t.Context(), api, msg, replyID{}, results{hits: hits[:14]}); err != nil {
		t.Fatal(err)
	}
	buttons := check("→", "Показано 10 из 14:")
	press(buttons["→"])
	buttons = check("←", "Показано 11–14 из 14:")
	press(buttons["←"])
	check("→", "Показано 10 из 14:")

	msg.ID, msg.EphemeralMessageID = 0, 42
	reply.ID, reply.EphemeralMessageID = 0, 51
	pending := replyID{chatID: chatID, messageID: 51, receiver: 7}
	if err := b.replyResults(t.Context(), api, msg, pending, results{stats: &stats}); err != nil {
		t.Fatal(err)
	}
	buttons = check("⇅→", "User 1</a> — 70%")
	for _, step := range []struct{ click, row, contains string }{
		{"→", "←⇅→", `11. <a href="tg://user?id=11">`},
		{"⇅", "⇅→", "User 21</a> — 3.3%"},
		{"→", "←⇅→", `20. <a href="tg://user?id=2">`},
		{"→", "←⇅", "User 1</a> — 70% (21/30)" + formatTotals(chatID, stats)},
		{"⇅", "⇅→", "User 1</a> — 70%"},
	} {
		press(buttons[step.click])
		buttons = check(step.row, step.contains)
	}
}
