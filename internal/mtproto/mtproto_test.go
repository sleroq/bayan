package mtproto

import (
	"context"
	"slices"
	"testing"

	"github.com/corona10/goimagehash"
	"github.com/go-telegram/bot/models"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/sleroq/bayan/internal/match"
	"github.com/sleroq/bayan/internal/storage"
	"go.uber.org/zap"
)

func TestDeletionUpdates(t *testing.T) {
	ctx := t.Context()
	store, err := storage.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	const group = -1000000000123
	pic := match.Picture{
		PHash: goimagehash.NewImageHash(0, goimagehash.PHash),
		DHash: goimagehash.NewImageHash(0, goimagehash.DHash),
	}
	for _, chatID := range []int64{group, group - 1, -123} {
		for _, id := range []int{1, 2} {
			if err := store.SaveMessagePicture(&models.Message{ID: id, Chat: models.Chat{ID: chatID}}, pic); err != nil {
				t.Fatal(err)
			}
		}
	}
	dispatcher := tg.NewUpdateDispatcher()
	registerDeletions(dispatcher, store, zap.NewNop())
	updates := &tg.Updates{Updates: []tg.UpdateClass{
		&tg.UpdateDeleteChannelMessages{ChannelID: 123, Messages: []int{1}},
		&tg.UpdateDeleteMessages{Messages: []int{2}},
	}}
	if err := dispatcher.Handle(ctx, updates); err != nil {
		t.Fatal(err)
	}
	for chatID, want := range map[int64][]int{group: {2}, group - 1: {2, 1}, -123: {1}} {
		hits, _, err := store.FindSimilarPictures(ctx, chatID, pic, 3, storage.AllAutomatic)
		var got []int
		for _, hit := range hits {
			got = append(got, hit.Msg.ID)
		}
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("chat %d: hits=%v err=%v", chatID, hits, err)
		}
	}
}

type messageRPC struct {
	t           *testing.T
	messages    []tg.MessageClass
	resolutions int
}

func (rpc *messageRPC) Invoke(_ context.Context, input bin.Encoder, output bin.Decoder) error {
	if lookup, ok := input.(*tg.ChannelsGetChannelsRequest); ok {
		rpc.resolutions++
		id := lookup.ID[0].(*tg.InputChannel).ChannelID
		channel := &tg.Channel{ID: id, AccessHash: 456}
		output.(*tg.MessagesChatsBox).Chats = &tg.MessagesChats{Chats: []tg.ChatClass{channel}}
		return nil
	}
	req := input.(*tg.ChannelsGetMessagesRequest)
	ch := req.Channel.(*tg.InputChannel)
	if ch.ChannelID != 123 || ch.AccessHash != 456 {
		rpc.t.Fatal("missing resolved channel")
	}
	if len(req.ID) != 2 || req.ID[0].(*tg.InputMessageID).ID != 7 || req.ID[1].(*tg.InputMessageID).ID != 8 {
		rpc.t.Fatalf("unexpected request: %v", req)
	}
	output.(*tg.MessagesMessagesBox).Messages = &tg.MessagesChannelMessages{Messages: rpc.messages}
	return nil
}

func TestCheckDeleted(t *testing.T) {
	rpc := &messageRPC{t: t, messages: []tg.MessageClass{&tg.MessageEmpty{ID: 8}, &tg.Message{ID: 7}}}
	client := Client{api: tg.NewClient(rpc)}
	ids := []int{7, 8}
	deleted, err := client.CheckDeleted(t.Context(), -1000000000123, ids)
	if err != nil || !slices.Equal(deleted, []int{8}) {
		t.Fatalf("deleted=%v err=%v", deleted, err)
	}
	rpc.messages = rpc.messages[:1]
	if deleted, err := client.CheckDeleted(t.Context(), -1000000000123, ids); err == nil || len(deleted) != 0 {
		t.Fatalf("partial lookup: deleted=%v err=%v", deleted, err)
	}
	if rpc.resolutions != 1 {
		t.Fatalf("resolved channel %d times, want once", rpc.resolutions)
	}
}
