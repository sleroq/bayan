package bayan

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/corona10/goimagehash"
	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/sleroq/bayan/internal/match"
	"github.com/sleroq/bayan/internal/storage"
	"github.com/sleroq/bayan/internal/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
)

const (
	downloadLimit  = 20 * 1024 * 1024
	maxImagePixels = 40_000_000
)

var bayanPattern = regexp.MustCompile(`(?i)баян`)

type bayanBot struct {
	token          string
	logger         *zap.Logger
	ocr            match.TextExtractor
	ocrSlots       chan struct{}
	store          *storage.Storage
	checkDeleted   func(context.Context, int64, []int) ([]int, error)
	tel            *telemetry.Telemetry
	httpClient     *http.Client
	senders        senderCache
	pages          pageCache
	albumMu        sync.Mutex
	albums         map[albumKey]*album
	recentAlbums   map[albumKey]recentAlbum
	albumDebounce  time.Duration
	albumTTL       time.Duration
	albumWG        sync.WaitGroup
	kekReplyChance float64
	showSimilarity bool
}

type Config struct {
	KekReplyChance float64
	ShowSimilarity bool
	Telemetry      *telemetry.Telemetry
	CheckDeleted   func(context.Context, int64, []int) ([]int, error)
}

func newBayanBot(token string, store *storage.Storage, logger *zap.Logger, cfg Config) *bayanBot {
	if cfg.Telemetry == nil {
		cfg.Telemetry = telemetry.NewNop()
	}
	b := &bayanBot{
		token:          token,
		tel:            cfg.Telemetry,
		httpClient:     &http.Client{Timeout: 60 * time.Second},
		logger:         logger,
		store:          store,
		checkDeleted:   cfg.CheckDeleted,
		kekReplyChance: cfg.KekReplyChance,
		showSimilarity: cfg.ShowSimilarity,
	}
	if ocr := match.NewTesseractOCR(); ocr.Available() {
		b.ocr = ocr
		b.ocrSlots = make(chan struct{}, 2)
	} else {
		logger.Warn("image OCR disabled: tesseract not in PATH")
	}
	return b
}

func (b *bayanBot) startCmd(ctx context.Context, api *bot.Bot, update *models.Update) {
	const help = `Я автоматически проверяю картинки и видео в этом чате.
Баян — такой пост уже был. Похоже — нашёл похожую картинку.

/compare — ответь на пост, чтобы найти похожие.
/blame — то же самое с ответом в чате.
/stats — статистика за всё время. Добавь week или month для недели или месяца.`
	b.handleUpdate(ctx, "start", func(ctx context.Context) error {
		_, err := b.sendReply(ctx, api, update.Message, help, nil)
		return err
	})
}

func selectPhoto(photos []models.PhotoSize) models.PhotoSize {
	const target = 640
	var best models.PhotoSize
	for i, p := range photos {
		size := max(p.Width, p.Height)
		bestSize := max(best.Width, best.Height)
		if i == 0 || (bestSize < target && size > bestSize) || (size >= target && size < bestSize) {
			best = p
		}
	}
	return best
}

func mediaType(msg *models.Message) string {
	if msg == nil || msg.Animation != nil {
		return ""
	}
	if len(msg.Photo) > 0 {
		return "picture"
	}
	if doc := msg.Document; doc != nil && doc.FileSize <= downloadLimit &&
		(doc.MimeType == "image/jpeg" || doc.MimeType == "image/png") {
		return "picture"
	}
	if msg.Video != nil {
		return "video"
	}
	return ""
}

func pictureFile(msg *models.Message) string {
	if len(msg.Photo) > 0 {
		return selectPhoto(msg.Photo).FileID
	}
	return msg.Document.FileID
}

func (b *bayanBot) processMessage(ctx context.Context, api *bot.Bot, update *models.Update) {
	msg := update.Message
	kind := mediaType(msg)
	switch {
	case kind != "":
		b.handleUpdate(ctx, kind, func(ctx context.Context) error {
			return b.processMedia(ctx, api, msg, kind)
		})
	case msg != nil && msg.Text != "":
		b.handleUpdate(ctx, "text", func(ctx context.Context) error {
			return b.processTextReply(ctx, api, msg)
		})
	default:
		b.tel.IncUpdate("other", "ignored")
	}
}

