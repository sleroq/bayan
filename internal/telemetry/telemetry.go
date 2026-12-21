package telemetry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"
)

type Config struct {
	ServiceName  string
	OTLPEndpoint string
	MetricsAddr  string
}

type Telemetry struct {
	provider                                *sdktrace.TracerProvider
	tracer                                  trace.Tracer
	server                                  *http.Server
	updates, detections, ocrResults, albums *prometheus.CounterVec
	stages                                  *prometheus.HistogramVec
	ocrInFlight, dbSize                     prometheus.Gauge
	messages, events                        *prometheus.GaugeVec
	deletionBackfill                        *prometheus.GaugeVec
	deletionErrors                          prometheus.Counter
}

func NewNop() *Telemetry { return &Telemetry{} }

func New(ctx context.Context, cfg Config, logger *zap.Logger, healthCheck func(context.Context) error) (*Telemetry, error) {
	t := &Telemetry{}
	if cfg.OTLPEndpoint != "" {
		if cfg.ServiceName == "" {
			cfg.ServiceName = "bayan"
		}
		provider, err := newProvider(ctx, cfg)
		if err != nil {
			return nil, err
		}
		t.provider = provider
		t.tracer = provider.Tracer(cfg.ServiceName)
	}
	if cfg.MetricsAddr == "" {
		return t, nil
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", cfg.MetricsAddr)
	if err != nil {
		return nil, errors.Join(err, t.Shutdown(ctx))
	}
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(t.registry(), promhttp.HandlerOpts{}))
	mux.HandleFunc("GET /healthz", healthHandler(healthCheck))
	t.server = &http.Server{Addr: ln.Addr().String(), Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := t.server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) && logger != nil {
			logger.Error("telemetry server stopped", zap.Error(err))
		}
	}()
	return t, nil
}

func healthHandler(check func(context.Context) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if check != nil {
			ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
			defer cancel()
			if err := check(ctx); err != nil {
				http.Error(w, err.Error(), http.StatusServiceUnavailable)
				return
			}
		}
		_, _ = io.WriteString(w, "ok\n")
	}
}

func (t *Telemetry) Addr() string {
	if t == nil || t.server == nil {
		return ""
	}
	return t.server.Addr
}

func (t *Telemetry) Shutdown(ctx context.Context) error {
	if t == nil {
		return nil
	}
	var serverErr, traceErr error
	if t.server != nil {
		serverErr = t.server.Shutdown(ctx)
	}
	if t.provider != nil {
		traceErr = t.provider.Shutdown(ctx)
	}
	return errors.Join(serverErr, traceErr)
}

func newProvider(ctx context.Context, cfg Config) (*sdktrace.TracerProvider, error) {
	endpoint := cfg.OTLPEndpoint
	if !strings.Contains(endpoint, "://") {
		endpoint = "http://" + endpoint
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("invalid OTLP HTTP endpoint: %q", cfg.OTLPEndpoint)
	}
	if u.Path == "" || u.Path == "/" {
		u.Path = "/v1/traces"
	}
	exporter, err := otlptracehttp.New(ctx, otlptracehttp.WithEndpointURL(u.String()))
	if err != nil {
		return nil, fmt.Errorf("create OTLP exporter: %w", err)
	}
	return sdktrace.NewTracerProvider(
		sdktrace.WithResource(resource.NewSchemaless(semconv.ServiceName(cfg.ServiceName))),
		sdktrace.WithBatcher(exporter),
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
	), nil
}

func (t *Telemetry) StartSpan(ctx context.Context, name string, attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	if t == nil || t.tracer == nil {
		return noop.Tracer{}.Start(ctx, name)
	}
	return t.tracer.Start(ctx, name, trace.WithAttributes(attrs...))
}

func (*Telemetry) TraceFields(ctx context.Context) []zap.Field {
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() {
		return nil
	}
	return []zap.Field{zap.String("trace_id", sc.TraceID().String()), zap.String("span_id", sc.SpanID().String())}
}

