package main

import (
	"database/sql"
	"net/http"
	"reflect"
	"testing"
)

// A closed database makes every query fail, so we can test the 500 paths without a real DB.
func lab5ClosedDBServer(t *testing.T) *Server {
	t.Helper()
	db, err := sql.Open("postgres", "postgres://nobody:nothing@127.0.0.1:1/none?sslmode=disable")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	_ = db.Close()
	return &Server{cfg: Config{ServiceName: "S6-RCN"}, db: db}
}

func TestAPIListExceptionsReturns500WhenDatabaseFails(t *testing.T) {
	rec := lab5Do(lab5Router(lab5ClosedDBServer(t)), http.MethodGet, "/api/v1/exceptions", nil)
	lab5AssertProblem(t, rec, http.StatusInternalServerError, "INTERNAL_ERROR")
}

func TestAPIAccountExceptionsReturns500WhenDatabaseFails(t *testing.T) {
	rec := lab5Do(lab5Router(lab5ClosedDBServer(t)), http.MethodGet,
		"/api/v1/accounts/a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11/exceptions", nil)
	lab5AssertProblem(t, rec, http.StatusInternalServerError, "INTERNAL_ERROR")
}

func TestAPITriggerJobReturns500WhenDatabaseFails(t *testing.T) {
	rec := lab5Do(lab5Router(lab5ClosedDBServer(t)), http.MethodPost, "/api/v1/reconciliations/jobs", nil)
	lab5AssertProblem(t, rec, http.StatusInternalServerError, "INTERNAL_ERROR")
}

// Session 12: this test used to expect "*". Now only the configured front-end origin is allowed.
func TestAPICORSPreflightAllowsOnlyConfiguredOrigin(t *testing.T) {
	srv := lab5NoDBServer()
	srv.cfg.CORSOrigins = []string{"http://localhost:5173"}
	for origin, want := range map[string]string{"http://localhost:5173": "http://localhost:5173", "https://evil.example": ""} {
		rec := lab5Do(lab5Router(srv), http.MethodOptions, "/api/v1/exceptions", map[string]string{"Origin": origin})
		if rec.Code != http.StatusNoContent {
			t.Errorf("status = %d, want 204", rec.Code)
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != want {
			t.Errorf("origin %s: Access-Control-Allow-Origin = %q, want %q", origin, got, want)
		}
	}
}

func TestUnitLoadConfigReadsEveryEnvironmentVariable(t *testing.T) {
	t.Setenv("SERVICE_NAME", "S6-TEST")
	t.Setenv("APPROVAL_TTL_MINUTES", "45")
	t.Setenv("APPROVALS_CONSUME_TOKEN", "consume-token")
	t.Setenv("S2_REVERSE_TOKEN", "reverse-token")
	t.Setenv("LISTEN_ADDR", "0.0.0.0:9999")
	t.Setenv("DB_HOST", "db.example")
	t.Setenv("DB_PORT", "5433")
	t.Setenv("DB_USER", "u")
	t.Setenv("DB_PASSWORD", "p")
	t.Setenv("DB_NAME", "n")
	t.Setenv("DB_SSLMODE", "require")
	t.Setenv("S2_LEDGER_BASE_URL", "http://s2.example:1")
	t.Setenv("S3_PAYMENT_BASE_URL", "http://s3.example:2")
	t.Setenv("S5_SETTLEMENT_BASE_URL", "http://s5.example:3")
	t.Setenv("LEDGER_TIMEOUT_MS", "600")
	t.Setenv("PAYMENT_TIMEOUT_MS", "700")
	t.Setenv("SETTLEMENT_TIMEOUT_MS", "900")
	t.Setenv("RABBITMQ_URL", "amqp://guest:guest@rmq:5672/")
	t.Setenv("OUTBOX_POLL_INTERVAL_MS", "250")
	for _, name := range []string{"RCN_OPERATORS", "CORS_ALLOWED_ORIGINS", "S2_TO_S6_APPROVALS_KEY", "S2_TO_S6_APPROVALS_KEY_SHA256",
		"S1_TO_S6_EXCEPTIONS_KEY", "S1_TO_S6_EXCEPTIONS_KEY_SHA256"} {
		t.Setenv(name, "")
	}

	want := Config{
		ServiceName:          "S6-TEST",
		ListenAddr:           "0.0.0.0:9999",
		DBHost:               "db.example",
		DBPort:               "5433",
		DBUser:               "u",
		DBPassword:           "p",
		DBName:               "n",
		DBSSLMode:            "require",
		S2BaseURL:            "http://s2.example:1",
		S3BaseURL:            "http://s3.example:2",
		S5BaseURL:            "http://s5.example:3",
		LedgerTimeoutMs:      600,
		PaymentTimeoutMs:     700,
		SettlementTimeoutMs:  900,
		RabbitMQURL:          "amqp://guest:guest@rmq:5672/",
		OutboxPollIntervalMs: 250,
		ApprovalTTLMinutes:   45,
		S2ApprovalsKeyHash:   hashToken("consume-token"),
		S2ReverseToken:       "reverse-token",
	}
	if got := loadConfig(); !reflect.DeepEqual(got, want) {
		t.Errorf("loadConfig() = %+v, want %+v", got, want)
	}
}