func (b *bayanBot) processTextReply(ctx context.Context, api *bot.Bot, message *models.Message) error {
	if bayanPattern.MatchString(message.Text) && rand.Float64() < b.kekReplyChance {
		phrases := []string{
			"Не умничай",
			"Самый умный",
			"Ок и что?",
			"Спасибо",
			"Бывает такое",
		}
		ctx, done := b.stage(ctx, "reply")
		defer done()
		_, err := api.SendMessage(ctx, &bot.SendMessageParams{
			ChatID:          message.Chat.ID,
			Text:            phrases[rand.IntN(len(phrases))],
			ReplyParameters: &models.ReplyParameters{MessageID: message.ID},
		})
		return err
	}
	return nil
}

func (b *bayanBot) downloadError(err error) error {
	// Telegram embeds the bot token in the URL, including in transport errors.
	if u, ok := errors.AsType[*url.Error](err); ok {
		err = u.Err
	}
	text := err.Error()
	if b.token != "" && strings.Contains(text, b.token) {
		return errors.New(strings.ReplaceAll(text, b.token, "[redacted]"))
	}
	return err
}

func (b *bayanBot) downloadFile(ctx context.Context, api *bot.Bot, fileID string) (io.ReadCloser, error) {
	fileInfo, err := api.GetFile(ctx, &bot.GetFileParams{
		FileID: fileID,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get file info: %w", b.downloadError(err))
	}

	apiURL := fmt.Sprintf("https://api.telegram.org/file/bot%s/", b.token)
	fileURL, err := url.JoinPath(apiURL, fileInfo.FilePath)
	if err != nil {
		return nil, fmt.Errorf("failed to join url: %w", b.downloadError(err))
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fileURL, nil)
	if err != nil {
		return nil, b.downloadError(err)
	}
	client := b.httpClient
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to get file: %w", b.downloadError(err))
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("file download returned HTTP %d", resp.StatusCode)
	}
	return resp.Body, nil
}

var errInvalidImageDimensions = errors.New("invalid image dimensions")

