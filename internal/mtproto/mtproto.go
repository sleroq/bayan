package mtproto

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/gotd/td/constant"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/sleroq/bayan/internal/storage"
	"go.uber.org/zap"
)

type Config struct {
	APIID       int
	APIHash     string
	SessionPath string
}

type Client struct {
	api            *tg.Client
	channels       sync.Map // MTProto channel ID -> *tg.InputChannel for this bot session.
	mu             sync.Mutex
	foreground     int
	lastForeground time.Time
	floodUntil     time.Time
}

func (cfg Config) Run(ctx context.Context, token string, store *storage.Storage, logger *zap.Logger, run func(context.Context, *Client) error) error {
	if cfg.APIID <= 0 || cfg.APIHash == "" {
		return errors.New("TELEGRAM_API_ID and TELEGRAM_API_HASH must be set together")
	}
	bot, err := auth.ParseBotToken(token)
	if err != nil {
		return err
	}
	dispatcher := tg.NewUpdateDispatcher()
	opts := telegram.Options{
		SessionStorage: &telegram.FileSessionStorage{Path: cfg.SessionPath},
		UpdateHandler:  dispatcher,
	}
	client := telegram.NewClient(cfg.APIID, cfg.APIHash, opts)
	return client.Run(ctx, func(ctx context.Context) error {
		status, err := client.Auth().Status(ctx)
		if err != nil {
			return fmt.Errorf("checking bot session: %w", err)
		}
		if !status.Authorized {
			if _, err := client.Auth().Bot(ctx, token); err != nil {
				return fmt.Errorf("authorizing bot: %w", err)
			}
		} else if !status.User.Bot || status.User.ID != bot.ID {
			return fmt.Errorf("MTProto session %s does not belong to the configured bot", cfg.SessionPath)
		}
		registerDeletions(dispatcher, store, logger)
		return run(ctx, &Client{api: client.API()})
	})
}

func registerDeletions(dispatcher tg.UpdateDispatcher, store *storage.Storage, logger *zap.Logger) {
	dispatcher.OnDeleteChannelMessages(func(ctx context.Context, _ tg.Entities, u *tg.UpdateDeleteChannelMessages) error {
		var chatID constant.TDLibPeerID
		chatID.Channel(u.ChannelID)
		if err := store.MarkDeleted(ctx, int64(chatID), u.Messages); err != nil {
			logger.Error("recording channel deletions", zap.Error(err))
			return err
		}
		return nil
	})
	dispatcher.OnDeleteMessages(func(ctx context.Context, _ tg.Entities, u *tg.UpdateDeleteMessages) error {
		if err := store.MarkNonChannelDeleted(ctx, u.Messages); err != nil {
			logger.Error("recording message deletions", zap.Error(err))
			return err
		}
		return nil
	})
}

// Telegram accepts a zero hash for channels.getChannels but can reject it
// with CHANNEL_INVALID for channels.getMessages on private supergroups.
func (c *Client) inputChannel(ctx context.Context, id int64) (*tg.InputChannel, error) {
	if ch, ok := c.channels.Load(id); ok {
		return ch.(*tg.InputChannel), nil
	}
	input := &tg.InputChannel{ChannelID: id}
	chats, err := c.api.ChannelsGetChannels(ctx, []tg.InputChannelClass{input})
	if err != nil {
		return nil, err
	}
	for _, chat := range chats.GetChats() {
		ch, ok := chat.(*tg.Channel)
		if !ok || ch.ID != id || ch.Min || ch.AccessHash == 0 {
			continue
		}
		input.AccessHash = ch.AccessHash
		c.channels.Store(id, input)
		return input, nil
	}
	return nil, fmt.Errorf("no full channel information for %d", id)
}

// CheckDeleted only accepts explicit messageEmpty results. A failed or partial
// lookup must not permanently invalidate a stored match.
func (c *Client) CheckDeleted(ctx context.Context, chatID int64, ids []int) ([]int, error) {
	c.mu.Lock()
	c.foreground++
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.foreground--
		c.lastForeground = time.Now()
		c.mu.Unlock()
	}()
	return c.checkDeleted(ctx, chatID, ids)
}

func (c *Client) checkDeleted(ctx context.Context, chatID int64, ids []int) ([]int, error) {
	c.mu.Lock()
	blocked := time.Now().Before(c.floodUntil)
	c.mu.Unlock()
	if blocked {
		return nil, errors.New("message lookup rate limited by Telegram")
	}

	result, err := c.lookup(ctx, chatID, ids)
	if wait, ok := tgerr.AsFloodWait(err); ok {
		until := time.Now().Add(wait)
		c.mu.Lock()
		if until.After(c.floodUntil) {
			c.floodUntil = until
		}
		c.mu.Unlock()
	}
	if err != nil {
		return nil, err
	}
	return deletedIDs(result, ids)
}

func (c *Client) lookup(ctx context.Context, chatID int64, ids []int) (tg.MessagesMessagesClass, error) {
	input := make([]tg.InputMessageClass, len(ids))
	for i, id := range ids {
		input[i] = &tg.InputMessageID{ID: id}
	}

	peer := constant.TDLibPeerID(chatID)
	if !peer.IsChannel() {
		return c.api.MessagesGetMessages(ctx, input)
	}
	channel, err := c.inputChannel(ctx, peer.ToPlain())
	if err != nil {
		return nil, err
	}
	req := &tg.ChannelsGetMessagesRequest{Channel: channel, ID: input}
	return c.api.ChannelsGetMessages(ctx, req)
}

func deletedIDs(result tg.MessagesMessagesClass, ids []int) ([]int, error) {
	messages, ok := result.AsModified()
	if !ok {
		return nil, errors.New("no messages returned by Telegram")
	}
	seen := make(map[int]bool, len(ids))
	var deleted []int
	for _, msg := range messages.GetMessages() {
		id := msg.GetID()
		if !slices.Contains(ids, id) || seen[id] {
			return nil, fmt.Errorf("unexpected Telegram message ID %d", id)
		}
		seen[id] = true
		if _, empty := msg.(*tg.MessageEmpty); empty {
			deleted = append(deleted, id)
		}
	}
	if len(seen) != len(ids) {
		return nil, errors.New("incomplete Telegram message lookup")
	}
	return deleted, nil
}
