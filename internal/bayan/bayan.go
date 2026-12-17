package bayan

import (
	"context"
	"errors"
	"fmt"
	"github.com/corona10/goimagehash"
	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/sleroq/bayan/internal/match"
	"github.com/sleroq/bayan/internal/storage"
	"go.uber.org/zap"
	"image"
	"image/jpeg"
	"io"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

type bayanBot struct {
	token          string
	logger         *zap.Logger
	ocr            match.TextExtractor
	ocrSlots       chan struct{}
	store          *storage.Storage
	kekReplyChance float64
	showSimilarity bool
}

type Config struct {
	KekReplyChance float64
	ShowSimilarity bool
}

func newBayanBot(token string, store *storage.Storage, logger *zap.Logger, cfg Config) *bayanBot {
	b := &bayanBot{
		token:          token,
		logger:         logger,
		store:          store,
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
	_, err := api.SendMessage(ctx, &bot.SendMessageParams{
		ChatID: update.Message.Chat.ID,
		Text:   "Hello, world!",
	})
	if err != nil {
		return
	}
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

func (b *bayanBot) processMessage(ctx context.Context, api *bot.Bot, update *models.Update) {
	if update.Message == nil {
		return
	}

	if len(update.Message.Photo) > 0 {
		err := b.processPicture(ctx, api, update.Message, selectPhoto(update.Message.Photo))
		if err != nil {
			b.logger.Error("failed to process pictures", zap.Error(err))
		}
	}

	if update.Message.Video != nil {
		err := b.processVideo(ctx, api, update.Message)
		if err != nil {
			b.logger.Error("failed to process video", zap.Error(err))
		}
	}

	if update.Message.Text != "" {
		b.processTextReply(ctx, api, update.Message)
	}
}

func (b *bayanBot) processTextReply(ctx context.Context, api *bot.Bot, message *models.Message) {
	matchBayan, err := regexp.MatchString(`(?i)баян`, message.Text)
	if err != nil {
		b.logger.Error("failed to match string", zap.Error(err))
	}

	if matchBayan && rand.Float64() < b.kekReplyChance {
		phrases := []string{
			"Не умничай",
			"Самый умный",
			"Ок и что?",
			"Спасибо",
			"Бывает такое",
		}
		_, err = api.SendMessage(ctx, &bot.SendMessageParams{
			ChatID:          message.Chat.ID,
			Text:            phrases[rand.Intn(len(phrases))],
			ReplyParameters: &models.ReplyParameters{MessageID: message.ID},
		})
		if err != nil {
			b.logger.Error("failed to send message", zap.Error(err))
		}
	}
}

func (b *bayanBot) downloadFile(ctx context.Context, api *bot.Bot, fileID string) (io.ReadCloser, error) {
	fileInfo, err := api.GetFile(ctx, &bot.GetFileParams{
		FileID: fileID,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get file info: %w", err)
	}

	apiURL := fmt.Sprintf("https://api.telegram.org/file/bot%s/", b.token)
	fileURL, err := url.JoinPath(apiURL, fileInfo.FilePath)
	if err != nil {
		return nil, fmt.Errorf("failed to join url: %w", err)
	}

	client := http.Client{Timeout: time.Second * 60}
	file, err := client.Get(fileURL)
	if err != nil {
		return nil, fmt.Errorf("failed to get file: %w", err)
	}

	return file.Body, nil
}

func (b *bayanBot) hashPicture(ctx context.Context, api *bot.Bot, pic models.PhotoSize) (match.Picture, error) {
	file, err := b.downloadFile(ctx, api, pic.FileID)
	if err != nil {
		return match.Picture{}, fmt.Errorf("failed to download file: %w", err)
	}
	defer func() { _ = file.Close() }()
	img, err := jpeg.Decode(file)
	if err != nil {
		return match.Picture{}, fmt.Errorf("failed to decode image: %w", err)
	}
	return b.fingerprintPicture(ctx, img)
}

func (b *bayanBot) fingerprintPicture(ctx context.Context, img image.Image) (match.Picture, error) {
	fingerprint, err := match.Fingerprint(img)
	if err != nil {
		return match.Picture{}, err
	}
	if b.ocr == nil {
		return fingerprint, nil
	}
	if b.ocrSlots != nil {
		select {
		case b.ocrSlots <- struct{}{}:
			defer func() { <-b.ocrSlots }()
		case <-ctx.Done():
			b.logger.Warn("canceled waiting for OCR slot", zap.Error(ctx.Err()))
			return fingerprint, nil
		}
	}
	text, err := b.ocr.ExtractText(ctx, img)
	if err != nil {
		b.logger.Warn("failed to extract image text", zap.Error(err))
		return fingerprint, nil
	}
	fingerprint.TextLen = text.Len
	fingerprint.TextHash = text.Hash
	return fingerprint, nil
}

func pictureMatchFilter(pic match.Picture, currentID int, mode storage.SearchMode) func(*storage.MessagePicture) (match.Result, error) {
	return func(msg *storage.MessagePicture) (match.Result, error) {
		if msg.ID == currentID || (mode == storage.BestAutomatic && msg.ID > currentID) {
			return match.Result{}, nil
		}
		score, err := match.Compare(pic, msg.Picture)
		if err != nil {
			return match.Result{}, err
		}
		if mode == storage.AllSimilar {
			return score.Comparison(), nil
		}
		return score.Automatic(), nil
	}
}

func (b *bayanBot) processPicture(ctx context.Context, api *bot.Bot, msg *models.Message, pic models.PhotoSize) error {
	fingerprint, err := b.hashPicture(ctx, api, pic)
	if err != nil {
		return err
	}
	filter := pictureMatchFilter(fingerprint, msg.ID, storage.BestAutomatic)
	similar, err := b.store.FindMsgPictureFilter(msg.Chat.ID, storage.BestAutomatic, filter)
	if err != nil {
		return fmt.Errorf("failed to find similar messages: %w", err)
	}
	if err := b.saveMatch(ctx, api, msg, similar); err != nil {
		return err
	}
	return b.store.SaveMessagePicture(msg, fingerprint)
}

func messageURL(msg *storage.Message) string {
	return fmt.Sprintf("https://t.me/c/%d/%d", -msg.ChatID-1000000000000, msg.ID)
}

func (b *bayanBot) replyMatch(ctx context.Context, api *bot.Bot, msg *models.Message, similar *storage.SimilarMessage) error {
	label := "Баян"
	if similar.Kind == match.Related {
		label = "Похоже"
	}
	text := fmt.Sprintf("[%s](%s)", label, messageURL(similar.Msg))
	if b.showSimilarity {
		text += fmt.Sprintf(" (distance: %d)", similar.Distance)
	}

	_, err := api.SendMessage(ctx, &bot.SendMessageParams{
		ChatID:          msg.Chat.ID,
		Text:            text,
		ReplyParameters: &models.ReplyParameters{MessageID: msg.ID},
		ParseMode:       models.ParseModeMarkdown,
	})
	if err != nil {
		return fmt.Errorf("failed to send message: %w", err)
	}

	return nil
}

func (b *bayanBot) comparePicture(ctx context.Context, api *bot.Bot, msg *models.Message, pic models.PhotoSize) ([]*storage.SimilarMessage, error) {
	fingerprint, err := b.hashPicture(ctx, api, pic)
	if err != nil {
		return nil, fmt.Errorf("failed to hash pictures: %w", err)
	}

	filter := pictureMatchFilter(fingerprint, msg.ReplyToMessage.ID, storage.AllSimilar)
	similar, err := b.store.FindMsgPictureFilter(msg.Chat.ID, storage.AllSimilar, filter)
	if err != nil {
		return nil, fmt.Errorf("failed to find similar messages: %w", err)
	}
	return similar, nil
}

func (b *bayanBot) compareCmd(ctx context.Context, api *bot.Bot, update *models.Update) {
	msg := update.Message
	if msg.ID == 0 && msg.EphemeralMessageID == 0 || msg.EphemeralMessageID != 0 && (msg.From == nil || msg.From.ID == 0) {
		b.logger.Warn("missing comparison reply target")
		return
	}
	if err := b.compare(ctx, api, msg); err != nil {
		b.logger.Error("failed to compare", zap.Error(err))
	}
}

func (b *bayanBot) compare(ctx context.Context, api *bot.Bot, msg *models.Message) error {
	target := msg.ReplyToMessage
	if target == nil || len(target.Photo) == 0 && target.Video == nil {
		text := "Ответь на картинку/видео, которое хотите сравнить"
		if target != nil && target.Story != nil {
			text = "Дуров не дает мне работать со сторисами"
		}
		_, err := sendComparison(ctx, api, msg, text)
		return err
	}

	pendingID, err := acknowledgeComparison(ctx, api, msg)
	if err != nil {
		return err
	}
	hits, err := b.compareMedia(ctx, api, msg)
	if err != nil {
		if pendingID != 0 {
			if editErr := editComparison(ctx, api, msg, pendingID, "Не удалось сравнить"); editErr != nil {
				b.logger.Error("failed to edit comparison", zap.Error(editErr))
			}
		}
		return err
	}
	return b.replyComparison(ctx, api, msg, pendingID, hits)
}

func (b *bayanBot) compareMedia(ctx context.Context, api *bot.Bot, msg *models.Message) ([]*storage.SimilarMessage, error) {
	if photos := msg.ReplyToMessage.Photo; len(photos) > 0 {
		return b.comparePicture(ctx, api, msg, selectPhoto(photos))
	}
	return b.compareVideo(ctx, api, msg)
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

	img, err := jpeg.Decode(file)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to decode image: %w", err)
	}

	pHash, err = goimagehash.PerceptionHash(img)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get perception hash: %w", err)
	}

	dHash, err = goimagehash.DifferenceHash(img)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get perception hash: %w", err)
	}

	return pHash, dHash, nil
}

func (b *bayanBot) hashVideo(ctx context.Context, api *bot.Bot, video *models.Video) (pHashes, dHashes *storage.VideoHashes, err error) {
	var framesPHashes, framesDHashes *storage.VideoHashes
	processFrames := func(dirName string, files []os.DirEntry) error {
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
	file, err := b.downloadFile(ctx, api, video.FileID)
	if err != nil {
		return fmt.Errorf("failed to download file: %w", err)
	}

	// Create temp dir
	dirName := bot.RandomString(10)
	err = os.Mkdir(dirName, 0755)
	if err != nil {
		return fmt.Errorf("failed to create temp dir: %w", err)
	}

	// Cleanup
	defer func() {
		clErr := os.RemoveAll(dirName)
		if clErr != nil {
			b.logger.Error("failed to remove temp dir", zap.Error(err))
		}
	}()

	// Save video to temp dir
	fileName, err := saveVideoFile(file, dirName, video)
	if err != nil {
		return err
	}

	files, err := extractVideoFrames(ctx, fileName, dirName)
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
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(exit.Stderr) > 0 {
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

func averageVideoHashDistance(left, right *storage.VideoHashes) (int, error) {
	pairs := [][2]*goimagehash.ImageHash{
		{left.FrameA, right.FrameA},
		{left.FrameB, right.FrameB},
		{left.FrameC, right.FrameC},
		{left.FrameD, right.FrameD},
	}

	distance := 0
	for _, pair := range pairs {
		frameDistance, err := pair[0].Distance(pair[1])
		if err != nil {
			return 0, fmt.Errorf("failed to get distance: %w", err)
		}
		distance += frameDistance
	}

	return distance / 4, nil
}

func videoMatchFilter(p, d *storage.VideoHashes, currentID int, mode storage.SearchMode) func(*storage.MessageVideo) (match.Result, error) {
	return func(msg *storage.MessageVideo) (match.Result, error) {
		if msg.Msg.ID == currentID || (mode == storage.BestAutomatic && msg.Msg.ID > currentID) {
			return match.Result{}, nil
		}
		distance, err := averageVideoHashDistance(p, &msg.PHashes)
		if err != nil {
			return match.Result{}, err
		}
		if mode == storage.BestAutomatic {
			return match.Video(distance), nil
		}
		delta, err := averageVideoHashDistance(d, &msg.DHashes)
		if err != nil {
			return match.Result{}, err
		}
		return (match.Distance{P: distance, D: delta}).Comparison(), nil
	}
}

func (b *bayanBot) saveMatch(ctx context.Context, api *bot.Bot, message *models.Message, similar []*storage.SimilarMessage) error {
	if len(similar) == 0 {
		return nil
	}

	err := b.replyMatch(ctx, api, message, similar[0])
	if err != nil {
		return fmt.Errorf("failed to reply bayan: %w", err)
	}

	err = b.store.SaveBayanEvent(message, similar[0])
	if err != nil {
		return fmt.Errorf("failed to save bayan event: %w", err)
	}

	return nil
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

func (b *bayanBot) processVideo(ctx context.Context, api *bot.Bot, message *models.Message) error {
	if message.Video.FileSize > 20*1024*1024 {
		if message.Video.Thumbnail == nil {
			return nil
		}
		return b.processPicture(ctx, api, message, *message.Video.Thumbnail)
	}

	framesPHashes, framesDHashes, err := b.hashVideo(ctx, api, message.Video)
	if err != nil {
		return fmt.Errorf("failed to hash video: %w", err)
	}

	similar, err := b.store.FindMsgVideoFilter(
		message.Chat.ID,
		storage.BestAutomatic,
		videoMatchFilter(framesPHashes, framesDHashes, message.ID, storage.BestAutomatic),
	)
	if err != nil {
		return fmt.Errorf("failed to find similar messages: %w", err)
	}

	err = b.saveMatch(ctx, api, message, similar)
	if err != nil {
		return err
	}

	err = b.store.SaveMessageVideo(message, framesPHashes, framesDHashes)
	if err != nil {
		return fmt.Errorf("failed to save message: %w", err)
	}

	return nil
}

func (b *bayanBot) compareVideo(ctx context.Context, api *bot.Bot, message *models.Message) ([]*storage.SimilarMessage, error) {
	video := message.ReplyToMessage.Video
	if video.FileSize > 20*1024*1024 {
		if video.Thumbnail == nil {
			return nil, fmt.Errorf("video has no thumbnail")
		}
		return b.comparePicture(ctx, api, message, *video.Thumbnail)
	}

	framesPHashes, framesDHashes, err := b.hashVideo(ctx, api, video)
	if err != nil {
		return nil, fmt.Errorf("failed to hash video: %w", err)
	}

	similar, err := b.store.FindMsgVideoFilter(
		message.Chat.ID,
		storage.AllSimilar,
		videoMatchFilter(framesPHashes, framesDHashes, message.ReplyToMessage.ID, storage.AllSimilar),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to find similar messages: %w", err)
	}

	return similar, nil
}

func Run(ctx context.Context, token string, store *storage.Storage, logger *zap.Logger, config Config) error {
	bayanBot := newBayanBot(token, store, logger, config)
	opts := []bot.Option{
		bot.WithDefaultHandler(bayanBot.processMessage),
		bot.WithMessageTextHandler("/start", bot.MatchTypePrefix, bayanBot.startCmd),
		bot.WithMessageTextHandler("/compare", bot.MatchTypePrefix, bayanBot.compareCmd),
	}

	b, err := bot.New(token, opts...)
	if err != nil {
		return fmt.Errorf("create bot: %w", err)
	}

	b.Start(ctx)
	return nil
}