func decodePicture(r io.Reader) (image.Image, error) {
	var header bytes.Buffer
	cfg, _, err := image.DecodeConfig(io.TeeReader(io.LimitReader(r, downloadLimit), &header))
	if err != nil {
		return nil, err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > maxImagePixels/cfg.Height {
		return nil, fmt.Errorf("%w %dx%d (limit %d pixels)", errInvalidImageDimensions, cfg.Width, cfg.Height, maxImagePixels)
	}
	img, _, err := image.Decode(io.MultiReader(&header, r))
	return img, err
}

func (b *bayanBot) hashPicture(ctx context.Context, api *bot.Bot, fileID string) (match.Picture, error) {
	downloadCtx, done := b.stage(ctx, "download")
	file, err := b.downloadFile(downloadCtx, api, fileID)
	if err != nil {
		done()
		return match.Picture{}, fmt.Errorf("failed to download file: %w", err)
	}
	img, err := decodePicture(file)
	_ = file.Close()
	done()
	if err != nil {
		return match.Picture{}, fmt.Errorf("failed to decode image: %w", err)
	}
	return b.fingerprintPicture(ctx, img)
}

func (b *bayanBot) fingerprintPicture(ctx context.Context, img image.Image) (match.Picture, error) {
	_, done := b.stage(ctx, "fingerprint")
	fingerprint, err := match.Fingerprint(img)
	done()
	if err != nil {
		return match.Picture{}, err
	}
	if b.ocr == nil {
		return fingerprint, nil
	}
	if b.ocrSlots != nil {
		_, waited := b.stage(ctx, "ocr_wait")
		select {
		case b.ocrSlots <- struct{}{}:
			waited()
			defer func() { <-b.ocrSlots }()
		case <-ctx.Done():
			waited()
			b.tel.IncOCRResult("canceled")
			return fingerprint, nil
		}
	}
	ctx, finish := b.stage(ctx, "ocr_exec")
	defer finish()
	b.tel.OCRInFlightInc()
	defer b.tel.OCRInFlightDec()
	text, err := b.ocr.ExtractText(ctx, img)
	if err != nil {
		b.tel.IncOCRResult("error")
		b.logger.With(b.tel.TraceFields(ctx)...).Warn("failed to extract image text", zap.Error(err))
		return fingerprint, nil
	}
	b.tel.IncOCRResult("ok")
	fingerprint.TextLen = text.Len
	fingerprint.TextHash = text.Hash
	return fingerprint, nil
}

func (b *bayanBot) processMedia(ctx context.Context, api *bot.Bot, msg *models.Message, kind string) error {
	mode := storage.BestAutomatic
	if b.checkDeleted != nil || msg.MediaGroupID != "" {
		// A deleted post or album sibling may hide an older match.
		mode = storage.AllAutomatic
	}
	var savedHit *storage.SimilarMessage
	if msg.MediaGroupID != "" {
		finish := b.beginAlbumItem(ctx, api, msg)
		defer func() { finish(savedHit) }()
	}
	hits, err := b.indexMedia(ctx, api, msg, kind, mode)
	if err != nil || len(hits) == 0 {
		return err
	}
	hit, err := b.liveMatch(ctx, msg, hits)
	if err != nil || hit == nil {
		return err
	}
	b.tel.IncDetection(kind, string(hit.Kind))
	trace.SpanFromContext(ctx).SetAttributes(
		attribute.String("match.kind", string(hit.Kind)),
		attribute.Int("match.distance", hit.Distance),
	)
	if err := b.saveMatch(ctx, api, msg, hit); err != nil {
		return err
	}
	savedHit = hit
	return nil
}

func (b *bayanBot) saveMatch(ctx context.Context, api *bot.Bot, msg *models.Message, hit *storage.SimilarMessage) error {
	if err := b.store.SaveBayanEvent(msg, hit); err != nil {
		return err
	}
	if msg.MediaGroupID != "" {
		return nil
	}
	return b.replyMatch(ctx, api, msg, hit)
}

func (b *bayanBot) indexMedia(ctx context.Context, api *bot.Bot, msg *models.Message, kind string, mode storage.SearchMode) ([]*storage.SimilarMessage, error) {
	if kind == "video" && msg.Video.FileSize <= downloadLimit {
		p, d, err := b.hashVideo(ctx, api, msg.Video)
		if err != nil {
			return nil, err
		}
		hits, scanErr := b.findVideos(ctx, msg, p, d, mode)
		return hits, errors.Join(scanErr, b.store.SaveMessageVideo(msg, p, d))
	}
	var fileID string
	if kind == "video" {
		if msg.Video.Thumbnail == nil {
			return nil, nil
		}
		fileID = msg.Video.Thumbnail.FileID
	} else {
		fileID = pictureFile(msg)
	}
	pic, err := b.hashPicture(ctx, api, fileID)
	if err != nil {
		return nil, err
	}
	hits, scanErr := b.findPictures(ctx, msg, pic, mode)
	return hits, errors.Join(scanErr, b.store.SaveMessagePicture(msg, pic))
}

func messageURL(msg *storage.Message) string {
	if msg.ChatID > -1000000000000 {
		return ""
	}
	return fmt.Sprintf("https://t.me/c/%d/%d", -msg.ChatID-1000000000000, msg.ID)
}

func messageLink(msg *storage.Message, label string) string {
	if link := messageURL(msg); link != "" {
		return fmt.Sprintf(`<a href="%s">%s</a>`, link, label)
	}
	return label
}

func (b *bayanBot) matchLabel(similar *storage.SimilarMessage) string {
	label := "Баян"
	if similar.Kind == match.Related {
		label = "Похоже"
	}
	text := messageLink(similar.Msg, label)
	if b.showSimilarity {
		text += fmt.Sprintf(" (расстояние: %d)", similar.Distance)
	}
	return text
}

func (b *bayanBot) replyMatch(ctx context.Context, api *bot.Bot, msg *models.Message, similar *storage.SimilarMessage) error {
	_, err := b.sendReply(ctx, api, msg, b.matchLabel(similar), nil)
	return err
}

func (b *bayanBot) comparePicture(ctx context.Context, api *bot.Bot, target *models.Message, fileID string) ([]*storage.SimilarMessage, error) {
	pic, found, err := b.store.GetMessagePicture(ctx, target.Chat.ID, target.ID)
	if err != nil {
		return nil, err
	}
	if !found || len(pic.Keypoints) == 0 {
		pic, err = b.hashPicture(ctx, api, fileID)
		if err != nil {
			return nil, err
		}
	}
	return b.findPictures(ctx, target, pic, storage.AllSimilar)
}

func validReplyTarget(msg *models.Message) bool {
	if msg == nil {
		return false
	}
	if msg.EphemeralMessageID != 0 {
		return msg.From != nil && msg.From.ID != 0
	}
	return msg.ID != 0
}

func (b *bayanBot) compareCmd(ctx context.Context, api *bot.Bot, update *models.Update) {
	msg := update.Message
	if !validReplyTarget(msg) {
		b.logger.Warn("missing comparison reply target")
		return
	}
	b.handleUpdate(ctx, "compare", func(ctx context.Context) error {
		return b.compare(ctx, api, msg)
	})
}

func (b *bayanBot) compare(ctx context.Context, api *bot.Bot, msg *models.Message) error {
	target := msg.ReplyToMessage
	if mediaType(target) == "" {
		text := "Ответь на картинку или видео, чтобы найти похожие посты"
		if target != nil && target.Story != nil {
			text = "Дуров не дает мне работать со сторисами"
		}
		_, err := b.sendReply(ctx, api, msg, text, nil)
		return err
	}

	pending, err := b.acknowledgeComparison(ctx, api, msg)
	if err != nil {
		return err
	}
	hits, err := b.compareMedia(ctx, api, msg)
	if err != nil {
		if pending.messageID != 0 {
			if editErr := b.editReply(ctx, api, pending, "Не удалось сравнить", nil); editErr != nil {
				b.logger.With(b.tel.TraceFields(ctx)...).Error("failed to edit comparison", zap.Error(editErr))
			}
		}
		return err
	}
	return b.replyResults(ctx, api, msg, pending, results{hits: hits})
}

func (b *bayanBot) compareMedia(ctx context.Context, api *bot.Bot, msg *models.Message) ([]*storage.SimilarMessage, error) {
	target := msg.ReplyToMessage
	switch mediaType(target) {
	case "picture":
		return b.comparePicture(ctx, api, target, pictureFile(target))
	case "video":
		return b.compareVideo(ctx, api, target)
	}
	return nil, nil
}

func hashPicFile(path string) (pHash, dHash *goimagehash.ImageHash, err error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to open file: %w", err)
	}
	defer func() {
		if closeErr := file.Close(); err == nil && closeErr != nil {
			err = fmt.Errorf("failed to close file: %w", closeErr)
		}
	}()

	img, err := decodePicture(file)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to decode image: %w", err)
	}

	pHash, err = goimagehash.PerceptionHash(img)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get perception hash: %w", err)
	}

	dHash, err = goimagehash.DifferenceHash(img)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get difference hash: %w", err)
	}

	return pHash, dHash, nil
}

