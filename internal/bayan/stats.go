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
			return time.Now().Add(-7 * 24 * time.Hour), "за 7 дней"
		case "all":
			return time.Time{}, "за всё время"
		}
	}
	return time.Now().Add(-30 * 24 * time.Hour), "за 30 дней"
}

func formatStats(chatID int64, period string, stats storage.ChatStats, names map[int]string) string {
	var text strings.Builder
	fmt.Fprintf(&text, "<b>Статистика %s</b>\n", period)
	fmt.Fprintf(&text, "Всего в индексе: картинок — %d, видео — %d\n", stats.Pictures, stats.Videos)
	fmt.Fprintf(&text, "За период: баянов — %d, похожих — %d", stats.Duplicates, stats.Related)
	if len(stats.TopUsers) > 0 {
		text.WriteString("\n\n<b>Кто чаще повторялся</b>")
		for i, user := range stats.TopUsers {
			name := html.EscapeString(names[user.UserID])
			fmt.Fprintf(&text, "\n%d. %s — баянов: %d, похожих: %d", i+1, name, user.Duplicates, user.Related)
		}
	}
	if len(stats.TopPosts) > 0 {
		text.WriteString("\n\n<b>Самые повторяемые посты</b>")
		for i, post := range stats.TopPosts {
			msg := &storage.Message{ChatID: int(chatID), ID: post.MessageID}
			fmt.Fprintf(&text, "\n%d. %s — %d", i+1, messageLink(msg, fmt.Sprintf("Пост №%d", msg.ID)), post.Count)
		}
	}
	return text.String()
}
