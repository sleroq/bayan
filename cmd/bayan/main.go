package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/Netflix/go-env"
	"github.com/sleroq/bayan/internal/bayan"
	"github.com/sleroq/bayan/internal/mtproto"
	"github.com/sleroq/bayan/internal/storage"
	"github.com/sleroq/bayan/internal/telemetry"
	"go.uber.org/zap"
)

type environment struct {
	TelegramToken   string  `env:"BOT_TOKEN,required"`
	TelegramAPIID   int     `env:"TELEGRAM_API_ID"`
	TelegramAPIHash string  `env:"TELEGRAM_API_HASH"`
	KekReplyChance  float64 `env:"KEK_REPLY_CHANCE,default=0.3"`
	ShowSimilarity  bool    `env:"SHOW_SIMILARITY,default=false"`
	DBPath          string  `env:"DB_PATH,default=bayan.db"`
	StatsAddr       string  `env:"BAYAN_STATS_ADDR"`
	StatsKey        string  `env:"BAYAN_STATS_KEY"`
	StatsChatID     string  `env:"BAYAN_STATS_CHAT_ID"`
	MetricsAddr     string  `env:"METRICS_ADDR"`
	OTLPEndpoint    string  `env:"OTEL_EXPORTER_OTLP_ENDPOINT"`
	ServiceName     string  `env:"OTEL_SERVICE_NAME,default=bayan"`
}

func main() {
	logger, err := zap.NewProduction()
	if err != nil {
		panic(err)
	}
	if err := run(logger); err != nil {
		logger.Fatal("failed to run bot", zap.Error(err))
	}
}

func run(logger *zap.Logger) error {
	var config environment
	if _, err := env.UnmarshalFromEnviron(&config); err != nil {
		return fmt.Errorf("unmarshal environment: %w", err)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	store, err := storage.New(config.DBPath)
	if err != nil {
		return fmt.Errorf("create storage: %w", err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			logger.Error("failed to close storage", zap.Error(err))
		}
	}()

	telConfig := telemetry.Config{
		MetricsAddr:  config.MetricsAddr,
		OTLPEndpoint: config.OTLPEndpoint,
		ServiceName:  config.ServiceName,
	}
	tel, err := telemetry.New(ctx, telConfig, logger, store.Ping)
	if err != nil {
		return fmt.Errorf("initialize telemetry: %w", err)
	}
	defer func() {
		shutdownCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if err := tel.Shutdown(shutdownCtx); err != nil {
			logger.Error("failed to shut down telemetry", zap.Error(err))
		}
	}()

	waitStats, err := config.startStats(ctx, cancel, store)
	if err != nil {
		return err
	}

	var wg sync.WaitGroup
	if config.MetricsAddr != "" {
		wg.Go(func() { updateDBMetrics(ctx, store, tel, logger) })
	}
	err = config.runBot(ctx, store, logger, tel)
	cancel()
	wg.Wait()
	return errors.Join(err, waitStats())
}

func (config environment) runBot(ctx context.Context, store *storage.Storage, logger *zap.Logger, tel *telemetry.Telemetry) error {
	botConfig := bayan.Config{
		KekReplyChance: config.KekReplyChance,
		ShowSimilarity: config.ShowSimilarity,
		Telemetry:      tel,
	}
	if config.TelegramAPIID == 0 && config.TelegramAPIHash == "" {
		return bayan.Run(ctx, config.TelegramToken, store, logger, botConfig)
	}
	client := mtproto.Config{
		APIID:       config.TelegramAPIID,
		APIHash:     config.TelegramAPIHash,
		SessionPath: config.DBPath + ".session",
	}
	runWithMTProto := func(ctx context.Context, api *mtproto.Client) error {
		botConfig.CheckDeleted = api.CheckDeleted
		workerCtx, stop := context.WithCancel(ctx)
		var wg sync.WaitGroup
		wg.Go(func() { api.BackfillDeletions(workerCtx, store, tel, logger) })
		err := bayan.Run(ctx, config.TelegramToken, store, logger, botConfig)
		stop()
		wg.Wait()
		return err
	}
	return client.Run(ctx, config.TelegramToken, store, logger, runWithMTProto)
}

func updateDBMetrics(ctx context.Context, store *storage.Storage, tel *telemetry.Telemetry, logger *zap.Logger) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		stats, err := store.DBStats(ctx)
		if err == nil {
			tel.SetDBMetrics(stats.PicturesFull, stats.PicturesLegacy, stats.Videos,
				stats.EventsDuplicate, stats.EventsRelated, stats.SizeBytes)
		} else if ctx.Err() == nil {
			logger.Warn("failed to read database metrics", zap.Error(err))
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
