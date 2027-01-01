package logging

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"go.opentelemetry.io/otel/trace"
)

func TestCorrelationIDContext(t *testing.T) {
	if got := CorrelationID(context.Background()); got != "" {
		t.Errorf("empty context CorrelationID = %q, want empty", got)
	}
	if got := CorrelationID(nil); got != "" { //nolint:staticcheck
		t.Errorf("nil context CorrelationID = %q, want empty", got)
	}
	ctx := WithCorrelationID(context.Background(), "cid-123_abc.45:6")
	if got := CorrelationID(ctx); got != "cid-123_abc.45:6" {
		t.Errorf("CorrelationID = %q, want cid-123_abc.45:6", got)
	}
}

func TestCorrelationIDPattern(t *testing.T) {
	for _, valid := range []string{"abc-123", "0192a7e5-3b0d-7c55-9a51-0c7e2b1d8f40", "req:1.2_3"} {
		if !CorrelationIDPattern.MatchString(valid) {
			t.Errorf("expected valid: %q", valid)
		}
	}
	for _, bad := range []string{"", "<script>", "has space", "a\"b", string(make([]byte, 65))} {
		if CorrelationIDPattern.MatchString(bad) {
			t.Errorf("expected invalid: %q", bad)
		}
	}
}

func TestLogJSONHandlesNilAndExtra(t *testing.T) {
	var buf bytes.Buffer
	defer SetOutput(&buf)()

	LogJSON("INFO", "S6-RCN", "cid-1", "hello", nil)
	LogJSON("WARN", "S6-RCN", "cid-2", "warn", map[string]any{"count": 3})

	lines := bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n"))
	if len(lines) != 2 {
		t.Fatalf("got %d lines, want 2", len(lines))
	}
	var first map[string]any
	if err := json.Unmarshal(lines[0], &first); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, hasTrace := first["trace_id"]; hasTrace {
		t.Errorf("expected no trace_id without active span, got %v", first["trace_id"])
	}
}

func TestLogJSONContextIncludesTraceID(t *testing.T) {
	var buf bytes.Buffer
	defer SetOutput(&buf)()

	tid, _ := trace.TraceIDFromHex("4bf92f3577b34da6a3ce929d0e0e4736")
	sid, _ := trace.SpanIDFromHex("00f067aa0ba902b7")
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    tid,
		SpanID:     sid,
		TraceFlags: trace.FlagsSampled,
	})
	ctx := trace.ContextWithSpanContext(context.Background(), sc)

	LogJSONContext(ctx, "INFO", "S6-RCN", "check-1", "traced", map[string]any{"ok": true})

	var entry map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &entry); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if entry["trace_id"] != tid.String() {
		t.Errorf("trace_id = %v, want %s", entry["trace_id"], tid.String())
	}
	if entry["correlation_id"] != "check-1" {
		t.Errorf("correlation_id = %v, want check-1", entry["correlation_id"])
	}
}
