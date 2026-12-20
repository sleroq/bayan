package bayan

import (
	"context"
	"fmt"
	"html"
	"strings"
	"sync"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/sleroq/bayan/internal/match"
	"github.com/sleroq/bayan/internal/storage"
	"go.uber.org/zap"
)

func (b *bayanBot) comparisonText(ctx context.Context, api *bot.Bot, chatID int64, hits []*storage.SimilarMessage, offset int) string {
	if len(hits) == 0 {
		return "Похожих постов не видел"
	}
	var text strings.Builder
	end := min(offset+pageSize, len(hits))
	if len(hits) > pageSize {
		text.WriteString("Показано ")
		if offset > 0 && end > offset+1 {
			fmt.Fprintf(&text, "%d–", offset+1)
		}
		fmt.Fprintf(&text, "%d из %d:\n", end, len(hits))
	}
	hits = hits[offset:end]
	ids := make([]int, len(hits))
	for i, hit := range hits {
		ids[i] = hit.Msg.UserID
	}
	names := b.senderNames(ctx, api, chatID, ids)
	lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	deleted, err := b.deletedIDs(lookupCtx, chatID, hits)
	if err != nil {
		b.logger.Warn("checking comparison sources", zap.Error(err))
	}
	for _, hit := range hits {
		b.writeComparison(&text, hit, names[hit.Msg.UserID], deleted[hit.Msg.ID])
	}
	return strings.TrimSuffix(text.String(), "\n")
}

func (b *bayanBot) writeComparison(text *strings.Builder, hit *storage.SimilarMessage, name string, deleted bool) {
	m := hit.Msg
	date := m.SentDate.Format("02.01.2006")
	if deleted {
		date += " (deleted)"
	} else {
		date = messageLink(m, date)
	}
	fmt.Fprintf(text, "%s · %s", date, html.EscapeString(name))
	switch hit.Kind {
	case match.Similar:
		text.WriteString(" — Визуально похоже")
	case match.Related:
		text.WriteString(" — Тот же шаблон")
	}
	if b.showSimilarity {
		fmt.Fprintf(text, " (расстояние: %d)", hit.Distance)
	}
	text.WriteByte('\n')
}

// Telegram allows only 15 seconds to reply to an ephemeral command.
func (b *bayanBot) acknowledgeComparison(ctx context.Context, api *bot.Bot, msg *models.Message) (replyID, error) {
	if msg.EphemeralMessageID == 0 {
		return replyID{}, nil
	}
	return b.sendReply(ctx, api, msg, "Сравниваю…", nil)
}

func (b *bayanBot) sendReply(ctx context.Context, api *bot.Bot, msg *models.Message, text string, keyboard *models.InlineKeyboardMarkup) (replyID, error) {
	ctx, done := b.stage(ctx, "reply")
	defer done()
	params := &bot.SendMessageParams{
		ChatID:              msg.Chat.ID,
		Text:                text,
		ParseMode:           models.ParseModeHTML,
		ReplyParameters:     &models.ReplyParameters{MessageID: msg.ID},
		LinkPreviewOptions:  &models.LinkPreviewOptions{IsDisabled: new(true)},
		DisableNotification: true,
	}
	if keyboard != nil {
		params.ReplyMarkup = keyboard
	}
	if msg.EphemeralMessageID != 0 {
		params.EphemeralMessageParameters = &models.EphemeralMessageParameters{ReceiverUserID: msg.From.ID}
		params.ReplyParameters = &models.ReplyParameters{EphemeralMessageID: msg.EphemeralMessageID}
	}
	reply, err := api.SendMessage(ctx, params)
	if err != nil {
		return replyID{}, err
	}
	id := replyID{chatID: msg.Chat.ID, messageID: reply.ID}
	if msg.EphemeralMessageID != 0 {
		if reply.EphemeralMessageID == 0 {
			return replyID{}, fmt.Errorf("missing ephemeral reply ID")
		}
		id.messageID = reply.EphemeralMessageID
		id.receiver = msg.From.ID
	}
	return id, nil
}

