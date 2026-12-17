package bayan

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/png"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/corona10/goimagehash"
	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/sleroq/bayan/internal/storage"
	"go.uber.org/zap"
)

type mediaTransport func(*http.Request) (*http.Response, error)

func (f mediaTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func mediaBot(t *testing.T, handle func(*http.Request) string) (*bayanBot, *bot.Bot) {
	t.Helper()
	client := &http.Client{Transport: mediaTransport(func(req *http.Request) (*http.Response, error) {
		defer func() { _ = req.Body.Close() }()
		body := handle(req)
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	api, err := bot.New("test", bot.WithSkipGetMe(), bot.WithHTTPClient(time.Second, client))
	if err != nil {
		t.Fatal(err)
	}
	img := image.NewGray(image.Rect(0, 0, 128, 128))
	for i := range img.Pix {
		img.Pix[i] = byte(i * (i/128 + 1))
	}
	var data bytes.Buffer
	if err := png.Encode(&data, img); err != nil {
		t.Fatal(err)
	}
	b := &bayanBot{store: testStore(t), logger: zap.NewNop(), token: "test"}
	b.httpClient = &http.Client{Transport: mediaTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet || r.URL.Path != "/file/bottest/doc.png" {
			t.Errorf("unexpected download %s %s", r.Method, r.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(data.Bytes()))}, nil
	})}
	return b, api
}

func TestImageDocumentAndCachedCompare(t *testing.T) {
	var downloads []string
	b, api := mediaBot(t, func(req *http.Request) string {
		downloads = append(downloads, req.FormValue("file_id"))
		return `{"ok":true,"result":{"file_path":"doc.png"}}`
	})
	doc := &models.Document{FileID: "png", MimeType: "image/png", FileSize: downloadLimit}
	msg := &models.Message{Chat: models.Chat{ID: -123}, ID: 10, Document: doc}
	b.processMessage(t.Context(), api, &models.Update{Message: msg})
	pic, ok, err := b.store.GetMessagePicture(t.Context(), msg.Chat.ID, msg.ID)
	if err != nil || !ok || len(pic.Keypoints) == 0 {
		t.Fatalf("expected full PNG fingerprint, found=%v err=%v", ok, err)
	}
	if err := b.store.SaveMessagePicture(&models.Message{Chat: msg.Chat, ID: 1}, pic); err != nil {
		t.Fatal(err)
	}
	for _, target := range []*models.Message{msg, {Chat: msg.Chat, ID: 10, Photo: []models.PhotoSize{{FileID: "photo"}}}} {
		hits, err := b.compareMedia(t.Context(), api, &models.Message{Chat: msg.Chat, ReplyToMessage: target})
		if err != nil || len(hits) != 1 || hits[0].Msg.ID != 1 {
			t.Fatalf("cached comparison: hits=%v err=%v", hits, err)
		}
	}
	if !slices.Equal(downloads, []string{"png"}) {
		t.Fatalf("got downloads %v, want only the initial document", downloads)
	}
}

func TestIgnoredMedia(t *testing.T) {
	b, api := mediaBot(t, func(req *http.Request) string {
		t.Errorf("unexpected Telegram call: %s", req.URL)
		return `{"ok":false}`
	})
	for _, ignored := range []*models.Message{
		{ID: 11, Document: &models.Document{MimeType: "image/png"}, Animation: &models.Animation{}},
		{ID: 12, Document: &models.Document{MimeType: "image/gif"}},
		{ID: 13, Document: &models.Document{MimeType: "image/png", FileSize: downloadLimit + 1}},
		{ID: 14, Document: &models.Document{MimeType: "image/webp"}},
	} {
		b.processMessage(t.Context(), api, &models.Update{Message: ignored})
		if hits, err := b.compareMedia(t.Context(), api, &models.Message{ReplyToMessage: ignored}); err != nil || len(hits) != 0 {
			t.Errorf("ignored media: hits=%v err=%v", hits, err)
		}
	}
}

func TestDecodePictureRejectsOversizedDimensions(t *testing.T) {
	var data bytes.Buffer
	if err := png.Encode(&data, image.NewGray(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	// Rewrite only the PNG IHDR dimensions and checksum, without allocating the pixels.
	pngData := data.Bytes()
	binary.BigEndian.PutUint32(pngData[16:], 8000)
	binary.BigEndian.PutUint32(pngData[20:], 5001)
	binary.BigEndian.PutUint32(pngData[29:], crc32.ChecksumIEEE(pngData[12:29]))
	if _, err := decodePicture(&data); !errors.Is(err, errInvalidImageDimensions) {
		t.Fatalf("expected dimension rejection, got %v", err)
	}
}

func TestCachedVideoCompare(t *testing.T) {
	b, api := mediaBot(t, func(req *http.Request) string {
		t.Errorf("unexpected Telegram call: %s", req.URL)
		return `{"ok":false}`
	})
	frames := func(kind goimagehash.Kind) *storage.VideoHashes {
		h := goimagehash.NewImageHash(42, kind)
		return &storage.VideoHashes{FrameA: h, FrameB: h, FrameC: h, FrameD: h}
	}
	target := &models.Message{Chat: models.Chat{ID: -123}, Video: &models.Video{FileID: "video"}}
	for _, id := range []int{1, 2} {
		target.ID = id
		if err := b.store.SaveMessageVideo(target, frames(goimagehash.PHash), frames(goimagehash.DHash)); err != nil {
			t.Fatal(err)
		}
	}
	hits, err := b.compareMedia(t.Context(), api, &models.Message{Chat: target.Chat, ReplyToMessage: target})
	if err != nil || len(hits) != 1 || hits[0].Msg.ID != 1 {
		t.Fatalf("cached video comparison: hits=%v err=%v", hits, err)
	}
}

func TestStoredBeforeFailedReply(t *testing.T) {
	ctx := t.Context()
	var replies int
	b, api := mediaBot(t, func(req *http.Request) string {
		if req.URL.Path == "/bottest/getFile" {
			return `{"ok":true,"result":{"file_path":"doc.png"}}`
		}
		replies++
		if req.FormValue("text") != "Баян" {
			t.Errorf("unexpected reply %q", req.FormValue("text"))
		}
		return `{"ok":false,"error_code":400,"description":"reply failed"}`
	})
	for _, id := range []int{1, 2} {
		msg := &models.Message{ID: id, Chat: models.Chat{ID: -123}, Photo: []models.PhotoSize{{FileID: "png"}}}
		b.processMessage(ctx, api, &models.Update{Message: msg})
	}
	stats, err := b.store.ChatStats(ctx, -123, time.Time{}, 10)
	if err != nil || stats.Pictures != 2 || stats.Duplicates != 1 || replies != 1 {
		t.Fatalf("replies=%d stats=%+v err=%v", replies, stats, err)
	}
}

func TestDownloadTransportErrorRedactsToken(t *testing.T) {
	b, api := mediaBot(t, func(*http.Request) string { return `{"ok":true,"result":{"file_path":"doc.png"}}` })
	b.token = "123456:secret"
	for _, cause := range []error{context.DeadlineExceeded, errors.New("transport failed for " + b.token)} {
		b.httpClient.Transport = mediaTransport(func(*http.Request) (*http.Response, error) {
			return nil, cause
		})
		_, err := b.downloadFile(t.Context(), api, "png")
		if err == nil {
			t.Fatal("expected transport error")
		}
		text := err.Error()
		if strings.Contains(text, b.token) || strings.Contains(text, "api.telegram.org") {
			t.Fatal("transport error exposed bot token or file URL")
		}
	}
}

func TestDownloadHTTPError(t *testing.T) {
	b, api := mediaBot(t, func(*http.Request) string { return `{"ok":true,"result":{"file_path":"doc.png"}}` })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reader, writer := io.Pipe()
	_ = writer.Close()
	b.httpClient.Transport = mediaTransport(func(req *http.Request) (*http.Response, error) {
		cancel()
		if req.Context().Err() == nil {
			t.Error("download did not inherit cancellation")
		}
		return &http.Response{StatusCode: http.StatusBadGateway, Body: reader}, nil
	})
	if _, err := b.downloadFile(ctx, api, "png"); err == nil {
		t.Fatal("accepted HTTP 502")
	}
	if _, err := reader.Read(nil); !errors.Is(err, io.ErrClosedPipe) {
		t.Errorf("response body not closed: %v", err)
	}
}
