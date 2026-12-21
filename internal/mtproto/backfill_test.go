package mtproto

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/corona10/goimagehash"
	"github.com/go-telegram/bot/models"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/sleroq/bayan/internal/match"
	"github.com/sleroq/bayan/internal/storage"
)

type historyRPC struct {
	requests [][]int
	failure  error
}

func (r *historyRPC) Invoke(_ context.Context, input bin.Encoder, output bin.Decoder) error {
	req := input.(*tg.MessagesGetMessagesRequest)
	var ids []int
	var messages []tg.MessageClass
	for _, item := range req.ID {
		id := item.(*tg.InputMessageID).ID
		ids = append(ids, id)
		if id == 2 {
			messages = append(messages, &tg.MessageEmpty{ID: id})
		} else {
			messages = append(messages, &tg.Message{ID: id})
		}
	}
	r.requests = append(r.requests, ids)
	if r.failure != nil {
		return r.failure
	}
	output.(*tg.MessagesMessagesBox).Messages = &tg.MessagesMessages{Messages: messages}
	return nil
}

func seedHistory(t *testing.T, store *storage.Storage, chatID int64, first, last int) {
	t.Helper()
	pic := match.Picture{
		PHash: goimagehash.NewImageHash(0, goimagehash.PHash),
		DHash: goimagehash.NewImageHash(0, goimagehash.DHash),
	}
	for id := first; id <= last; id++ {
		msg := &models.Message{ID: id, Chat: models.Chat{ID: chatID}}
		if err := store.SaveMessagePicture(msg, pic); err != nil {
			t.Fatal(err)
		}
	}
}

func TestBackfillResume(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "bayan.db")
	store, err := storage.New(path)
	if err != nil {
		t.Fatal(err)
	}
	seedHistory(t, store, -123, 1, 101)
	if err := store.InitDeletionBackfill(ctx); err != nil {
		t.Fatal(err)
	}
	rpc := &historyRPC{}
	c := Client{api: tg.NewClient(rpc)}
	if err := c.backfillBatch(ctx, store); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store, err = storage.New(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	seedHistory(t, store, -123, 102, 102)
	if err := store.InitDeletionBackfill(ctx); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := c.backfillBatch(ctx, store); err != nil {
			t.Fatal(err)
		}
	}
	checkResumedHistory(t, store, rpc)
}

func checkResumedHistory(t *testing.T, store *storage.Storage, rpc *historyRPC) {
	t.Helper()
	ctx := t.Context()
	if len(rpc.requests) != 2 || len(rpc.requests[0]) != 100 || !slices.Equal(rpc.requests[1], []int{1}) {
		t.Fatalf("unexpected pages: %v", rpc.requests)
	}
	progress, err := store.DeletionProgress(ctx)
	if err != nil || progress != (storage.DeletionProgress{Total: 101, Processed: 101, Removed: 1}) {
		t.Fatalf("progress=%+v err=%v", progress, err)
	}
	deleted, err := store.DeletedIDs(ctx, -123, []int{1, 2})
	if err != nil || !deleted[2] || deleted[1] {
		t.Fatalf("deleted=%v err=%v", deleted, err)
	}
}

func TestBackfillYieldsToForeground(t *testing.T) {
	ctx := t.Context()
	store, err := storage.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	seedHistory(t, store, -123, 1, 3)
	if err := store.InitDeletionBackfill(ctx); err != nil {
		t.Fatal(err)
	}

	rpc := &historyRPC{}
	c := Client{api: tg.NewClient(rpc)}
	if _, err := c.CheckDeleted(ctx, -123, []int{1}); err != nil {
		t.Fatal(err)
	}
	if err := c.backfillBatch(ctx, store); err != nil {
		t.Fatal(err)
	}
	if len(rpc.requests) != 1 {
		t.Fatalf("unexpected background lookup: %v", rpc.requests)
	}
}

func TestBackfillDefersFailure(t *testing.T) {
	for _, tc := range []struct {
		failure string
		calls   int
	}{{"FLOOD_WAIT_120", 1}, {"CHAT_FORBIDDEN", 2}} {
		t.Run(tc.failure, func(t *testing.T) {
			ctx := t.Context()
			store, err := storage.New(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			seedHistory(t, store, -123, 1, 2)
			seedHistory(t, store, -124, 3, 3)
			if err := store.InitDeletionBackfill(ctx); err != nil {
				t.Fatal(err)
			}

			rpc := &historyRPC{failure: tgerr.New(420, tc.failure)}
			c := Client{api: tg.NewClient(rpc)}
			if err := c.backfillBatch(ctx, store); err == nil {
				t.Fatal("expected lookup error")
			}
			rpc.failure = nil
			restarted := Client{api: tg.NewClient(rpc)}
			if err := restarted.backfillBatch(ctx, store); err != nil {
				t.Fatal(err)
			}
			if len(rpc.requests) != tc.calls {
				t.Fatalf("unexpected calls: %v", rpc.requests)
			}
			progress, err := store.DeletionProgress(ctx)
			if err != nil || progress.Removed != 0 || progress.Processed != int64(tc.calls-1) {
				t.Fatalf("progress=%+v err=%v", progress, err)
			}
		})
	}
}
