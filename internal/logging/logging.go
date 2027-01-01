package logging

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"sync"
	"time"

	"go.opentelemetry.io/otel/trace"
)

type contextKey string

// CorrelationKey is the context key for X-Correlation-ID.
const CorrelationKey contextKey = "correlation_id"

// CorrelationIDPattern enforces a safe shape and length <= 64 (required by S2 Ledger).
var CorrelationIDPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,64}$`)

var (
	outputMu sync.Mutex
	output   io.Writer = os.Stdout
)

// SetOutput swaps the structured log writer (primarily for tests) and returns a restore callback.
func SetOutput(w io.Writer) func() {
	outputMu.Lock()
	prev := output
	if w != nil {
		output = w
	}
	outputMu.Unlock()
	return func() {
		outputMu.Lock()
		output = prev
		outputMu.Unlock()
	}
}

// WithCorrelationID returns a derived context carrying cid.
func WithCorrelationID(ctx context.Context, cid string) context.Context {
	return context.WithValue(ctx, CorrelationKey, cid)
}

// CorrelationID retrieves X-Correlation-ID from ctx.
func CorrelationID(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	cid, _ := ctx.Value(CorrelationKey).(string)
	return cid
}

// LogJSON writes a structured JSON log line to stdout (GEN-11).
// Never pass secrets, tokens, or raw passwords in extra.
func LogJSON(level, service, cid, msg string, extra map[string]any) {
	LogJSONContext(context.Background(), level, service, cid, msg, extra)
}

// LogJSONContext writes a structured JSON log line and includes trace_id when ctx carries an active span.
func LogJSONContext(ctx context.Context, level, service, cid, msg string, extra map[string]any) {
	entry := map[string]any{
		"level":          level,
		"timestamp":      time.Now().UTC().Format(time.RFC3339),
		"service":        service,
		"correlation_id": cid,
		"message":        msg,
	}
	if ctx != nil {
		if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
			entry["trace_id"] = sc.TraceID().String()
		}
	}
	for k, v := range extra {
		entry[k] = v
	}
	data, _ := json.Marshal(entry)
	outputMu.Lock()
	_, _ = fmt.Fprintln(output, string(data))
	outputMu.Unlock()
}
