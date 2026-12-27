package main

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"time"

	"github.com/lib/pq"
)

// ErrConflict indicates a concurrency or uniqueness conflict that maps to HTTP 409 CONFLICT.
var ErrConflict = errors.New("conflict")

// pgErrorCode extracts the 5-character PostgreSQL SQLSTATE code from err if present.
func pgErrorCode(err error) string {
	var pqErr *pq.Error
	if errors.As(err, &pqErr) {
		return string(pqErr.Code)
	}
	return ""
}

// isRetryablePgError returns true for transient PostgreSQL concurrency errors (40001, 40P01)
// where retrying the entire transaction from scratch is safe and expected.
func isRetryablePgError(err error) bool {
	code := pgErrorCode(err)
	return code == "40001" || code == "40P01"
}

// withTxRetry executes a full transaction function up to maxAttempts times when PostgreSQL
// reports serialization_failure (40001) or deadlock_detected (40P01).
// After exhausting attempts, it returns ErrConflict so callers respond with HTTP 409 (never 500).
func withTxRetry(ctx context.Context, maxAttempts int, fn func(context.Context) error) error {
	if maxAttempts < 1 {
		maxAttempts = 3
	}
	for attempt := 1; ; attempt++ {
		err := fn(ctx)
		if err == nil || !isRetryablePgError(err) {
			return err
		}
		if attempt >= maxAttempts {
			return fmt.Errorf("%w: concurrent database conflict after %d attempts (SQLSTATE %s)",
				ErrConflict, attempt, pgErrorCode(err))
		}
		delay := time.Duration(10+rand.Intn(40*attempt)) * time.Millisecond
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

// writeDBError maps PostgreSQL constraint and concurrency errors to RFC 9457 Problem Details
// so expected conflict/constraint errors never leak as HTTP 500.
func writeDBError(w http.ResponseWriter, r *http.Request, err error, fallbackTitle string) {
	if errors.Is(err, ErrConflict) {
		writeProblem(w, r, http.StatusConflict, "CONFLICT", "Conflict", err.Error())
		return
	}
	switch pgErrorCode(err) {
	case "23505": // unique_violation
		writeProblem(w, r, http.StatusConflict, "CONFLICT", "Duplicate Resource Conflict",
			"A conflicting record already exists for this resource. Reload and try again.")
	case "23514": // check_violation
		writeProblem(w, r, http.StatusUnprocessableEntity, "BUSINESS_RULE_VIOLATION", "Business Rule Violated",
			"The requested state change violates a database integrity rule.")
	case "40001", "40P01", "55P03": // serialization_failure, deadlock_detected, lock_not_available
		writeProblem(w, r, http.StatusConflict, "CONFLICT", "Concurrent Modification Conflict",
			"Another request modified this resource at the same time. Please reload and retry.")
	default:
		// The driver message can reveal schema and hosts: log it, do not send it.
		logJSON("ERROR", "S6-RCN", correlationID(r), "database error", map[string]any{"error": err.Error()})
		writeProblem(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", fallbackTitle, "The request could not be processed")
	}
}
