package main

import (
	"context"
	"database/sql"
	"embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	_ "time/tzdata" // Asia/Tehran must resolve inside the scratch image (GEN-05)

	"github.com/google/uuid"
	_ "github.com/lib/pq"
)

// API documents are compiled into the binary: the runtime image is FROM scratch.
//
//go:embed openapi/reconciliation.yaml docs/swagger.yaml docs/swagger.json
var docFiles embed.FS

func serveDoc(path, contentType string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		data, err := docFiles.ReadFile(path)
		if err != nil {
			writeProblem(w, r, http.StatusNotFound, "NOT_FOUND", "Resource not found", "document not available")
			return
		}
		w.Header().Set("Content-Type", contentType)
		_, _ = w.Write(data)
	}
}

// @title           LabBank - S6-RCN Reconciliation & Exceptions Service API
// @version         1.0.0
// @description     Official OpenAPI Specification for LabBank Reconciliation & Exceptions Service (S6-RCN).
// @contact.name    reza.shalchian
// @contact.email   rezammh823@gmail.com
// @host            localhost:8086
// @BasePath        /

// HealthResponse represents process liveness status.
type HealthResponse struct {
	Status    string `json:"status" example:"ok"`
	Service   string `json:"service" example:"S6-RCN"`
	Version   string `json:"version" example:"1.0.0"`
	Timestamp string `json:"timestamp" example:"2026-10-25T16:51:29Z"`
}

// ReadyResponse represents readiness of dependencies such as PostgreSQL.
type ReadyResponse struct {
	Status    string `json:"status" example:"ready"`
	Service   string `json:"service" example:"S6-RCN"`
	Database  string `json:"database" example:"connected"`
	Timestamp string `json:"timestamp" example:"2026-10-25T16:51:29Z"`
}

// ExceptionsResponse represents a paginated list of discrepancy exceptions.
type ExceptionsResponse struct {
	Items      []Discrepancy `json:"items"`
	NextCursor *string       `json:"next_cursor"`
}

// ReconciliationJob represents a reconciliation execution job result.
type ReconciliationJob struct {
	ID                    string     `json:"id" example:"a1b2c3d4-e5f6-7890-abcd-ef1234567890"`
	Status                string     `json:"status" example:"COMPLETED"`
	FromTime              time.Time  `json:"from_time"`
	ToTime                time.Time  `json:"to_time"`
	MatchedCount          int        `json:"matched_count" example:"350"`
	DiscrepancyCount      int        `json:"discrepancy_count" example:"0"`
	TotalAmountReconciled Money      `json:"total_amount_reconciled"`
	CreatedAt             time.Time  `json:"created_at"`
	CompletedAt           *time.Time `json:"completed_at,omitempty"`
	ErrorMessage          *string    `json:"error_message,omitempty"`
}

// Config holds runtime configuration loaded from environment variables (GEN-12).
type Config struct {
	ServiceName          string
	ListenAddr           string
	DBHost               string
	DBPort               string
	DBUser               string
	DBPassword           string
	DBName               string
	DBSSLMode            string
	S2BaseURL            string
	S3BaseURL            string
	S5BaseURL            string
	LedgerTimeoutMs      int
	PaymentTimeoutMs     int
	SettlementTimeoutMs  int
	RabbitMQURL          string
	OutboxPollIntervalMs int

	// Reversal approvals (CSTAR-31).
	ApprovalTTLMinutes int    // validity of an issued approval
	S2ReverseToken     string // Bearer token S6 uses to call the S2 reverse endpoint (scope ledger.reverse)

	// Session 12: identities of callers. Only SHA-256 hashes, never the keys themselves.
	Operators           string   // "name:sha256hex,..." (RCN_OPERATORS)
	S2ApprovalsKeyHash  string   // key S2 sends to /approvals/*
	S1ExceptionsKeyHash string   // key S1 sends to /accounts/{id}/exceptions
	CORSOrigins         []string // browser origins allowed by CORS; empty = CORS off
}

// keyHash returns the hash of a service key: NAME_SHA256 if set, otherwise the hash of the
// first non-empty variable of names. The raw key is not kept.
func keyHash(name string, names ...string) string {
	if h := strings.TrimSpace(os.Getenv(name + "_SHA256")); h != "" {
		return h
	}
	for _, n := range append([]string{name}, names...) {
		if v := os.Getenv(n); v != "" {
			return hashToken(v)
		}
	}
	return ""
}

// parseOrigins reads a comma-separated allow-list. "*" is never accepted.
func parseOrigins(raw string) []string {
	var out []string
	for _, o := range strings.Split(raw, ",") {
		if o = strings.TrimSuffix(strings.TrimSpace(o), "/"); o != "" && o != "*" {
			out = append(out, o)
		}
	}
	return out
}

func envInt(key string, fallback int) int {
	if raw := os.Getenv(key); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			return n
		}
	}
	return fallback
}

