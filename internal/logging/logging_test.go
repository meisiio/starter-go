package logging

import (
	"context"
	"testing"
)

func TestCorrelationIDContext(t *testing.T) {
	if got := CorrelationID(context.Background()); got != "" {
		t.Errorf("empty context CorrelationID = %q, want empty", got)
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
	LogJSON("INFO", "S6-RCN", "cid-1", "hello", nil)
	LogJSON("WARN", "S6-RCN", "cid-2", "warn", map[string]any{"count": 3})
}
