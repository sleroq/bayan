package bayan

import (
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/sleroq/bayan/internal/match"
	"github.com/sleroq/bayan/internal/storage"
	"go.uber.org/zap"
)

func ephemeralServer(t *testing.T, calls *[]string) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		*calls = append(*calls, r.URL.Path)
		mu.Unlock()
		switch r.URL.Path {
		case "/bottest/sendMessage":
			if r.FormValue("ephemeral_message_parameters") != `{"receiver_user_id":7}` || r.FormValue("reply_parameters") != `{"ephemeral_message_id":42}` {
				t.Errorf("unexpected reply: %v", r.Form)
			}
			_, _ = fmt.Fprint(w, `{"ok":true,"result":{"ephemeral_message_id":51}}`)
		case "/bottest/editEphemeralMessageText":
			if r.FormValue("receiver_user_id") != "7" || r.FormValue("ephemeral_message_id") != "51" || r.FormValue("text") != "Не удалось сравнить" {
				t.Errorf("unexpected edit: %v", r.Form)
			}
			_, _ = fmt.Fprint(w, `{"ok":true,"result":true}`)
		default:
			t.Errorf("unexpected call %s", r.URL.Path)
		}
	}))
}

func TestEphemeralCompare(t *testing.T) {
	var calls []string
	server := ephemeralServer(t, &calls)
	defer server.Close()
	api, err := bot.New("test", bot.WithSkipGetMe(), bot.WithServerURL(server.URL))
	if err != nil {
		t.Fatal(err)
	}
	b := bayanBot{logger: zap.NewNop(), store: testStore(t)}
	msg := &models.Message{Chat: models.Chat{ID: -123}, From: &models.User{ID: 7}, EphemeralMessageID: 42}
	b.compareCmd(t.Context(), api, &models.Update{Message: msg})
	msg.ReplyToMessage = &models.Message{Video: &models.Video{FileSize: 30 << 20}}
	b.compareCmd(t.Context(), api, &models.Update{Message: msg})
	server.Close()
	if strings.Join(calls, ",") != "/bottest/sendMessage,/bottest/sendMessage,/bottest/editEphemeralMessageText" {
		t.Fatalf("unexpected calls: %v", calls)
	}
}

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

	b := bayanBot{showSimilarity: true, store: testStore(t), logger: zap.NewNop()}
	if err := b.replyResults(t.Context(), api, msg, replyID{}, results{hits: hits}); err != nil {
		t.Fatal(err)
	}
	if err := b.replyResults(t.Context(), api, msg, replyID{}, results{}); err != nil {
		t.Fatal(err)
	}

	server.Close()
	slices.Sort(lookups)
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
	var mu sync.Mutex
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bottest/getChatMember":
			id := r.FormValue("user_id")
			mu.Lock()
			*lookups = append(*lookups, id)
			mu.Unlock()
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
	suffixes := []string{" — Визуально похоже", "", " — Тот же шаблон"}
	for i, row := range rows[1:] {
		want := fmt.Sprintf(`<a href="%s">%02d.03.2024</a> · %s%s (расстояние: %d)`,
			messageURL(hits[i].Msg), i+1, names[i%2], suffixes[i%3], i)
		if row != want {
			t.Errorf("row %d: got %q, want %q", i, row, want)
		}
	}
}

func TestSenderNamesParallelAndCached(t *testing.T) {
	var calls atomic.Int32
	bothStarted := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 2 {
			close(bothStarted)
		}
		select {
		case <-bothStarted:
		case <-r.Context().Done():
			return
		}
		id := r.FormValue("user_id")
		_, _ = fmt.Fprintf(w, `{"ok":true,"result":{"status":"member","user":{"id":%s,"first_name":"User %s"}}}`, id, id)
	}))
	t.Cleanup(server.Close)
	api, err := bot.New("test", bot.WithSkipGetMe(), bot.WithServerURL(server.URL))
	if err != nil {
		t.Fatal(err)
	}
	var b bayanBot
	for range 2 {
		names := b.senderNames(t.Context(), api, -1, []int{7, 8, 7})
		if calls.Load() != 2 || !maps.Equal(names, map[int]string{7: "User 7", 8: "User 8"}) {
			t.Fatalf("expected two parallel lookups and cached names, got %d calls, %v", calls.Load(), names)
		}
	}
	key := senderKey{-1, 7}
	entry := b.senders.entries[key]
	entry.expires = time.Now().Add(-time.Minute)
	b.senders.entries[key] = entry
	b.senderNames(t.Context(), api, -1, []int{7, 8})
	if calls.Load() != 3 {
		t.Fatalf("expected one expired entry, got %d calls", calls.Load())
	}
	b.senderNames(t.Context(), api, -2, []int{7})
	if calls.Load() != 4 {
		t.Fatalf("expected separate cache per chat, got %d calls", calls.Load())
	}
}