func (b *bayanBot) hashVideo(ctx context.Context, api *bot.Bot, video *models.Video) (pHashes, dHashes *storage.VideoHashes, err error) {
	var framesPHashes, framesDHashes *storage.VideoHashes
	processFrames := func(dirName string, files []os.DirEntry) error {
		_, done := b.stage(ctx, "fingerprint")
		defer done()
		var hashErr error
		framesPHashes, framesDHashes, hashErr = hashFrames(dirName, files)
		if hashErr != nil {
			return fmt.Errorf("failed to hash frames: %w", hashErr)
		}

		return nil
	}
	err = b.withVideoFrames(ctx, api, video, processFrames)
	if err != nil {
		return nil, nil, err
	}

	return framesPHashes, framesDHashes, nil
}

func saveVideoFile(file io.ReadCloser, dirName string, video *models.Video) (fileName string, err error) {
	defer func() {
		if closeErr := file.Close(); err == nil && closeErr != nil {
			err = fmt.Errorf("failed to close downloaded file: %w", closeErr)
		}
	}()

	fileName = fmt.Sprintf("%s/%s.mp4", dirName, video.FileID)
	f, err := os.Create(fileName)
	if err != nil {
		return "", fmt.Errorf("failed to create file: %w", err)
	}
	defer func() {
		if closeErr := f.Close(); err == nil && closeErr != nil {
			err = fmt.Errorf("failed to close video file: %w", closeErr)
		}
	}()

	_, err = io.Copy(f, file)
	if err != nil {
		return "", fmt.Errorf("failed to copy file: %w", err)
	}

	return fileName, nil
}

func (b *bayanBot) withVideoFrames(ctx context.Context, api *bot.Bot, video *models.Video, process func(string, []os.DirEntry) error) (err error) {
	downloadCtx, done := b.stage(ctx, "download")
	file, err := b.downloadFile(downloadCtx, api, video.FileID)
	if err != nil {
		done()
		return fmt.Errorf("failed to download file: %w", err)
	}
	dirName, err := os.MkdirTemp("", "bayan-*")
	if err != nil {
		_ = file.Close()
		done()
		return fmt.Errorf("failed to create temp dir: %w", err)
	}
	defer func() {
		if clErr := os.RemoveAll(dirName); clErr != nil {
			b.logger.With(b.tel.TraceFields(ctx)...).Error("failed to remove temp dir", zap.Error(clErr))
		}
	}()

	fileName, err := saveVideoFile(file, dirName, video)
	done()
	if err != nil {
		return err
	}

	ffmpegCtx, finish := b.stage(ctx, "ffmpeg")
	files, err := extractVideoFrames(ffmpegCtx, fileName, dirName)
	finish()
	if err != nil {
		return err
	}
	return process(dirName, files)
}

