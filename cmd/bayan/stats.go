package main

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sleroq/bayan/internal/storage"
)

func (c environment) statsServer(ctx context.Context, store *storage.Storage) (*http.Server, error) {
	if c.StatsAddr == "" && c.StatsKey == "" && c.StatsChatID == "" {
		return nil, nil
	}
	chatID, err := strconv.ParseInt(c.StatsChatID, 10, 64)
	if c.StatsAddr == "" || strings.TrimSpace(c.StatsKey) == "" || err != nil || chatID == 0 {
		return nil, errors.New("stats requires BAYAN_STATS_ADDR, BAYAN_STATS_KEY and a nonzero BAYAN_STATS_CHAT_ID")
	}
	return &http.Server{
		Addr:              c.StatsAddr,
		Handler:           statsHandler(store, c.StatsKey, chatID),
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      2 * time.Minute,
		IdleTimeout:       time.Minute,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}, nil
}

func (c environment) startStats(ctx context.Context, cancel context.CancelFunc, store *storage.Storage) (func() error, error) {
	srv, err := c.statsServer(ctx, store)
	if err != nil {
		return nil, err
	}
	if srv == nil {
		return func() error { return nil }, nil
	}
	ln, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		return nil, fmt.Errorf("listen for stats: %w", err)
	}

	var serveErr, shutdownErr error
	var wg sync.WaitGroup
	wg.Go(func() {
		if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			serveErr = fmt.Errorf("serve stats: %w", err)
			cancel()
		}
	})
	wg.Go(func() {
		<-ctx.Done()
		shutdownCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			shutdownErr = fmt.Errorf("shut down stats: %w", err)
			_ = srv.Close()
		}
	})
	return func() error { wg.Wait(); return errors.Join(serveErr, shutdownErr) }, nil
}

func statsHandler(store *storage.Storage, key string, chatID int64) http.Handler {
	want := sha256.Sum256([]byte("Bearer " + key))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/bayan" {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		got := sha256.Sum256([]byte(r.Header.Get("Authorization")))
		if len(r.Header.Values("Authorization")) != 1 || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		generated := time.Now().UTC()
		messages, err := store.StatsSnapshot(r.Context(), chatID)
		if err != nil {
			http.Error(w, "snapshot unavailable", http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/x-ndjson")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Vary", "Accept-Encoding")
		var out io.Writer = w
		if acceptsGzip(r.Header.Values("Accept-Encoding")) {
			w.Header().Set("Content-Encoding", "gzip")
			gz := gzip.NewWriter(w)
			defer func() { _ = gz.Close() }()
			out = gz
		}
		if err := writeSnapshot(out, chatID, generated, messages); err != nil {
			panic(http.ErrAbortHandler)
		}
	})
}

func acceptsGzip(headers []string) bool {
	wildcard := false
	for _, header := range headers {
		for item := range strings.SplitSeq(header, ",") {
			coding, params, err := mime.ParseMediaType(item)
			if err != nil {
				continue
			}
			accepted := true
			if value, ok := params["q"]; ok {
				q, err := strconv.ParseFloat(value, 64)
				accepted = err == nil && q > 0 && q <= 1
			}
			switch coding {
			case "gzip":
				return accepted
			case "*":
				wildcard = accepted
			}
		}
	}
	return wildcard
}

func writeSnapshot(w io.Writer, chatID int64, generated time.Time, messages []storage.IndexedMessage) error {
	enc := json.NewEncoder(w)
	manifest := struct {
		Source      string `json:"source"`
		Version     int    `json:"version"`
		ChatID      int64  `json:"chatId"`
		GeneratedAt string `json:"generatedAt"`
	}{"bayan", 1, chatID, generated.Format("2006-01-02T15:04:05.000Z")}
	if err := enc.Encode(manifest); err != nil {
		return err
	}
	for _, msg := range messages {
		media := "picture"
		if msg.IsVideo {
			media = "video"
		}
		record := struct {
			MessageID int                `json:"messageId"`
			MediaType string             `json:"mediaType"`
			Match     *storage.Detection `json:"match"`
		}{msg.MessageID, media, msg.Match}
		if err := enc.Encode(record); err != nil {
			return err
		}
	}
	return enc.Encode(struct {
		Count int `json:"count"`
	}{len(messages)})
}
