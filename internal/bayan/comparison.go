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
)

func (b *bayanBot) replyComparison(ctx context.Context, api *bot.Bot, msg *models.Message, pendingID int, similar []*storage.SimilarMessage) error {
	var text strings.Builder
	shown := min(len(similar), 10)
	if shown == 0 {
		text.WriteString("Похожих постов не видел")
	} else if shown < len(similar) {
		fmt.Fprintf(&text, "Показано %d из %d:\n", shown, len(similar))
	}

	ids := make([]int, shown)
	for i, hit := range similar[:shown] {
		ids[i] = hit.Msg.UserID
	}
	names := b.senderNames(ctx, api, msg.Chat.ID, ids)
	for _, hit := range similar[:shown] {
		m := hit.Msg
		name := names[m.UserID]

		label := "Визуально похоже"
		switch hit.Kind {
		case match.Duplicate:
			label = "Баян"
		case match.Related:
			label = "Тот же шаблон"
		}
		fmt.Fprintf(&text, "%s · %s — %s",
			messageLink(m, m.SentDate.Format("02.01.2006")), html.EscapeString(name), label)
		if b.showSimilarity {
			fmt.Fprintf(&text, " (расстояние: %d)", hit.Distance)
		}
		text.WriteByte('\n')
	}

	result := strings.TrimSuffix(text.String(), "\n")
	if pendingID != 0 {
		return b.editComparison(ctx, api, msg, pendingID, result)
	}
	_, err := b.sendComparison(ctx, api, msg, result)
	return err
}

// Telegram allows only 15 seconds to reply to an ephemeral command.
func (b *bayanBot) acknowledgeComparison(ctx context.Context, api *bot.Bot, msg *models.Message) (int, error) {
	if msg.EphemeralMessageID == 0 {
		return 0, nil
	}
	pending, err := b.sendComparison(ctx, api, msg, "Сравниваю…")
	if err != nil {
		return 0, err
	}
	if pending.EphemeralMessageID == 0 {
		return 0, fmt.Errorf("missing ephemeral comparison reply ID")
	}
	return pending.EphemeralMessageID, nil
}

func (b *bayanBot) sendComparison(ctx context.Context, api *bot.Bot, msg *models.Message, text string) (*models.Message, error) {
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
	if msg.EphemeralMessageID != 0 {
		params.EphemeralMessageParameters = &models.EphemeralMessageParameters{ReceiverUserID: msg.From.ID}
		params.ReplyParameters = &models.ReplyParameters{EphemeralMessageID: msg.EphemeralMessageID}
	}
	return api.SendMessage(ctx, params)
}

func (b *bayanBot) editComparison(ctx context.Context, api *bot.Bot, msg *models.Message, pendingID int, text string) error {
	ctx, done := b.stage(ctx, "reply")
	defer done()
	_, err := api.EditEphemeralMessageText(ctx, &bot.EditEphemeralMessageTextParams{
		ChatID:             msg.Chat.ID,
		ReceiverUserID:     msg.From.ID,
		EphemeralMessageID: pendingID,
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