func loadConfig() Config {
	serviceName := os.Getenv("SERVICE_NAME")
	if serviceName == "" {
		serviceName = "S6-RCN"
	}
	listenAddr := os.Getenv("LISTEN_ADDR")
	if listenAddr == "" {
		if port := os.Getenv("PORT"); port != "" {
			listenAddr = ":" + strings.TrimPrefix(port, ":")
		} else {
			listenAddr = ":8086"
		}
	}
	dbHost := os.Getenv("DB_HOST")
	if dbHost == "" {
		dbHost = "127.0.0.1"
	}
	dbPort := os.Getenv("DB_PORT")
	if dbPort == "" {
		dbPort = "5432"
	}
	dbUser := os.Getenv("DB_USER")
	if dbUser == "" {
		dbUser = "postgres"
	}
	dbPassword := os.Getenv("DB_PASSWORD")
	if dbPassword == "" {
		dbPassword = "postgres"
	}
	dbName := os.Getenv("DB_NAME")
	if dbName == "" {
		dbName = "labbank_s6"
	}
	dbSSLMode := os.Getenv("DB_SSLMODE")
	if dbSSLMode == "" {
		dbSSLMode = "disable"
	}
	s2BaseURL := os.Getenv("S2_LEDGER_BASE_URL")
	if s2BaseURL == "" {
		s2BaseURL = DefaultS2BaseURL
	}
	s3BaseURL := os.Getenv("S3_PAYMENT_BASE_URL")
	if s3BaseURL == "" {
		s3BaseURL = DefaultS3BaseURL
	}
	s5BaseURL := os.Getenv("S5_SETTLEMENT_BASE_URL")
	if s5BaseURL == "" {
		s5BaseURL = DefaultS5BaseURL
	}

	return Config{
		ServiceName:          serviceName,
		ListenAddr:           listenAddr,
		DBHost:               dbHost,
		DBPort:               dbPort,
		DBUser:               dbUser,
		DBPassword:           dbPassword,
		DBName:               dbName,
		DBSSLMode:            dbSSLMode,
		S2BaseURL:            s2BaseURL,
		S3BaseURL:            s3BaseURL,
		S5BaseURL:            s5BaseURL,
		LedgerTimeoutMs:      envInt("LEDGER_TIMEOUT_MS", defaultUpstreamTimeoutMs),
		PaymentTimeoutMs:     envInt("PAYMENT_TIMEOUT_MS", defaultUpstreamTimeoutMs),
		SettlementTimeoutMs:  envInt("SETTLEMENT_TIMEOUT_MS", defaultUpstreamTimeoutMs),
		RabbitMQURL:          os.Getenv("RABBITMQ_URL"),
		OutboxPollIntervalMs: envInt("OUTBOX_POLL_INTERVAL_MS", 500),
		ApprovalTTLMinutes:   envInt("APPROVAL_TTL_MINUTES", 30),
		S2ReverseToken:       os.Getenv("S2_REVERSE_TOKEN"),
		Operators:            os.Getenv("RCN_OPERATORS"),
		// APPROVALS_CONSUME_TOKEN is the pre-session-12 name, still accepted.
		S2ApprovalsKeyHash:  keyHash("S2_TO_S6_APPROVALS_KEY", "APPROVALS_CONSUME_TOKEN"),
		S1ExceptionsKeyHash: keyHash("S1_TO_S6_EXCEPTIONS_KEY"),
		CORSOrigins:         parseOrigins(os.Getenv("CORS_ALLOWED_ORIGINS")),
	}
}

// Server holds application state and dependencies.
type Server struct {
	cfg         Config
	db          *sql.DB
	s2Client    *S2Client
	s3Client    *S3Client
	s5Client    *S5Client
	outboxRelay *OutboxRelay

	auth     *Authenticator
	authOnce sync.Once
}

// ProblemDetails represents RFC 9457 error response (GEN-06).
type ProblemDetails struct {
	Type          string `json:"type"`
	Title         string `json:"title"`
	Status        int    `json:"status"`
	Code          string `json:"code"`
	Detail        string `json:"detail"`
	CorrelationID string `json:"correlation_id,omitempty"`
}

func writeProblem(w http.ResponseWriter, r *http.Request, status int, code, title, detail string) {
	cid, _ := r.Context().Value(correlationKey).(string)
	p := ProblemDetails{
		Type:          fmt.Sprintf("https://errors.labbank.example/%s", strings.ReplaceAll(strings.ToLower(code), "_", "-")),
		Title:         title,
		Status:        status,
		Code:          code,
		Detail:        detail,
		CorrelationID: cid,
	}
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(p)
}

// correlationID returns the X-Correlation-ID stored in the request context by correlationMiddleware.
func correlationID(r *http.Request) string {
	cid, _ := r.Context().Value(correlationKey).(string)
	return cid
}

// Structured JSON log entry (GEN-11).
type logEntry struct {
	Level         string `json:"level"`
	Timestamp     string `json:"timestamp"`
	Service       string `json:"service"`
	CorrelationID string `json:"correlation_id,omitempty"`
	Message       string `json:"message"`
	Method        string `json:"method,omitempty"`
	Path          string `json:"path,omitempty"`
	Status        int    `json:"status,omitempty"`
	DurationMs    int64  `json:"duration_ms,omitempty"`
}

func logJSON(level, service, cid, msg string, extra map[string]any) {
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

type contextKey string

const correlationKey contextKey = "correlation_id"

// The caller's correlation id is logged, echoed and forwarded, so only a safe shape is kept.
var correlationIDPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

// correlationMiddleware propagates and assigns X-Correlation-ID (GEN-08).
func (s *Server) correlationMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cid := r.Header.Get("X-Correlation-ID")
		if !correlationIDPattern.MatchString(cid) {
			cid = uuid.NewString()
		}
		w.Header().Set("X-Correlation-ID", cid)
		ctx := context.WithValue(r.Context(), correlationKey, cid)
		info := &requestInfo{}
		ctx = context.WithValue(ctx, requestInfoKey{}, info)

		start := time.Now()
		rw := &statusResponseWriter{ResponseWriter: w, status: http.StatusOK}

		next.ServeHTTP(rw, r.WithContext(ctx))

		logJSON("INFO", s.cfg.ServiceName, cid, "HTTP Request completed", map[string]any{
			"method":      r.Method,
			"path":        r.URL.Path,
			"status":      rw.status,
			"duration_ms": time.Since(start).Milliseconds(),
			"actor":       info.actor,
		})
	})
}

// corsMiddleware allows only the configured origins. CORS is enforced by the browser only and
// is not a replacement for authentication. The front end uses a same-origin proxy, so the
// list is normally empty.
func (s *Server) corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if origin := r.Header.Get("Origin"); origin != "" && slices.Contains(s.cfg.CORSOrigins, origin) {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PATCH, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Correlation-ID, Idempotency-Key")
		}
		if len(s.cfg.CORSOrigins) > 0 {
			w.Header().Add("Vary", "Origin")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// securityHeaders adds browser-side protections to every response of the API.
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		if !strings.HasPrefix(r.URL.Path, "/swagger/") { // Swagger UI loads scripts from a CDN
			h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
		}
		next.ServeHTTP(w, r)
	})
}

type statusResponseWriter struct {
	http.ResponseWriter
	status int
}

// Unwrap lets http.ResponseController reach the underlying connection.
func (rw *statusResponseWriter) Unwrap() http.ResponseWriter { return rw.ResponseWriter }

func (rw *statusResponseWriter) WriteHeader(code int) {
	rw.status = code
	rw.ResponseWriter.WriteHeader(code)
}

// Money represents amount in Rials (GEN-03).
type Money struct {
	Amount   int64  `json:"amount"`
	Currency string `json:"currency"`
}