func (b *bayanBot) editReply(ctx context.Context, api *bot.Bot, id replyID, text string, keyboard *models.InlineKeyboardMarkup) error {
	ctx, done := b.stage(ctx, "reply")
	defer done()
	if id.receiver == 0 {
		_, err := api.EditMessageText(ctx, &bot.EditMessageTextParams{
			ChatID:             id.chatID,
			MessageID:          id.messageID,
			Text:               text,
			ParseMode:          models.ParseModeHTML,
			LinkPreviewOptions: &models.LinkPreviewOptions{IsDisabled: new(true)},
			ReplyMarkup:        keyboard,
		})
		return err
	}
	_, err := api.EditEphemeralMessageText(ctx, &bot.EditEphemeralMessageTextParams{
		ChatID:             id.chatID,
		ReceiverUserID:     id.receiver,
		EphemeralMessageID: id.messageID,
		ReplyMarkup:        keyboard,
		Text:               text,
		ParseMode:          models.ParseModeHTML,
		LinkPreviewOptions: &models.LinkPreviewOptions{IsDisabled: new(true)},
	})
	return err
}

func memberUser(member *models.ChatMember) *models.User {
	switch member.Type {
	case models.ChatMemberTypeOwner:
		return member.Owner.User
	case models.ChatMemberTypeAdministrator:
		return &member.Administrator.User
	case models.ChatMemberTypeMember:
		return member.Member.User
	case models.ChatMemberTypeRestricted:
		return member.Restricted.User
	case models.ChatMemberTypeLeft:
		return member.Left.User
	case models.ChatMemberTypeBanned:
		return member.Banned.User
	}

	return nil
}

type senderKey struct {
	chatID int64
	userID int
}

type cachedSender struct {
	name    string
	expires time.Time
}

type senderCache struct {
	mu      sync.Mutex
	entries map[senderKey]cachedSender
}

func (c *senderCache) get(key senderKey) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.entries[key]
	if time.Now().Before(entry.expires) {
		return entry.name
	}
	return ""
}

func (c *senderCache) put(key senderKey, name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[senderKey]cachedSender)
	}
	c.entries[key] = cachedSender{name, time.Now().Add(time.Hour)}
	if len(c.entries) > 2000 {
		oldest := key
		for k, entry := range c.entries {
			if entry.expires.Before(c.entries[oldest].expires) {
				oldest = k
			}
		}
		delete(c.entries, oldest)
	}
}

func (b *bayanBot) senderNames(ctx context.Context, api *bot.Bot, chatID int64, ids []int) map[int]string {
	ctx, done := b.stage(ctx, "sender_lookup")
	defer done()
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	names := make(map[int]string, len(ids))
	var missing []int
	for _, id := range ids {
		if _, ok := names[id]; ok {
			continue
		}
		names[id] = b.senders.get(senderKey{chatID, id})
		if names[id] == "" {
			missing = append(missing, id)
		}
	}

	var wg sync.WaitGroup
	var mu sync.Mutex
	for _, id := range missing {
		wg.Go(func() {
			name := lookupSender(ctx, api, chatID, id)
			if name != "" {
				b.senders.put(senderKey{chatID, id}, name)
			} else {
				name = fmt.Sprintf("ID %d", id)
			}
			mu.Lock()
			names[id] = name
			mu.Unlock()
		})
	}
	wg.Wait()
	return names
}

func (b *bayanBot) rememberSender(next bot.HandlerFunc) bot.HandlerFunc {
	return func(ctx context.Context, api *bot.Bot, update *models.Update) {
		if msg := update.Message; msg != nil && msg.From != nil && msg.SenderChat == nil {
			b.senders.put(senderKey{msg.Chat.ID, int(msg.From.ID)}, senderName(msg.From))
		}
		next(ctx, api, update)
	}
}

func lookupSender(ctx context.Context, api *bot.Bot, chatID int64, id int) string {
	member, err := api.GetChatMember(ctx, &bot.GetChatMemberParams{ChatID: chatID, UserID: int64(id)})
	if err != nil || member == nil {
		return ""
	}

	user := memberUser(member)
	if user == nil {
		return ""
	}
	return senderName(user)
}

func senderName(user *models.User) string {
	name := strings.Join(strings.Fields(user.FirstName+" "+user.LastName), " ")
	// Ten rows still fit Telegram's 4096-character limit even with all emoji.
	return fmt.Sprintf("%.128s", strings.ReplaceAll(name, "@", "＠"))
}
