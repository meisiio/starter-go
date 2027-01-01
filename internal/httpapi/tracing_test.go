package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"example.com/softwarelab/starter/internal/clients"
	"example.com/softwarelab/starter/internal/logging"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestTracingRecordsSpanLogsTraceIDAndPropagatesTraceparent(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	prevTP := otel.GetTracerProvider()
	prevProp := otel.GetTextMapPropagator()
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}))
	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
	})

	var logBuf bytes.Buffer
	defer logging.SetOutput(&logBuf)()

	s := noDBServer()
	rec := doReq(testAuth(s, s.Routes()), http.MethodGet, "/health", map[string]string{
		"X-Correlation-ID": "check-1",
	})
	wantStatus(t, rec, http.StatusOK)

	spans := exporter.GetSpans()
	if len(spans) == 0 {
		t.Fatal("expected at least one recorded span for GET /health")
	}
	wantTraceID := spans[0].SpanContext.TraceID().String()
	if len(wantTraceID) != 32 {
		t.Fatalf("unexpected trace_id %q", wantTraceID)
	}

	var matched bool
	for _, line := range strings.Split(strings.TrimSpace(logBuf.String()), "\n") {
		if line == "" {
			continue
		}
		var entry map[string]any
		if json.Unmarshal([]byte(line), &entry) == nil &&
			entry["correlation_id"] == "check-1" &&
			entry["trace_id"] == wantTraceID {
			matched = true
			break
		}
	}
	if !matched {
		t.Fatalf("expected JSON log line with correlation_id=check-1 and trace_id=%s, got:\n%s", wantTraceID, logBuf.String())
	}

	// Verify outbound pooled HTTP client injects W3C traceparent header.
	var gotTraceparent string
	neighbor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotTraceparent = r.Header.Get("traceparent")
		w.WriteHeader(http.StatusOK)
	}))
	defer neighbor.Close()

	ctx, parentSpan := otel.Tracer("test").Start(context.Background(), "outbound-check")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, neighbor.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := clients.NewPooledHTTPClient(2 * time.Second).Do(req)
	parentSpan.End()
	if err != nil {
		t.Fatalf("outbound request failed: %v", err)
	}
	_ = resp.Body.Close()

	parentTraceID := parentSpan.SpanContext().TraceID().String()
	if !strings.Contains(gotTraceparent, parentTraceID) {
		t.Fatalf("expected outbound traceparent to contain %s, got %q", parentTraceID, gotTraceparent)
	}
}
