package bayan

import (
	"context"
	"fmt"
	"html"
	"strings"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/sleroq/bayan/internal/storage"
)

func (b *bayanBot) statsCmd(ctx context.Context, api *bot.Bot, update *models.Update) {
	msg := update.Message
	if !validReplyTarget(msg) {
		return
	}
	b.handleUpdate(ctx, "stats", func(ctx context.Context) error {
		return b.replyStats(ctx, api, msg)
	})
}

func (b *bayanBot) replyStats(ctx context.Context, api *bot.Bot, msg *models.Message) error {
	since, period := statsPeriod(msg.Text)
	stats, err := b.store.ChatStats(ctx, msg.Chat.ID, since, 10)
	if err != nil {
		return err
	}

	ids := make([]int, len(stats.TopUsers))
	for i, user := range stats.TopUsers {
		ids[i] = user.UserID
	}
	names := b.senderNames(ctx, api, msg.Chat.ID, ids)
	_, err = b.sendComparison(ctx, api, msg, formatStats(msg.Chat.ID, period, stats, names))
	return err
}

func statsPeriod(text string) (time.Time, string) {
	if fields := strings.Fields(text); len(fields) > 1 {
		switch strings.ToLower(fields[1]) {
		case "week", "7d":
			return time.Now().Add(-7 * 24 * time.Hour), "За 7 дней"
		case "month", "30d":
			return time.Now().Add(-30 * 24 * time.Hour), "За 30 дней"
		}
	}
	return time.Time{}, "За всё время"
}

func formatStats(chatID int64, period string, stats storage.ChatStats, names map[int]string) string {
	var text strings.Builder
	if len(stats.TopUsers) > 0 {
		for i, user := range stats.TopUsers {
			name := html.EscapeString(names[user.UserID])
			percent := fmt.Sprintf("%.1f", 100*float64(user.Duplicates)/float64(user.Posts))
			fmt.Fprintf(&text, "%d. <a href=\"tg://user?id=%d\">%s</a> — %s%% (%d/%d)\n",
				i+1, user.UserID, name, strings.TrimSuffix(percent, ".0"), user.Duplicates, user.Posts)
		}
		text.WriteByte('\n')
	} else if stats.Duplicates > 0 {
		fmt.Fprintf(&text, "Для рейтинга нужно от %d медиапостов на участника за период.\n\n", storage.MinStatsPosts)
	}

	fmt.Fprintf(&text, "%s: баянов — %d, похожих — %d\n", period, stats.Duplicates, stats.Related)
	fmt.Fprintf(&text, "Всего в индексе: картинок — %d, видео — %d", stats.Pictures, stats.Videos)
	if len(stats.TopPosts) > 0 {
		text.WriteString("\nСамые повторяемые посты: ")
		for i, post := range stats.TopPosts {
			if i > 0 {
				text.WriteString(", ")
			}
			msg := &storage.Message{ChatID: int(chatID), ID: post.MessageID}
			fmt.Fprintf(&text, "%s — %d", messageLink(msg, fmt.Sprintf("Пост №%d", msg.ID)), post.Count)
		}
	}
	return text.String()
}
