package bayan

import (
	"context"
	"fmt"
	"html"
	"strings"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/sleroq/bayan/internal/match"
	"github.com/sleroq/bayan/internal/storage"
)

func (b *bayanBot) replyComparison(ctx context.Context, api *bot.Bot, msg *models.Message, similar []*storage.SimilarMessage) error {
	lookupCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	names := make(map[int]string)
	var text strings.Builder
	shown := min(len(similar), 10)
	if shown == 0 {
		text.WriteString("Похожих постов не видел")
	} else if shown < len(similar) {
		fmt.Fprintf(&text, "Показано %d из %d:\n", shown, len(similar))
	}

	for _, hit := range similar[:shown] {
		m := hit.Msg
		name, ok := names[m.UserID]
		if !ok {
			name = comparisonSender(lookupCtx, api, m)
			names[m.UserID] = name
		}

		label := "Визуально похоже"
		switch hit.Kind {
		case match.Duplicate:
			label = "Баян"
		case match.Related:
			label = "Тот же шаблон"
		}
		fmt.Fprintf(&text, `<a href="%s">%s</a> · %s — %s`,
			messageURL(m), m.SentDate.Format("02.01.2006"), html.EscapeString(name), label)
		if b.showSimilarity {
			fmt.Fprintf(&text, " (расстояние: %d)", hit.Distance)
		}
		text.WriteByte('\n')
	}

	_, err := api.SendMessage(ctx, &bot.SendMessageParams{
		ChatID:              msg.Chat.ID,
		Text:                strings.TrimSuffix(text.String(), "\n"),
		ParseMode:           models.ParseModeHTML,
		ReplyParameters:     &models.ReplyParameters{MessageID: msg.ID},
		LinkPreviewOptions:  &models.LinkPreviewOptions{IsDisabled: new(true)},
		DisableNotification: true,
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

func comparisonSender(ctx context.Context, api *bot.Bot, msg *storage.Message) string {
	member, err := api.GetChatMember(ctx, &bot.GetChatMemberParams{ChatID: msg.ChatID, UserID: int64(msg.UserID)})
	if err != nil || member == nil {
		return fmt.Sprintf("ID %d", msg.UserID)
	}

	user := memberUser(member)
	if user == nil {
		return fmt.Sprintf("ID %d", msg.UserID)
	}
	name := strings.Join(strings.Fields(user.FirstName+" "+user.LastName), " ")
	if name == "" {
		return fmt.Sprintf("ID %d", msg.UserID)
	}
	// Ten rows still fit Telegram's 4096-character limit even with all emoji.
	return fmt.Sprintf("%.128s", strings.ReplaceAll(name, "@", "＠"))
}