func extractVideoFrames(ctx context.Context, fileName, dirName string) ([]os.DirEntry, error) {
	command := exec.CommandContext(ctx, "ffmpeg",
		"-loglevel", "error",
		"-i", fileName,
		"-fps_mode", "vfr",
		"-vf", "fps=1",
		dirName+"/out%d.jpg",
	)
	if _, err := command.Output(); err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok && len(exit.Stderr) > 0 {
			return nil, fmt.Errorf("failed to extract video frames: %w: %s", err, strings.TrimSpace(string(exit.Stderr)))
		}
		return nil, fmt.Errorf("failed to extract video frames: %w", err)
	}

	// Stored hashes depend on lexical order, including the original MP4.
	files, err := os.ReadDir(dirName)
	if err != nil {
		return nil, fmt.Errorf("failed to read dir: %w", err)
	}
	if len(files) < 4 {
		return nil, errors.New("not enough frames")
	}
	return files, nil
}

func hashFrames(dirName string, files []os.DirEntry) (framesPHashes, framesDHashes *storage.VideoHashes, err error) {
	framesPHashes = &storage.VideoHashes{}
	framesDHashes = &storage.VideoHashes{}

	fileA := dirName + "/" + files[1].Name()
	pHashA, dHashA, err := hashPicFile(fileA)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to hash picture: %w", err)
	}
	framesPHashes.FrameA = pHashA
	framesDHashes.FrameA = dHashA

	fileB := dirName + "/" + files[len(files)/4].Name()
	pHashB, dHashB, err := hashPicFile(fileB)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to hash picture: %w", err)
	}
	framesPHashes.FrameB = pHashB
	framesDHashes.FrameB = dHashB

	fileC := dirName + "/" + files[len(files)-len(files)/4].Name()
	pHashC, dHashC, err := hashPicFile(fileC)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to hash picture: %w", err)
	}
	framesPHashes.FrameC = pHashC
	framesDHashes.FrameC = dHashC

	fileD := dirName + "/" + files[len(files)-2].Name()
	pHashD, dHashD, err := hashPicFile(fileD)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to hash picture: %w", err)
	}
	framesPHashes.FrameD = pHashD
	framesDHashes.FrameD = dHashD

	return framesPHashes, framesDHashes, nil
}

func (b *bayanBot) compareVideo(ctx context.Context, api *bot.Bot, target *models.Message) ([]*storage.SimilarMessage, error) {
	p, d, found, err := b.store.GetMessageVideo(ctx, target.Chat.ID, target.ID)
	if err != nil {
		return nil, err
	}
	if !found || p == nil || d == nil {
		video := target.Video
		if video.FileSize > downloadLimit {
			if video.Thumbnail == nil {
				return nil, fmt.Errorf("video has no thumbnail")
			}
			return b.comparePicture(ctx, api, target, video.Thumbnail.FileID)
		}
		p, d, err = b.hashVideo(ctx, api, video)
		if err != nil {
			return nil, err
		}
	}
	return b.findVideos(ctx, target, p, d, storage.AllSimilar)
}

// MatchTypeCommandStartOnly requires a bot_command entity, which can be
// absent on ephemeral messages. Match the complete first word instead.
func commandHandler(command string, handler bot.HandlerFunc) bot.Option {
	pattern := regexp.MustCompile(`^/` + command + `(?:@[a-zA-Z0-9_]+)?(?:\s|$)`)
	return func(api *bot.Bot) {
		api.RegisterHandlerRegexp(bot.HandlerTypeMessageText, pattern, handler)
	}
}

func Run(ctx context.Context, token string, store *storage.Storage, logger *zap.Logger, config Config) error {
	bayanBot := newBayanBot(token, store, logger, config)
	opts := []bot.Option{
		bot.WithMiddlewares(bayanBot.rememberSender),
		bot.WithDefaultHandler(bayanBot.processMessage),
		commandHandler("start", bayanBot.startCmd),
		commandHandler("compare", bayanBot.compareCmd),
		commandHandler("blame", bayanBot.compareCmd),
		commandHandler("stats", bayanBot.statsCmd),
		bot.WithCallbackQueryDataHandler(pagePrefix, bot.MatchTypePrefix, bayanBot.pageCallback),
	}

	b, err := bot.New(token, opts...)
	if err != nil {
		return fmt.Errorf("create bot: %w", err)
	}

	b.Start(ctx)
	bayanBot.albumWG.Wait()
	return nil
}
