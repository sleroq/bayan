package bayan

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/sleroq/bayan/internal/storage"
)

const (
	pageSize   = 10
	pagePrefix = "page:"
)

type replyID struct {
	chatID    int64
	messageID int
	receiver  int64 // Only set for ephemeral replies.
}

type results struct {
	hits  []*storage.SimilarMessage
	stats *storage.ChatStats
}

func (r results) count() int {
	if r.stats != nil {
		return len(r.stats.TopUsers)
	}
	return len(r.hits)
}

// Keep immutable snapshots for recent interactive replies. Button presses don't
// repeat a media scan or change the time window of a ranking.
type pageCache struct {
	mu      sync.Mutex
	next    int
	entries [256]struct {
		id   replyID
		data results
	}
}

func (c *pageCache) put(id replyID, data results) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[c.next].id = id
	c.entries[c.next].data = data
	c.next = (c.next + 1) % len(c.entries)
}

func (c *pageCache) get(id replyID) (results, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, entry := range c.entries {
		if entry.id == id {
			return entry.data, true
		}
	}
	return results{}, false
}

type page struct {
	offset  int
	reverse bool
}

func (p page) keyboard(data results) *models.InlineKeyboardMarkup {
	var row []models.InlineKeyboardButton
	add := func(label string, offset int, reverse bool) {
		prefix := pagePrefix
		if reverse {
			prefix += "r"
		}
		row = append(row, models.InlineKeyboardButton{Text: label, CallbackData: prefix + strconv.Itoa(offset)})
	}
	if p.offset > 0 {
		add("←", p.offset-pageSize, p.reverse)
	}
	if data.stats != nil && data.count() > 1 {
		add("⇅", 0, !p.reverse)
	}
	if p.offset+pageSize < data.count() {
		add("→", p.offset+pageSize, p.reverse)
	}
	if len(row) == 0 {
		return nil
	}
	return &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{row}}
}

func (b *bayanBot) pageText(ctx context.Context, api *bot.Bot, chatID int64, data results, p page) string {
	if data.stats != nil {
		return b.statsText(ctx, api, chatID, *data.stats, p)
	}
	return b.comparisonText(ctx, api, chatID, data.hits, p.offset)
}

func (b *bayanBot) replyResults(ctx context.Context, api *bot.Bot, msg *models.Message, id replyID, data results) error {
	first := page{}
	text := b.pageText(ctx, api, msg.Chat.ID, data, first)
	keyboard := first.keyboard(data)
	var err error
	if id.messageID == 0 {
		id, err = b.sendReply(ctx, api, msg, text, keyboard)
	} else {
		err = b.editReply(ctx, api, id, text, keyboard)
	}
	if err != nil {
		return err
	}
	if keyboard != nil {
		b.pages.put(id, data)
	}
	return nil
}

func (b *bayanBot) pageCallback(ctx context.Context, api *bot.Bot, update *models.Update) {
	b.handleUpdate(ctx, "page", func(ctx context.Context) error {
		return b.changePage(ctx, api, update.CallbackQuery)
	})
}

func (b *bayanBot) changePage(ctx context.Context, api *bot.Bot, q *models.CallbackQuery) error {
	id, data, p, ok := b.lookupPage(q)
	answer := &bot.AnswerCallbackQueryParams{CallbackQueryID: q.ID}
	if !ok {
		answer.Text = "Результаты недоступны. Повтори команду."
	}
	_, err := api.AnswerCallbackQuery(ctx, answer)
	if !ok {
		return err
	}
	text := b.pageText(ctx, api, id.chatID, data, p)
	return errors.Join(err, b.editReply(ctx, api, id, text, p.keyboard(data)))
}

func (b *bayanBot) lookupPage(q *models.CallbackQuery) (replyID, results, page, bool) {
	msg := q.Message.Message
	if msg == nil {
		return replyID{}, results{}, page{}, false
	}
	id := replyID{chatID: msg.Chat.ID, messageID: msg.ID}
	if msg.EphemeralMessageID != 0 {
		id.messageID = msg.EphemeralMessageID
		id.receiver = q.From.ID
	}
	data, ok := b.pages.get(id)
	number, reverse := strings.CutPrefix(strings.TrimPrefix(q.Data, pagePrefix), "r")
	offset, err := strconv.Atoi(number)
	if !ok || err != nil || offset < 0 || offset >= data.count() || offset%pageSize != 0 || (reverse && data.stats == nil) {
		return replyID{}, results{}, page{}, false
	}
	return id, data, page{offset: offset, reverse: reverse}, true
}
