package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"time"

	"github.com/lib/pq"
)

// Concurrency and idempotency sentinel errors.
var (
	ErrConflict             = errors.New("conflict")
	ErrIdempotencyKeyReused = errors.New("idempotency key reused with different payload")
	ErrIdempotencyInFlight  = errors.New("idempotency key request still in progress")
)

// StoredIdempotencyResponse holds a previously committed idempotent response.
type StoredIdempotencyResponse struct {
	StatusCode   int
	ResponseBody []byte
}

// PgErrorCode extracts the 5-character PostgreSQL SQLSTATE code from err, if present.
func PgErrorCode(err error) string {
	var pqErr *pq.Error
	if errors.As(err, &pqErr) {
		return string(pqErr.Code)
	}
	return ""
}

// IsRetryablePgError returns true for transient PostgreSQL concurrency errors (40001, 40P01).
func IsRetryablePgError(err error) bool {
	code := PgErrorCode(err)
	return code == "40001" || code == "40P01"
}

// WithTxRetry executes fn up to maxAttempts times on serialization_failure or deadlock_detected.
func WithTxRetry(ctx context.Context, maxAttempts int, fn func(context.Context) error) error {
	if maxAttempts < 1 {
		maxAttempts = 3
	}
	for attempt := 1; ; attempt++ {
		err := fn(ctx)
		if err == nil || !IsRetryablePgError(err) {
			return err
		}
		if attempt >= maxAttempts {
			return fmt.Errorf("%w: concurrent database conflict after %d attempts (SQLSTATE %s)",
				ErrConflict, attempt, PgErrorCode(err))
		}
		delay := time.Duration(10+rand.Intn(40*attempt)) * time.Millisecond
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

// CanonicalRequestHash computes a SHA-256 hash independent of JSON formatting or key ordering.
func CanonicalRequestHash(rawBody []byte) string {
	trimmed := bytes.TrimSpace(rawBody)
	if len(trimmed) == 0 {
		sum := sha256.Sum256([]byte("{}"))
		return hex.EncodeToString(sum[:])
	}
	var parsed any
	if err := json.Unmarshal(trimmed, &parsed); err == nil {
		if canonical, err := json.Marshal(parsed); err == nil {
			sum := sha256.Sum256(canonical)
			return hex.EncodeToString(sum[:])
		}
	}
	sum := sha256.Sum256(trimmed)
	return hex.EncodeToString(sum[:])
}

// CheckStoredIdempotency looks up an existing Idempotency-Key record.
func CheckStoredIdempotency(
	ctx context.Context,
	q interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	},
	key, op, reqHash string,
) (*StoredIdempotencyResponse, error) {
	var (
		storedHash string
		statusCode sql.NullInt64
		body       []byte
	)
	err := q.QueryRowContext(ctx, `
		SELECT request_hash, status_code, response_body
		FROM idempotency_keys
		WHERE key = $1 AND operation = $2
	`, key, op).Scan(&storedHash, &statusCode, &body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if storedHash != reqHash {
		return nil, ErrIdempotencyKeyReused
	}
	if !statusCode.Valid {
		return nil, ErrIdempotencyInFlight
	}
	return &StoredIdempotencyResponse{
		StatusCode:   int(statusCode.Int64),
		ResponseBody: body,
	}, nil
}

// ClaimIdempotencyTx serializes concurrent requests sharing (key, op) inside the business transaction.
func ClaimIdempotencyTx(
	ctx context.Context,
	tx *sql.Tx,
	key, op, reqHash string,
) (*StoredIdempotencyResponse, error) {
	res, err := tx.ExecContext(ctx, `
		INSERT INTO idempotency_keys (key, operation, request_hash)
		VALUES ($1, $2, $3)
		ON CONFLICT (key, operation) DO NOTHING
	`, key, op, reqHash)
	if err != nil {
		return nil, fmt.Errorf("insert idempotency key: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("idempotency rows affected: %w", err)
	}
	if affected == 1 {
		return nil, nil
	}
	return CheckStoredIdempotency(ctx, tx, key, op, reqHash)
}

// StartHousekeeping periodically prunes expired idempotency keys (24h) and old published outbox rows (7d).
func StartHousekeeping(ctx context.Context, db *sql.DB) {
	ticker := time.NewTicker(1 * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if db == nil {
				continue
			}
			_, _ = db.ExecContext(ctx, `DELETE FROM idempotency_keys WHERE created_at < NOW() - INTERVAL '24 hours'`)
			_, _ = db.ExecContext(ctx, `DELETE FROM outbox WHERE published_at IS NOT NULL AND published_at < NOW() - INTERVAL '7 days'`)
		}
	}
}
