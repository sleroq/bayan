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
	stats, err := b.store.ChatStats(ctx, msg.Chat.ID, statsSince(msg.Text), 10)
	if err != nil {
		return err
	}

	ids := make([]int, len(stats.TopUsers))
	for i, user := range stats.TopUsers {
		ids[i] = user.UserID
	}
	names := b.senderNames(ctx, api, msg.Chat.ID, ids)
	_, err = b.sendComparison(ctx, api, msg, formatStats(msg.Chat.ID, stats, names))
	return err
}

func statsSince(text string) time.Time {
	if fields := strings.Fields(text); len(fields) > 1 {
		switch strings.ToLower(fields[1]) {
		case "week", "7d":
			return time.Now().Add(-7 * 24 * time.Hour)
		case "month", "30d":
			return time.Now().Add(-30 * 24 * time.Hour)
		}
	}
	return time.Time{}
}

func formatStats(chatID int64, stats storage.ChatStats, names map[int]string) string {
	var text strings.Builder
	text.WriteString(formatRanking(stats.TopUsers, names))
	if len(stats.TopPosts) > 0 && stats.TopPosts[0].Count > 1 {
		text.WriteString("\n\n<b>Самые повторяемые посты:</b>")
		for i, post := range stats.TopPosts {
			msg := &storage.Message{ChatID: int(chatID), ID: post.MessageID}
			link := messageLink(msg, fmt.Sprintf("№%d", post.MessageID))
			fmt.Fprintf(&text, "\n%d. %s — %d", i+1, link, post.Count)
		}
	}
	fmt.Fprintf(&text, "\n\nВсего в индексе: картинок — %d, видео — %d", stats.Pictures, stats.Videos)
	return text.String()
}

func formatRanking(users []storage.UserStat, names map[int]string) string {
	if len(users) == 0 {
		return fmt.Sprintf("Для рейтинга нужно от %d медиапостов и хотя бы один баян за период.", storage.MinStatsPosts)
	}

	rows := make([]string, len(users))
	for i, user := range users {
		name := html.EscapeString(names[user.UserID])
		percent := fmt.Sprintf("%.1f", 100*float64(user.Duplicates)/float64(user.Posts))
		rows[i] = fmt.Sprintf(`%d. <a href="tg://user?id=%d">%s</a> — %s%% (%d/%d)`,
			i+1, user.UserID, name, strings.TrimSuffix(percent, ".0"), user.Duplicates, user.Posts)
	}
	return strings.Join(rows, "\n")
}