// Discrepancy represents an exception case in S6-RCN.
type Discrepancy struct {
	ID                   string    `json:"id"`
	JobID                string    `json:"job_id"`
	AccountID            string    `json:"account_id"`
	TransactionReference string    `json:"transaction_reference"`
	Type                 string    `json:"type"`
	Status               string    `json:"status"`
	LedgerAmount         Money     `json:"ledger_amount"`
	GatewayAmount        Money     `json:"gateway_amount"`
	DifferenceAmount     Money     `json:"difference_amount"`
	Description          string    `json:"description"`
	ResolutionNotes      *string   `json:"resolution_notes"`
	ResolvedBy           *string   `json:"resolved_by"`
	Version              int       `json:"version"`
	CreatedAt            time.Time `json:"created_at"`
}

// AccountExceptionItem represents discrepancy item returned for Team 1 (Consumer).
type AccountExceptionItem struct {
	ID              string    `json:"id"`
	ReferenceID     string    `json:"reference_id"`
	DiscrepancyType string    `json:"discrepancy_type"`
	ExpectedAmount  int64     `json:"expected_amount"`
	ActualAmount    int64     `json:"actual_amount"`
	Difference      int64     `json:"difference"`
	Currency        string    `json:"currency"`
	Status          string    `json:"status"`
	CreatedAt       time.Time `json:"created_at"`
}

