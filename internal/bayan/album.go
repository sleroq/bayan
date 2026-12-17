package bayan

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/sleroq/bayan/internal/match"
	"github.com/sleroq/bayan/internal/storage"
	"go.uber.org/zap"
)

type albumKey struct {
	chatID  int64
	groupID string
}

type albumItem struct {
	id  int
	hit *storage.SimilarMessage
}

type recentAlbum struct {
	ids     []int
	expires time.Time
}

type album struct {
	items        []albumItem
	memberIDs    []int // Includes siblings from earlier flushes, not their replies.
	inFlight     int
	timer        *time.Timer
	stopShutdown func() bool
}

func (b *bayanBot) beginAlbumItem(ctx context.Context, api *bot.Bot, msg *models.Message) func(*storage.SimilarMessage) {
	key := albumKey{msg.Chat.ID, msg.MediaGroupID}
	b.albumMu.Lock()
	defer b.albumMu.Unlock()

	if b.albums == nil {
		b.albums = make(map[albumKey]*album)
	}
	a := b.albums[key]
	if a == nil {
		a = &album{}
		if recent, ok := b.recentAlbums[key]; ok {
			delete(b.recentAlbums, key)
			if time.Now().Before(recent.expires) {
				a.memberIDs = recent.ids
			}
		}
		b.albums[key] = a
		b.albumWG.Add(1)
		a.stopShutdown = context.AfterFunc(ctx, func() { b.flushAlbum(ctx, api, key, a, 0) })
	}

	if a.timer != nil {
		a.timer.Stop()
		a.timer = nil
	}
	a.inFlight++
	index := len(a.items)
	a.items = append(a.items, albumItem{id: msg.ID})
	a.memberIDs = append(a.memberIDs, msg.ID)

	return func(hit *storage.SimilarMessage) {
		b.albumMu.Lock()
		defer b.albumMu.Unlock()
		a.items[index].hit = hit
		a.inFlight--
		if a.inFlight != 0 {
			return
		}
		delay := b.albumDebounce
		if delay == 0 {
			delay = 800 * time.Millisecond
		}
		if ctx.Err() != nil {
			delay = 0
		}
		count := len(a.items)
		a.timer = time.AfterFunc(delay, func() { b.flushAlbum(ctx, api, key, a, count) })
	}
}

func (b *bayanBot) albumMatch(msg *models.Message, hits []*storage.SimilarMessage) *storage.SimilarMessage {
	b.albumMu.Lock()
	defer b.albumMu.Unlock()
	a := b.albums[albumKey{msg.Chat.ID, msg.MediaGroupID}]
	for _, hit := range hits {
		if hit.Msg.ID >= msg.ID || hit.Kind == match.Similar {
			continue
		}
		if !slices.Contains(a.memberIDs, hit.Msg.ID) {
			return hit
		}
	}
	return nil
}

const maxRecentAlbums = 1024

func (b *bayanBot) rememberAlbum(key albumKey, ids []int) {
	if b.recentAlbums == nil {
		b.recentAlbums = make(map[albumKey]recentAlbum)
	}
	now := time.Now()
	var oldest albumKey
	var earliest time.Time
	for k, recent := range b.recentAlbums {
		if !now.Before(recent.expires) {
			delete(b.recentAlbums, k)
		} else if earliest.IsZero() || recent.expires.Before(earliest) {
			oldest, earliest = k, recent.expires
		}
	}
	if len(b.recentAlbums) >= maxRecentAlbums {
		delete(b.recentAlbums, oldest)
	}
	ttl := b.albumTTL
	if ttl == 0 {
		ttl = 2 * time.Minute
	}
	b.recentAlbums[key] = recentAlbum{ids: ids, expires: now.Add(ttl)}
}

func (b *bayanBot) flushAlbum(ctx context.Context, api *bot.Bot, key albumKey, a *album, count int) {
	b.albumMu.Lock()
	// Stop cannot retract a callback that was already waiting for the lock.
	if b.albums[key] != a || a.inFlight != 0 || count != 0 && count != len(a.items) {
		b.albumMu.Unlock()
		return
	}
	delete(b.albums, key)
	b.rememberAlbum(key, a.memberIDs)
	a.stopShutdown()
	if a.timer != nil {
		a.timer.Stop()
	}
	b.albumMu.Unlock()
	defer b.albumWG.Done()

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	ctx, span := b.tel.StartSpan(ctx, "album.flush")
	defer span.End()
	if err := b.replyAlbum(ctx, api, key.chatID, a.items); err != nil {
		b.logger.With(b.tel.TraceFields(ctx)...).Error("failed to reply to album", zap.Error(err))
	}
}

func (b *bayanBot) replyAlbum(ctx context.Context, api *bot.Bot, chatID int64, items []albumItem) error {
	slices.SortFunc(items, func(a, b albumItem) int { return cmp.Compare(a.id, b.id) })
	var first albumItem
	var lines []string
	for i, item := range items {
		if item.hit == nil {
			continue
		}
		if len(lines) == 0 {
			first = item
		}
		lines = append(lines, fmt.Sprintf("%d. %s", i+1, b.matchLabel(item.hit)))
	}
	msg := &models.Message{ID: first.id, Chat: models.Chat{ID: chatID}}
	switch len(lines) {
	case 0:
		b.tel.IncAlbumFlush("none")
		return nil
	case 1:
		b.tel.IncAlbumFlush("single")
		return b.replyMatch(ctx, api, msg, first.hit)
	default:
		b.tel.IncAlbumFlush("grouped")
		_, err := b.sendComparison(ctx, api, msg, strings.Join(lines, "\n"))
		return err
	}
}
