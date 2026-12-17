package bayan

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/sleroq/bayan/internal/match"
	"github.com/sleroq/bayan/internal/storage"
)

func TestReplyComparison(t *testing.T) {
	const chatID = -1000000000123
	msg := &models.Message{ID: 42, Chat: models.Chat{ID: chatID}}

	var hits []*storage.SimilarMessage
	kinds := []match.Kind{match.Similar, match.Duplicate, match.Related}
	for i := range 11 {
		hits = append(hits, &storage.SimilarMessage{
			Msg:    &storage.Message{ID: 100 - i, ChatID: chatID, UserID: 7 + i%2, SentDate: time.Date(2024, 3, i+1, 0, 0, 0, 0, time.UTC)},
			Result: match.Result{Kind: kinds[i%3], Distance: i},
		})
	}
	hits[10].Msg.UserID = 9

	var lookups, replies []string
	server := comparisonServer(t, &lookups, &replies)
	t.Cleanup(server.Close)
	api, err := bot.New("test", bot.WithSkipGetMe(), bot.WithServerURL(server.URL))
	if err != nil {
		t.Fatal(err)
	}

	b := bayanBot{showSimilarity: true}
	if err := b.replyComparison(t.Context(), api, msg, hits); err != nil {
		t.Fatal(err)
	}
	if err := b.replyComparison(t.Context(), api, msg, nil); err != nil {
		t.Fatal(err)
	}

	server.Close()
	if strings.Join(lookups, ",") != "7,8" {
		t.Errorf("unexpected sender lookups: %v", lookups)
	}
	if len(replies) != 2 || replies[1] != "Похожих постов не видел" {
		t.Fatalf("unexpected replies: %v", replies)
	}

	checkComparisonRows(t, replies[0], hits)
}

func comparisonServer(t *testing.T, lookups, replies *[]string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bottest/getChatMember":
			id := r.FormValue("user_id")
			*lookups = append(*lookups, id)
			if id == "7" {
				_, _ = fmt.Fprint(w, `{"ok":true,"result":{"status":"administrator",
					"user":{"id":7,"first_name":"Аня <&>","last_name":"Иванова"}}}`)
			} else {
				_, _ = fmt.Fprint(w, `{"ok":false,"error_code":400,"description":"user not found"}`)
			}
		case "/bottest/sendMessage":
			*replies = append(*replies, r.FormValue("text"))
			if r.FormValue("parse_mode") != "HTML" || r.FormValue("link_preview_options") != `{"is_disabled":true}` || r.FormValue("disable_notification") != "true" {
				t.Errorf("unexpected send options: %v", r.Form)
			}
			_, _ = fmt.Fprint(w, `{"ok":true,"result":{"message_id":43}}`)
		default:
			t.Errorf("unexpected API call %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))

}

func checkComparisonRows(t *testing.T, text string, hits []*storage.SimilarMessage) {
	t.Helper()
	rows := strings.Split(text, "\n")
	if len(rows) != 11 || rows[0] != "Показано 10 из 11:" {
		t.Fatalf("unexpected result count: %s", text)
	}
	names := []string{"Аня &lt;&amp;&gt; Иванова", "ID 8"}
	labels := []string{"Визуально похоже", "Баян", "Тот же шаблон"}
	for i, row := range rows[1:] {
		want := fmt.Sprintf(`<a href="%s">%02d.03.2024</a> · %s — %s (расстояние: %d)`,
			messageURL(hits[i].Msg), i+1, names[i%2], labels[i%3], i)
		if row != want {
			t.Errorf("row %d: got %q, want %q", i, row, want)
		}
	}
}