// initDB runs schema migrations and seeds initial reconciliation exceptions.
// Acquires a transaction-scoped advisory lock so two instances starting simultaneously never race on DDL.
func (s *Server) initDB() error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin initDB tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(`SELECT pg_advisory_xact_lock(60102026)`); err != nil {
		return fmt.Errorf("advisory lock: %w", err)
	}

	schema := `
	CREATE TABLE IF NOT EXISTS reconciliation_jobs (
		id UUID PRIMARY KEY,
		business_date DATE NOT NULL DEFAULT CURRENT_DATE,
		status VARCHAR(20) NOT NULL DEFAULT 'COMPLETED'
			CHECK (status IN ('PENDING', 'IN_PROGRESS', 'RUNNING', 'COMPLETED', 'PARTIAL', 'FAILED')),
		total_checked INT NOT NULL DEFAULT 0,
		matched_count INT NOT NULL DEFAULT 0,
		discrepancy_count INT NOT NULL DEFAULT 0,
		total_amount BIGINT NOT NULL DEFAULT 0,
		from_time TIMESTAMPTZ,
		to_time TIMESTAMPTZ,
		started_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		completed_at TIMESTAMPTZ,
		error_message TEXT
	);

	ALTER TABLE reconciliation_jobs ADD COLUMN IF NOT EXISTS total_amount BIGINT NOT NULL DEFAULT 0;
	ALTER TABLE reconciliation_jobs ADD COLUMN IF NOT EXISTS from_time TIMESTAMPTZ;
	ALTER TABLE reconciliation_jobs ADD COLUMN IF NOT EXISTS to_time TIMESTAMPTZ;
	ALTER TABLE reconciliation_jobs DROP CONSTRAINT IF EXISTS reconciliation_jobs_status_check;
	ALTER TABLE reconciliation_jobs ADD CONSTRAINT reconciliation_jobs_status_check
		CHECK (status IN ('PENDING', 'IN_PROGRESS', 'RUNNING', 'COMPLETED', 'PARTIAL', 'FAILED'));

	CREATE TABLE IF NOT EXISTS bank_accounts (
		account_id UUID PRIMARY KEY,
		account_number VARCHAR(50) NOT NULL UNIQUE,
		iban VARCHAR(34) NOT NULL,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);

	CREATE TABLE IF NOT EXISTS exceptions (
		id UUID PRIMARY KEY,
		job_id UUID REFERENCES reconciliation_jobs(id) ON DELETE SET NULL,
		account_id UUID NOT NULL,
		reference_id UUID NOT NULL,
		entry_id UUID,
		discrepancy_type VARCHAR(40) NOT NULL CHECK (discrepancy_type IN ('AMOUNT_MISMATCH', 'MISSING_IN_LEDGER', 'MISSING_IN_SETTLEMENT', 'STATUS_CONFLICT')),
		expected_amount BIGINT NOT NULL,
		actual_amount BIGINT NOT NULL,
		difference_amount BIGINT NOT NULL,
		currency CHAR(3) NOT NULL DEFAULT 'IRR',
		status VARCHAR(20) NOT NULL DEFAULT 'OPEN' CHECK (status IN ('OPEN', 'UNDER_REVIEW', 'RESOLVED', 'DISMISSED')),
		resolution_notes TEXT,
		resolved_by VARCHAR(100),
		version INT NOT NULL DEFAULT 1 CHECK (version >= 1),
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);

	ALTER TABLE exceptions ADD COLUMN IF NOT EXISTS resolved_by VARCHAR(100);
	ALTER TABLE exceptions ADD COLUMN IF NOT EXISTS version INT NOT NULL DEFAULT 1;
	DO $$ BEGIN
		ALTER TABLE exceptions ADD CONSTRAINT exceptions_version_positive CHECK (version >= 1);
	EXCEPTION WHEN duplicate_object THEN NULL;
	END $$;

	-- Additive audit archive table preserving any legacy duplicate exception rows before enforcing UNIQUE index.
	CREATE TABLE IF NOT EXISTS exceptions_dedup_archive (
		id UUID PRIMARY KEY,
		kept_exception_id UUID NOT NULL,
		job_id UUID,
		account_id UUID NOT NULL,
		reference_id UUID NOT NULL,
		entry_id UUID,
		discrepancy_type VARCHAR(40) NOT NULL,
		expected_amount BIGINT NOT NULL,
		actual_amount BIGINT NOT NULL,
		difference_amount BIGINT NOT NULL,
		currency CHAR(3) NOT NULL,
		status VARCHAR(20) NOT NULL,
		resolution_notes TEXT,
		resolved_by VARCHAR(100),
		version INT NOT NULL DEFAULT 1,
		created_at TIMESTAMPTZ NOT NULL,
		updated_at TIMESTAMPTZ NOT NULL,
		archived_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);

	-- Deterministic deduplication preserving the most progressed / resolved audit record
	-- (RESOLVED > DISMISSED > UNDER_REVIEW > OPEN, non-empty resolved_by/notes, highest version,
	-- latest updated_at, earliest created_at, deterministic id) and archiving removed rows.
	WITH ranked AS (
		SELECT e.*,
		       ROW_NUMBER() OVER (
		           PARTITION BY e.reference_id, e.discrepancy_type
		           ORDER BY
		               CASE e.status
		                   WHEN 'RESOLVED'     THEN 4
		                   WHEN 'DISMISSED'    THEN 3
		                   WHEN 'UNDER_REVIEW' THEN 2
		                   ELSE 1
		               END DESC,
		               (e.resolved_by IS NOT NULL AND e.resolved_by <> '') DESC,
		               (e.resolution_notes IS NOT NULL AND e.resolution_notes <> '') DESC,
		               e.version DESC,
		               e.updated_at DESC,
		               e.created_at ASC,
		               e.id ASC
		       ) AS rn,
		       FIRST_VALUE(e.id) OVER (
		           PARTITION BY e.reference_id, e.discrepancy_type
		           ORDER BY
		               CASE e.status
		                   WHEN 'RESOLVED'     THEN 4
		                   WHEN 'DISMISSED'    THEN 3
		                   WHEN 'UNDER_REVIEW' THEN 2
		                   ELSE 1
		               END DESC,
		               (e.resolved_by IS NOT NULL AND e.resolved_by <> '') DESC,
		               (e.resolution_notes IS NOT NULL AND e.resolution_notes <> '') DESC,
		               e.version DESC,
		               e.updated_at DESC,
		               e.created_at ASC,
		               e.id ASC
		       ) AS kept_id
		FROM exceptions e
	),
	archived AS (
		INSERT INTO exceptions_dedup_archive (
			id, kept_exception_id, job_id, account_id, reference_id, entry_id,
			discrepancy_type, expected_amount, actual_amount, difference_amount,
			currency, status, resolution_notes, resolved_by, version, created_at, updated_at
		)
		SELECT
			id, kept_id, job_id, account_id, reference_id, entry_id,
			discrepancy_type, expected_amount, actual_amount, difference_amount,
			currency, status, resolution_notes, resolved_by, version, created_at, updated_at
		FROM ranked
		WHERE rn > 1
		ON CONFLICT (id) DO NOTHING
		RETURNING id
	)
	DELETE FROM exceptions
	WHERE id IN (SELECT id FROM ranked WHERE rn > 1);

	ALTER TABLE exceptions DROP CONSTRAINT IF EXISTS exceptions_discrepancy_type_check;
	ALTER TABLE exceptions ADD CONSTRAINT exceptions_discrepancy_type_check
		CHECK (discrepancy_type IN ('AMOUNT_MISMATCH', 'MISSING_IN_LEDGER', 'MISSING_IN_SETTLEMENT', 'STATUS_CONFLICT', 'DUPLICATE_ENTRY'));

	CREATE TABLE IF NOT EXISTS correction_proposals (
		id             UUID         PRIMARY KEY,
		exception_id   UUID         NOT NULL REFERENCES exceptions(id),
		action_type    VARCHAR(40)  NOT NULL CHECK (action_type IN ('LEDGER_ADJUSTMENT', 'LEDGER_REVERSAL', 'SETTLEMENT_FOLLOW_UP')),
		amount         BIGINT       NOT NULL CHECK (amount >= 0),
		currency       CHAR(3)      NOT NULL DEFAULT 'IRR',
		reason         TEXT         NOT NULL,
		status         VARCHAR(20)  NOT NULL DEFAULT 'PENDING' CHECK (status IN ('PENDING', 'APPROVED', 'REJECTED')),
		proposed_by    VARCHAR(100) NOT NULL,
		decided_by     VARCHAR(100),
		decision_notes TEXT,
		created_at     TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
		decided_at     TIMESTAMPTZ
	);
	CREATE UNIQUE INDEX IF NOT EXISTS correction_proposals_one_pending
		ON correction_proposals (exception_id) WHERE status = 'PENDING';
	CREATE INDEX IF NOT EXISTS correction_proposals_by_exception
		ON correction_proposals (exception_id, created_at, id);

	ALTER TABLE correction_proposals ADD COLUMN IF NOT EXISTS entry_id UUID;

	-- Approval evidence for ledger reversals. Issued when a second operator approves a
	-- LEDGER_REVERSAL proposal; S2 consumes it exactly once before posting the reversal.
	CREATE TABLE IF NOT EXISTS reversal_approvals (
		approval_id      UUID         PRIMARY KEY,
		case_id          UUID         NOT NULL REFERENCES exceptions(id),
		proposal_id      UUID         NOT NULL UNIQUE REFERENCES correction_proposals(id),
		entry_id         UUID         NOT NULL,
		amount           BIGINT       NOT NULL CHECK (amount >= 0),
		currency         CHAR(3)      NOT NULL DEFAULT 'IRR',
		status           VARCHAR(20)  NOT NULL DEFAULT 'APPROVED' CHECK (status IN ('APPROVED', 'CONSUMED', 'REVOKED')),
		approved_by      VARCHAR(100) NOT NULL,
		approved_at      TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
		expires_at       TIMESTAMPTZ  NOT NULL,
		revoked_by       VARCHAR(100),
		revoked_at       TIMESTAMPTZ,
		consume_key      TEXT,
		consume_hash     TEXT,
		consume_response JSONB,
		consumed_at      TIMESTAMPTZ
	);
	CREATE UNIQUE INDEX IF NOT EXISTS reversal_approvals_consume_key
		ON reversal_approvals (consume_key) WHERE consume_key IS NOT NULL;
	-- An S2 entry can be reversed through S6 only once.
	CREATE UNIQUE INDEX IF NOT EXISTS reversal_approvals_one_consumed_per_entry
		ON reversal_approvals (entry_id) WHERE status = 'CONSUMED';

	CREATE INDEX IF NOT EXISTS idx_exceptions_account_id ON exceptions(account_id);
	CREATE INDEX IF NOT EXISTS idx_exceptions_status_created ON exceptions(status, created_at DESC);
	CREATE UNIQUE INDEX IF NOT EXISTS idx_exceptions_ref_type ON exceptions(reference_id, discrepancy_type);

	-- Session 9: Idempotency-Key store (GEN-07)
	CREATE TABLE IF NOT EXISTS idempotency_keys (
		key            TEXT        NOT NULL,
		operation      TEXT        NOT NULL,
		request_hash   TEXT        NOT NULL,
		status_code    INTEGER,
		response_body  JSONB,
		created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		PRIMARY KEY (key, operation)
	);
	CREATE INDEX IF NOT EXISTS idempotency_keys_created_at ON idempotency_keys (created_at);

	-- Session 9: Transactional Outbox for RabbitMQ domain events
	CREATE TABLE IF NOT EXISTS outbox (
		id            BIGSERIAL   PRIMARY KEY,
		event_id      UUID        NOT NULL UNIQUE,
		routing_key   TEXT        NOT NULL,
		payload       JSONB       NOT NULL,
		created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		published_at  TIMESTAMPTZ
	);
	CREATE INDEX IF NOT EXISTS outbox_unpublished ON outbox (id) WHERE published_at IS NULL;
	`
	if _, err := tx.Exec(schema); err != nil {
		return fmt.Errorf("exec schema: %w", err)
	}

	// Seed known accounts if not present
	_, _ = tx.Exec(`
		INSERT INTO bank_accounts (account_id, account_number, iban, created_at)
		VALUES 
			('a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11', 'AC-1001-2026', 'IR120120000000000000000001', NOW() - INTERVAL '30 days'),
			('b1ffcd00-0d1c-4fe9-cc7e-7cc0ce491b22', 'AC-1002-2026', 'IR120120000000000000000002', NOW() - INTERVAL '30 days')
		ON CONFLICT (account_id) DO NOTHING;
	`)

	// Check if seed jobs exist
	var count int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM reconciliation_jobs`).Scan(&count); err == nil && count == 0 {
		jobID := "0192a7e4-6b1d-7c3e-9a41-2f5d8e0b7c11"
		_, err = tx.Exec(`
			INSERT INTO reconciliation_jobs (id, business_date, status, total_checked, matched_count, discrepancy_count, started_at, completed_at)
			VALUES ($1, '2026-10-31', 'COMPLETED', 1422, 1420, 2, NOW() - INTERVAL '2 hours', NOW() - INTERVAL '1 hour')
			ON CONFLICT (id) DO NOTHING;
		`, jobID)
		if err == nil {
			_, _ = tx.Exec(`
				INSERT INTO exceptions 
				(id, job_id, account_id, reference_id, entry_id, discrepancy_type, expected_amount, actual_amount, difference_amount, currency, status, resolution_notes, version, created_at, updated_at)
				VALUES
				('e1111111-1111-1111-1111-111111111111', $1, 'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11', 'f1111111-1111-1111-1111-111111111111', '0192a7e4-6b1d-7c3e-9a41-2f5d8e0b7c11', 'AMOUNT_MISMATCH', 25000000, 24500000, 500000, 'IRR', 'OPEN', 'Settlement fee calculation discrepancy between S2 ledger (25,000,000 IRR) and S5 gateway settlement report (24,500,000 IRR)', 1, NOW() - INTERVAL '90 minutes', NOW() - INTERVAL '90 minutes'),
				('e2222222-2222-2222-2222-222222222222', $1, 'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11', 'f2222222-2222-2222-2222-222222222222', '0192a7e4-6b1d-7c3e-9a41-2f5d8e0b7c22', 'MISSING_IN_SETTLEMENT', 10000000, 0, 10000000, 'IRR', 'UNDER_REVIEW', 'Transfer recorded in S2 ledger but missing in external S5 clearing report', 1, NOW() - INTERVAL '60 minutes', NOW() - INTERVAL '60 minutes')
				ON CONFLICT (id) DO NOTHING;
			`, jobID)
		}
	}

	return tx.Commit()
}

// GetAccountExceptionsHandler godoc
// @Summary      Get exceptions by account ID (Consumer Loop Endpoint)
// @Description  Enables Team 1 (Account - Consumer) to query discrepancy exceptions for a specific bank account.
// @Tags         Reconciliation Exceptions
// @Produce      json
// @Param        id   path      string  true  "Target account UUID"
// @Success      200  {array}   AccountExceptionItem
// @Failure      400  {object}  ProblemDetails
// @Failure      404  {object}  ProblemDetails
// @Failure      500  {object}  ProblemDetails
// @Router       /api/v1/accounts/{id}/exceptions [get]
func (s *Server) GetAccountExceptionsHandler(w http.ResponseWriter, r *http.Request) {
	idStr := r.PathValue("id")
	if idStr == "" {
		p := strings.TrimPrefix(r.URL.Path, "/api/v1/accounts/")
		idStr = strings.TrimSuffix(p, "/exceptions")
	}

	accountUUID, err := uuid.Parse(idStr)
	if err != nil {
		writeProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Validation Error",
			"Account id must be a UUID")
		return
	}

	// Verify account exists in bank records or exceptions table
	var accountExists bool
	err = s.db.QueryRowContext(r.Context(),
		`SELECT EXISTS(SELECT 1 FROM bank_accounts WHERE account_id = $1) 
		 OR EXISTS(SELECT 1 FROM exceptions WHERE account_id = $1)`,
		accountUUID).Scan(&accountExists)
	if err != nil {
		writeDBError(w, r, err, "Database Error")
		return
	}

	if !accountExists {
		writeProblem(w, r, http.StatusNotFound, "NOT_FOUND", "Account Not Found",
			fmt.Sprintf("Account %s was not found in bank records", accountUUID.String()))
		return
	}

	rows, err := s.db.QueryContext(r.Context(), `
		SELECT id, reference_id, discrepancy_type, expected_amount, actual_amount, difference_amount, currency, status, created_at
		FROM exceptions
		WHERE account_id = $1
		ORDER BY created_at DESC
	`, accountUUID)
	if err != nil {
		writeDBError(w, r, err, "Database Error")
		return
	}
	defer rows.Close()

	items := make([]AccountExceptionItem, 0)
	for rows.Next() {
		var item AccountExceptionItem
		var diffAmt int64
		if err := rows.Scan(
			&item.ID,
			&item.ReferenceID,
			&item.DiscrepancyType,
			&item.ExpectedAmount,
			&item.ActualAmount,
			&diffAmt,
			&item.Currency,
			&item.Status,
			&item.CreatedAt,
		); err != nil {
			writeDBError(w, r, err, "Database Error")
			return
		}
		item.Difference = diffAmt
		items = append(items, item)
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(items)
}

// handleGetAccountExceptions is kept for backwards compatibility with tests.
func (s *Server) handleGetAccountExceptions(w http.ResponseWriter, r *http.Request) {
	s.GetAccountExceptionsHandler(w, r)
}

// HealthCheckHandler godoc
// @Summary      Liveness health check
// @Description  Returns process health status (GEN-10). Does not verify external dependencies.
// @Tags         System Health
// @Produce      json
// @Success      200  {object}  HealthResponse
// @Router       /health [get]
func (s *Server) HealthCheckHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	resp := HealthResponse{
		Status:    "ok",
		Service:   s.cfg.ServiceName,
		Version:   "1.0.0",
		Timestamp: time.Now().UTC().Format(time.RFC3339),
	}
	_ = json.NewEncoder(w).Encode(resp)
}

// ReadinessCheckHandler godoc
// @Summary      Readiness health check
// @Description  Returns readiness of dependencies such as PostgreSQL database connectivity (GEN-10).
// @Tags         System Health
// @Produce      json
// @Success      200  {object}  ReadyResponse
// @Failure      503  {object}  ProblemDetails
// @Router       /ready [get]
func (s *Server) ReadinessCheckHandler(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()

	if err := s.db.PingContext(ctx); err != nil {
		writeProblem(w, r, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Database Unavailable",
			"PostgreSQL is not reachable")
		logJSON("WARN", s.cfg.ServiceName, correlationID(r), "database ping failed", map[string]any{"error": err.Error()})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	resp := ReadyResponse{
		Status:    "ready",
		Service:   s.cfg.ServiceName,
		Database:  "connected",
		Timestamp: time.Now().UTC().Format(time.RFC3339),
	}
	_ = json.NewEncoder(w).Encode(resp)
}

// Pagination limits for GET /api/v1/exceptions (GEN-09).
const (
	defaultExceptionsLimit = 50
	maxExceptionsLimit     = 200
)

// Allowed values of the ?status= filter.
var validExceptionStatuses = map[string]bool{
	"OPEN":         true,
	"UNDER_REVIEW": true,
	"RESOLVED":     true,
	"DISMISSED":    true,
}

// exceptionCursor is the position after the last item of a page (keyset pagination).
type exceptionCursor struct {
	CreatedAt time.Time `json:"created_at"`
	ID        string    `json:"id"`
}

// encode returns an opaque URL-safe token: base64url of {"created_at": ..., "id": ...}.
func (c exceptionCursor) encode() string {
	raw, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeExceptionCursor(token string) (exceptionCursor, error) {
	var c exceptionCursor
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return c, fmt.Errorf("not valid base64url")
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return c, fmt.Errorf("not valid JSON")
	}
	if c.CreatedAt.IsZero() {
		return c, fmt.Errorf("created_at is missing")
	}
	if _, err := uuid.Parse(c.ID); err != nil {
		return c, fmt.Errorf("id is not a UUID")
	}
	return c, nil
}

// ListExceptionsHandler godoc
// @Summary      List discrepancies and exceptions
// @Description  Paginated list of financial discrepancies, oldest first (created_at, id). Cursor pagination (GEN-09).
// @Tags         Reconciliation Exceptions
// @Produce      json
// @Param        status  query  string  false  "OPEN | UNDER_REVIEW | RESOLVED | DISMISSED"
// @Param        limit   query  int     false  "1..200, default 50; above 200 returns 400"
// @Param        cursor  query  string  false  "next_cursor of the previous page"
// @Success      200  {object}  ExceptionsResponse
// @Failure      400  {object}  ProblemDetails
// @Failure      500  {object}  ProblemDetails
// @Router       /api/v1/exceptions [get]
func (s *Server) ListExceptionsHandler(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()

	// ---- 1. validate the query string ----
	limit := defaultExceptionsLimit
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			writeProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid limit",
				"limit must be a positive integer")
			return
		}
		if n > maxExceptionsLimit {
			writeProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid limit",
				fmt.Sprintf("limit must not exceed %d", maxExceptionsLimit))
			return
		}
		limit = n
	}

	status := q.Get("status")
	if status != "" && !validExceptionStatuses[status] {
		writeProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid status",
			"status must be one of OPEN, UNDER_REVIEW, RESOLVED, DISMISSED")
		return
	}

	var cursor *exceptionCursor
	if v := q.Get("cursor"); v != "" {
		c, err := decodeExceptionCursor(v)
		if err != nil {
			writeProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid cursor",
				"cursor is not a valid token")
			return
		}
		cursor = &c
	}

	// ---- 2. build the query with dynamic WHERE clauses ----
	var (
		conds []string
		args  []any
	)
	if status != "" {
		args = append(args, status)
		conds = append(conds, fmt.Sprintf("status = $%d", len(args)))
	}
	if cursor != nil {
		// keyset pagination: everything after the last row of the previous page
		args = append(args, cursor.CreatedAt, cursor.ID)
		conds = append(conds, fmt.Sprintf("(created_at, id) > ($%d::timestamptz, $%d::uuid)", len(args)-1, len(args)))
	}

	query := `
		SELECT id,
		       COALESCE(job_id::text, ''),
		       account_id::text,
		       reference_id::text,
		       CASE discrepancy_type
		            WHEN 'MISSING_IN_SETTLEMENT' THEN 'MISSING_IN_GATEWAY'
		            WHEN 'STATUS_CONFLICT'       THEN 'STATUS_MISMATCH'
		            ELSE discrepancy_type
		       END,
		       status,
		       expected_amount, actual_amount, difference_amount,
		       format('%s: expected %s %s, actual %s', discrepancy_type, expected_amount, currency, actual_amount),
		       resolution_notes, resolved_by, version, created_at
		FROM exceptions`
	if len(conds) > 0 {
		query += " WHERE " + strings.Join(conds, " AND ")
	}
	args = append(args, limit+1) // one extra row tells us whether a next page exists
	query += fmt.Sprintf(" ORDER BY created_at ASC, id ASC LIMIT $%d", len(args))

	rows, err := s.db.QueryContext(r.Context(), query, args...)
	if err != nil {
		logJSON("ERROR", s.cfg.ServiceName, correlationID(r), "list exceptions query failed", map[string]any{"error": err.Error()})
		writeProblem(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "Database Error", "failed to query exceptions")
		return
	}
	defer rows.Close()

	items := make([]Discrepancy, 0, limit)
	for rows.Next() {
		var d Discrepancy
		var ledgerAmt, gatewayAmt, diffAmt int64
		if err := rows.Scan(&d.ID, &d.JobID, &d.AccountID, &d.TransactionReference, &d.Type, &d.Status,
			&ledgerAmt, &gatewayAmt, &diffAmt, &d.Description,
			&d.ResolutionNotes, &d.ResolvedBy, &d.Version, &d.CreatedAt); err != nil {
			logJSON("ERROR", s.cfg.ServiceName, correlationID(r), "list exceptions scan failed", map[string]any{"error": err.Error()})
			writeProblem(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "Database Error", "failed to read exceptions")
			return
		}
		d.LedgerAmount = Money{Amount: ledgerAmt, Currency: "IRR"}
		d.GatewayAmount = Money{Amount: gatewayAmt, Currency: "IRR"}
		d.DifferenceAmount = Money{Amount: diffAmt, Currency: "IRR"}
		items = append(items, d)
	}
	if err := rows.Err(); err != nil {
		logJSON("ERROR", s.cfg.ServiceName, correlationID(r), "list exceptions iteration failed", map[string]any{"error": err.Error()})
		writeProblem(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "Database Error", "failed to read exceptions")
		return
	}

	// ---- 3. build next_cursor ----
	var next *string
	if len(items) > limit {
		items = items[:limit]
		last := items[limit-1]
		token := exceptionCursor{CreatedAt: last.CreatedAt, ID: last.ID}.encode()
		next = &token
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(ExceptionsResponse{Items: items, NextCursor: next})
}

func main() {
	cfg := loadConfig()

	// Connect to PostgreSQL
	// timezone=UTC: timestamps are returned in UTC regardless of the server default (GEN-05).
	// url.UserPassword escapes special characters, so a parse error never prints the password.
	dsn := url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(cfg.DBUser, cfg.DBPassword),
		Host:     net.JoinHostPort(cfg.DBHost, cfg.DBPort),
		Path:     "/" + cfg.DBName,
		RawQuery: url.Values{"sslmode": {cfg.DBSSLMode}, "timezone": {"UTC"}}.Encode(),
	}
	connStr := dsn.String()
	db, err := sql.Open("postgres", connStr)
	if err != nil {
		log.Fatalf("failed to open database: %v", err)
	}
	defer db.Close()

	s2Client := NewS2Client(S2ClientConfig{
		BaseURL:      cfg.S2BaseURL,
		Timeout:      time.Duration(cfg.LedgerTimeoutMs) * time.Millisecond,
		ReverseToken: cfg.S2ReverseToken,
	})
	s3Client := NewS3Client(S3ClientConfig{
		BaseURL: cfg.S3BaseURL,
		Timeout: time.Duration(cfg.PaymentTimeoutMs) * time.Millisecond,
	})
	s5Client := NewS5Client(S5ClientConfig{
		BaseURL: cfg.S5BaseURL,
		Timeout: time.Duration(cfg.SettlementTimeoutMs) * time.Millisecond,
	})

	auth, err := newAuthenticator(cfg)
	if err != nil {
		log.Fatalf("invalid credential configuration: %v", err)
	}
	if cfg.Operators == "" {
		logJSON("WARN", cfg.ServiceName, "", "RCN_OPERATORS is empty: every operator endpoint answers 401", nil)
	}

	srv := &Server{
		auth:     auth,
		cfg:      cfg,
		db:       db,
		s2Client: s2Client,
		s3Client: s3Client,
		s5Client: s5Client,
	}

	// Migrate the schema. If PostgreSQL is not reachable yet, keep retrying in the background
	// so the service becomes usable without a restart once the database comes up.
	if err := srv.initDB(); err != nil {
		logJSON("WARN", cfg.ServiceName, "", fmt.Sprintf("DB schema init failed, retrying in background: %v", err), nil)
		go func() {
			for {
				time.Sleep(3 * time.Second)
				if err := srv.initDB(); err == nil {
					logJSON("INFO", cfg.ServiceName, "", "Database tables initialized and verified", nil)
					return
				}
			}
		}()
	} else {
		logJSON("INFO", cfg.ServiceName, "", "Database tables initialized and verified", nil)
	}

	bgCtx, bgCancel := context.WithCancel(context.Background())
	defer bgCancel()

	// Start background cleanup for idempotency keys older than 24h (GEN-07)
	go srv.startIdempotencyCleanup(bgCtx)

	// Start Transactional Outbox relay when RABBITMQ_URL is configured
	if cfg.RabbitMQURL != "" {
		publisher := NewRabbitMQPublisher(cfg.RabbitMQURL)
		defer func() { _ = publisher.Close() }()
		srv.outboxRelay = NewOutboxRelay(
			db,
			publisher,
			time.Duration(cfg.OutboxPollIntervalMs)*time.Millisecond,
			cfg.ServiceName,
		)
		go srv.outboxRelay.Start(bgCtx)
		logJSON("INFO", cfg.ServiceName, "", "Transactional Outbox relay started", map[string]any{
			"exchange":         LabBankEventsExchange,
			"poll_interval_ms": cfg.OutboxPollIntervalMs,
		})
	}

	if addr := os.Getenv("PPROF_ADDR"); addr != "" {
		go startPprof(addr)
	}

	handler := srv.routes()

	server := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	logJSON("INFO", cfg.ServiceName, "", fmt.Sprintf("Service S6-RCN starting on %s", cfg.ListenAddr), nil)
	log.Fatal(server.ListenAndServe())
}

// routes builds the complete HTTP handler of the service.
func (srv *Server) routes() http.Handler {
	mux := http.NewServeMux()

	// 1. GET /health (Liveness health check - GEN-10)
	mux.HandleFunc("GET /health", srv.HealthCheckHandler)

	// 2. GET /ready (Readiness health check including DB - GEN-10)
	mux.HandleFunc("GET /ready", srv.ReadinessCheckHandler)

	// 3. GET /api/v1/exceptions (List discrepancies with pagination - GEN-09)
	mux.HandleFunc("GET /api/v1/exceptions", srv.authorize(srv.ListExceptionsHandler, roleOperator))
	mux.HandleFunc("GET /api/v1/exceptions/{id}", srv.authorize(srv.GetExceptionHandler, roleOperator))
	mux.HandleFunc("PATCH /api/v1/exceptions/{id}/resolve", srv.authorize(srv.ResolveExceptionHandler, roleOperator))

	// 4. GET /api/v1/accounts/{id}/exceptions (Loop endpoint for Team 1 Consumer - KAN-12)
	mux.HandleFunc("GET /api/v1/accounts/{id}/exceptions", srv.authorize(srv.GetAccountExceptionsHandler, roleOperator, roleExceptionsRO))

	// 5. Reconciliation runs (canonical Session 9 path + legacy alias)
	mux.HandleFunc("POST /api/v1/reconciliation-runs", srv.authorize(srv.TriggerJobHandler, roleOperator))
	mux.HandleFunc("GET /api/v1/reconciliation-runs", srv.authorize(srv.ListReconciliationJobsHandler, roleOperator))
	mux.HandleFunc("GET /api/v1/reconciliation-runs/{id}", srv.authorize(srv.GetReconciliationJobHandler, roleOperator))
	mux.HandleFunc("POST /api/v1/reconciliations/jobs", srv.authorize(srv.TriggerJobHandler, roleOperator))
	mux.HandleFunc("GET /api/v1/reconciliations/jobs", srv.authorize(srv.ListReconciliationJobsHandler, roleOperator))
	mux.HandleFunc("GET /api/v1/reconciliations/jobs/{id}", srv.authorize(srv.GetReconciliationJobHandler, roleOperator))

	// 6. Ledger trial balance audit endpoint (upstream S2 check)
	mux.HandleFunc("GET /api/v1/ledger/trial-balance", srv.authorize(srv.GetTrialBalanceHandler, roleOperator))

	// 7. Case handling and human-approved correction proposals
	mux.HandleFunc("POST /api/v1/exceptions/{id}/review", srv.authorize(srv.StartReviewHandler, roleOperator))
	mux.HandleFunc("POST /api/v1/exceptions/{id}/correction-proposals", srv.authorize(srv.CreateProposalHandler, roleOperator))
	mux.HandleFunc("GET /api/v1/exceptions/{id}/correction-proposals", srv.authorize(srv.ListProposalsHandler, roleOperator))
	mux.HandleFunc("GET /api/v1/correction-proposals/{id}", srv.authorize(srv.GetProposalHandler, roleOperator))
	mux.HandleFunc("POST /api/v1/correction-proposals/{id}/approve", srv.authorize(srv.ApproveProposalHandler, roleOperator))
	mux.HandleFunc("POST /api/v1/correction-proposals/{id}/reject", srv.authorize(srv.RejectProposalHandler, roleOperator))

	// 8. Reversal approvals: S2 calls GET and consume with the service token (CSTAR-31)
	mux.HandleFunc("GET /api/v1/approvals/{id}", srv.authorize(srv.GetApprovalHandler, roleApprovals))
	mux.HandleFunc("POST /api/v1/approvals/{id}/consume", srv.authorize(srv.ConsumeApprovalHandler, roleApprovals))
	mux.HandleFunc("POST /api/v1/approvals/{id}/revoke", srv.authorize(srv.RevokeApprovalHandler, roleOperator))
	mux.HandleFunc("POST /api/v1/approvals/{id}/execute", srv.authorize(srv.ExecuteApprovalHandler, roleOperator))

	// 9. OpenAPI & Swagger files
	mux.HandleFunc("GET /docs/openapi.yaml", serveDoc("openapi/reconciliation.yaml", "text/yaml; charset=utf-8"))
	mux.HandleFunc("GET /docs/swagger.yaml", serveDoc("docs/swagger.yaml", "text/yaml; charset=utf-8"))
	mux.HandleFunc("GET /docs/swagger.json", serveDoc("docs/swagger.json", "application/json; charset=utf-8"))

	// 6. Serve Swagger UI at /swagger/
	mux.HandleFunc("GET /swagger/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		html := `<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="UTF-8">
  <title>LabBank S6-RCN Swagger UI</title>
  <link rel="stylesheet" href="https://unpkg.com/swagger-ui-dist@5/swagger-ui.css" />
  <link rel="icon" type="image/png" href="https://unpkg.com/swagger-ui-dist@5/favicon-32x32.png" />
  <style>
    body { margin: 0; background: #fafafa; }
  </style>
</head>
<body>
  <div id="swagger-ui"></div>
  <script src="https://unpkg.com/swagger-ui-dist@5/swagger-ui-bundle.js"></script>
  <script src="https://unpkg.com/swagger-ui-dist@5/swagger-ui-standalone-preset.js"></script>
  <script>
    window.onload = function() {
      SwaggerUIBundle({
        url: "/docs/swagger.json",
        urls: [
          { url: "/docs/swagger.json", name: "Swagger 2.0 (Swag Generated)" },
          { url: "/docs/openapi.yaml", name: "OpenAPI 3.0 (Contract-First)" }
        ],
        dom_id: '#swagger-ui',
        deepLinking: true,
        presets: [
          SwaggerUIBundle.presets.apis,
          SwaggerUIStandalonePreset
        ],
        plugins: [
          SwaggerUIBundle.plugins.DownloadUrl
        ],
        layout: "StandaloneLayout"
      });
    };
  </script>
</body>
</html>`
		w.Write([]byte(html))
	})

	metrics := newHTTPMetrics()
	mux.HandleFunc("GET /metrics", metrics.handler)

	return srv.correlationMiddleware(securityHeaders(srv.corsMiddleware(metrics.middleware(problemFallback(mux)))))
}

// problemFallback turns ServeMux's plain-text 404 and 405 replies into RFC 9457 responses (GEN-06).
func problemFallback(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h, pattern := mux.Handler(r)
		if pattern != "" {
			mux.ServeHTTP(w, r)
			return
		}
		probe := &headerProbe{header: http.Header{}}
		h.ServeHTTP(probe, r)
		switch probe.status {
		case http.StatusNotFound:
			writeProblem(w, r, http.StatusNotFound, "NOT_FOUND", "Resource not found",
				"No route matches the request path")
		case http.StatusMethodNotAllowed:
			w.Header().Set("Allow", probe.header.Get("Allow"))
			writeProblem(w, r, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "Method not allowed",
				"The method is not allowed for this path")
		default:
			mux.ServeHTTP(w, r)
		}
	})
}

type headerProbe struct {
	header http.Header
	status int
}

func (p *headerProbe) Header() http.Header         { return p.header }
func (p *headerProbe) Write(b []byte) (int, error) { return len(b), nil }
func (p *headerProbe) WriteHeader(code int)        { p.status = code }
