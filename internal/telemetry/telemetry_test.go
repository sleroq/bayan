package telemetry

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
)

func record(m *Telemetry) {
	m.IncUpdate("message", "ok")
	m.IncDetection("picture", "duplicate")
	m.ObserveStage("hash", 250*time.Millisecond)
	m.OCRInFlightInc()
	m.OCRInFlightInc()
	m.OCRInFlightDec()
	m.IncOCRResult("ok")
	m.IncAlbumFlush("ok")
	m.SetDBMetrics(1, 2, 3, 4, 5, 6)
	m.SetDeletionBackfill(10, 6, 2)
	m.IncDeletionError()
}

func TestNop(t *testing.T) {
	for _, m := range []*Telemetry{nil, NewNop()} {
		record(m)
		ctx, span := m.StartSpan(t.Context(), "update")
		if span.IsRecording() || m.TraceFields(ctx) != nil || m.Addr() != "" {
			t.Error("unexpected active telemetry")
		}
		span.End()
		if err := m.Shutdown(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

func get(t *testing.T, addr, path string, status int) string {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := res.Body.Close(); err != nil {
			t.Error(err)
		}
	}()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != status {
		t.Fatalf("%s: %s: %s", path, res.Status, data)
	}
	return string(data)
}

func TestHTTP(t *testing.T) {
	var unhealthy atomic.Bool
	check := func(ctx context.Context) error {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("missing health deadline")
		}
		if unhealthy.Load() {
			return errors.New("db unavailable")
		}
		return nil
	}

	m, err := New(t.Context(), Config{MetricsAddr: "127.0.0.1:0"}, zap.NewNop(), check)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := m.Shutdown(t.Context()); err != nil {
			t.Error(err)
		}
	}()
	if _, err := New(t.Context(), Config{MetricsAddr: m.Addr()}, nil, nil); err == nil {
		t.Fatal("expected synchronous bind error")
	}

	if body := get(t, m.Addr(), "/healthz", 200); body != "ok\n" {
		t.Errorf("healthy: %q", body)
	}
	unhealthy.Store(true)
	if body := get(t, m.Addr(), "/healthz", 503); body != "db unavailable\n" {
		t.Errorf("unhealthy: %q", body)
	}

	record(m)
	body := get(t, m.Addr(), "/metrics", 200)
	for _, want := range []string{
		"go_goroutines ",
		`bayan_updates_total{outcome="ok",type="message"} 1`,
		`bayan_detections_total{kind="duplicate",media_type="picture"} 1`,
		`bayan_stage_duration_seconds_sum{stage="hash"} 0.25`,
		`bayan_ocr_in_flight 1`,
		`bayan_ocr_results_total{outcome="ok"} 1`,
		`bayan_albums_flushed_total{outcome="ok"} 1`,
		`bayan_db_messages{format="full",media_type="picture"} 1`,
		`bayan_db_messages{format="legacy",media_type="picture"} 2`,
		`bayan_db_messages{format="full",media_type="video"} 3`,
		`bayan_db_events{kind="duplicate"} 4`,
		`bayan_db_events{kind="related"} 5`,
		`bayan_db_size_bytes 6`,
		`bayan_deletion_backfill_messages{state="total"} 10`,
		`bayan_deletion_backfill_messages{state="processed"} 6`,
		`bayan_deletion_backfill_messages{state="deleted"} 2`,
		`bayan_deletion_backfill_errors_total 1`,
	} {
		if !strings.Contains(body, "\n"+want) {
			t.Errorf("missing metric %s", want)
		}
	}
}

func TestExportOnShutdown(t *testing.T) {
	for _, scheme := range []string{"http", "bare"} {
		t.Run(scheme, func(t *testing.T) {
			testExport(t, scheme)
		})
	}
}

func testExport(t *testing.T, scheme string) {
	payload := make(chan []byte, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/traces" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		payload <- body
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	endpoint := srv.URL
	if scheme == "bare" {
		endpoint = strings.TrimPrefix(endpoint, "http://")
	}
	m, err := New(t.Context(), Config{OTLPEndpoint: endpoint}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, span := m.StartSpan(t.Context(), "handle.update", attribute.String("type", "message"))
	fields := m.TraceFields(ctx)
	span.End()
	shutdown, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := m.Shutdown(shutdown); err != nil {
		t.Fatal(err)
	}

	checkExport(t, fields, payload)
}

func checkExport(t *testing.T, fields []zap.Field, payload <-chan []byte) {
	t.Helper()
	if len(fields) != 2 || fields[0].Key != "trace_id" || fields[1].Key != "span_id" {
		t.Fatalf("unexpected fields: %v", fields)
	}
	tid, err := trace.TraceIDFromHex(fields[0].String)
	if err != nil {
		t.Fatal(err)
	}
	sid, err := trace.SpanIDFromHex(fields[1].String)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case body := <-payload:
		for _, want := range [][]byte{tid[:], sid[:], []byte("handle.update"), []byte("bayan"), []byte("message")} {
			if !bytes.Contains(body, want) {
				t.Errorf("missing %q in exported span", want)
			}
		}
	default:
		t.Fatal("shutdown did not flush span")
	}
}
