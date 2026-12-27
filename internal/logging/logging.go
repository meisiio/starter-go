package logging

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"time"
)

type contextKey string

// CorrelationKey is the context key for X-Correlation-ID.
const CorrelationKey contextKey = "correlation_id"

// CorrelationIDPattern enforces a safe shape and length <= 64 (required by S2 Ledger).
var CorrelationIDPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,64}$`)

// WithCorrelationID returns a derived context carrying cid.
func WithCorrelationID(ctx context.Context, cid string) context.Context {
	return context.WithValue(ctx, CorrelationKey, cid)
}

// CorrelationID retrieves X-Correlation-ID from ctx.
func CorrelationID(ctx context.Context) string {
	cid, _ := ctx.Value(CorrelationKey).(string)
	return cid
}

// LogJSON writes a structured JSON log line to stdout (GEN-11).
// Never pass secrets, tokens, or raw passwords in extra.
func LogJSON(level, service, cid, msg string, extra map[string]any) {
	entry := map[string]any{
		"level":          level,
		"timestamp":      time.Now().UTC().Format(time.RFC3339),
		"service":        service,
		"correlation_id": cid,
		"message":        msg,
	}
	for k, v := range extra {
		entry[k] = v
	}
	data, _ := json.Marshal(entry)
	fmt.Println(string(data))
}