func (t *Telemetry) registry() *prometheus.Registry {
	counter := func(name, help string, labels ...string) *prometheus.CounterVec {
		return prometheus.NewCounterVec(prometheus.CounterOpts{Name: name, Help: help}, labels)
	}
	t.updates = counter("bayan_updates_total", "Telegram updates processed.", "type", "outcome")
	t.detections = counter("bayan_detections_total", "Media matches detected.", "media_type", "kind")
	stageOpts := prometheus.HistogramOpts{
		Name: "bayan_stage_duration_seconds", Help: "Processing time per stage in seconds.",
		Buckets: []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30},
	}
	t.stages = prometheus.NewHistogramVec(stageOpts, []string{"stage"})
	t.ocrInFlight = prometheus.NewGauge(prometheus.GaugeOpts{Name: "bayan_ocr_in_flight", Help: "OCR jobs in progress."})
	t.ocrResults = counter("bayan_ocr_results_total", "OCR jobs completed.", "outcome")
	t.albums = counter("bayan_albums_flushed_total", "Albums flushed.", "outcome")

	messages := prometheus.GaugeOpts{Name: "bayan_db_messages", Help: "Stored media messages."}
	events := prometheus.GaugeOpts{Name: "bayan_db_events", Help: "Stored detection events."}
	t.messages = prometheus.NewGaugeVec(messages, []string{"media_type", "format"})
	t.events = prometheus.NewGaugeVec(events, []string{"kind"})
	t.dbSize = prometheus.NewGauge(prometheus.GaugeOpts{Name: "bayan_db_size_bytes", Help: "Database size in bytes."})
	backfill := prometheus.GaugeOpts{
		Name: "bayan_deletion_backfill_messages", Help: "Persistent progress of the historical message check.",
	}
	t.deletionBackfill = prometheus.NewGaugeVec(backfill, []string{"state"})
	t.deletionErrors = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "bayan_deletion_backfill_errors_total", Help: "Failed attempts to check historical messages.",
	})
	reg := prometheus.NewRegistry()
	reg.MustRegister(t.deletionBackfill, t.deletionErrors)
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		t.updates, t.detections, t.stages, t.ocrInFlight, t.ocrResults, t.albums, t.messages, t.events, t.dbSize)
	return reg
}

func (t *Telemetry) SetDeletionBackfill(total, processed, removed int64) {
	if t == nil || t.deletionBackfill == nil {
		return
	}
	t.deletionBackfill.WithLabelValues("total").Set(float64(total))
	t.deletionBackfill.WithLabelValues("processed").Set(float64(processed))
	t.deletionBackfill.WithLabelValues("deleted").Set(float64(removed))
}

func (t *Telemetry) IncDeletionError() {
	if t != nil && t.deletionErrors != nil {
		t.deletionErrors.Inc()
	}
}

func (t *Telemetry) IncUpdate(updateType, outcome string) {
	if t != nil && t.updates != nil {
		t.updates.WithLabelValues(updateType, outcome).Inc()
	}
}

func (t *Telemetry) IncDetection(mediaType, kind string) {
	if t != nil && t.detections != nil {
		t.detections.WithLabelValues(mediaType, kind).Inc()
	}
}

func (t *Telemetry) ObserveStage(stage string, elapsed time.Duration) {
	if t != nil && t.stages != nil {
		t.stages.WithLabelValues(stage).Observe(elapsed.Seconds())
	}
}

func (t *Telemetry) OCRInFlightInc() {
	if t != nil && t.ocrInFlight != nil {
		t.ocrInFlight.Inc()
	}
}

func (t *Telemetry) OCRInFlightDec() {
	if t != nil && t.ocrInFlight != nil {
		t.ocrInFlight.Dec()
	}
}

func (t *Telemetry) IncOCRResult(outcome string) {
	if t != nil && t.ocrResults != nil {
		t.ocrResults.WithLabelValues(outcome).Inc()
	}
}

func (t *Telemetry) IncAlbumFlush(outcome string) {
	if t != nil && t.albums != nil {
		t.albums.WithLabelValues(outcome).Inc()
	}
}

func (t *Telemetry) SetDBMetrics(picturesFull, picturesLegacy, videos, eventsDup, eventsRel, sizeBytes int64) {
	if t == nil || t.messages == nil {
		return
	}
	t.messages.WithLabelValues("picture", "full").Set(float64(picturesFull))
	t.messages.WithLabelValues("picture", "legacy").Set(float64(picturesLegacy))
	t.messages.WithLabelValues("video", "full").Set(float64(videos))
	t.events.WithLabelValues("duplicate").Set(float64(eventsDup))
	t.events.WithLabelValues("related").Set(float64(eventsRel))
	t.dbSize.Set(float64(sizeBytes))
}
