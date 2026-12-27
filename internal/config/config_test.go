package config

import (
	"testing"
)

func TestUnitLoadConfigDefaultsAndOverrides(t *testing.T) {
	for _, k := range []string{"SERVICE_NAME", "LISTEN_ADDR", "PORT", "DB_HOST"} {
		t.Setenv(k, "")
	}
	cfg := Load()
	if cfg.ServiceName != "S6-RCN" || cfg.ListenAddr != ":8086" {
		t.Errorf("unexpected defaults: %+v", cfg)
	}

	t.Setenv("PORT", "9090")
	cfg = Load()
	if cfg.ListenAddr != ":9090" {
		t.Errorf("PORT fallback failed: %+v", cfg)
	}

	t.Setenv("LISTEN_ADDR", "0.0.0.0:8086")
	t.Setenv("DB_HOST", "postgres")
	cfg = Load()
	if cfg.ListenAddr != "0.0.0.0:8086" || cfg.DBHost != "postgres" {
		t.Errorf("environment overrides were ignored: %+v", cfg)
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
	got := Load()
	if got.ServiceName != "S6-TEST" || got.ListenAddr != "0.0.0.0:9999" ||
		got.DBHost != "db.example" || got.DBPort != "5433" || got.DBUser != "u" ||
		got.DBPassword != "p" || got.DBName != "n" || got.DBSSLMode != "require" ||
		got.S2BaseURL != "http://s2.example:1" || got.S3BaseURL != "http://s3.example:2" || got.S5BaseURL != "http://s5.example:3" ||
		got.LedgerTimeoutMs != 600 || got.PaymentTimeoutMs != 700 || got.SettlementTimeoutMs != 900 ||
		got.RabbitMQURL != "amqp://guest:guest@rmq:5672/" || got.OutboxPollIntervalMs != 250 ||
		got.ApprovalTTLMinutes != 45 || got.S2ApprovalsKeyHash != hashToken("consume-token") ||
		got.S2ReverseToken != "reverse-token" {
		t.Errorf("Load() mismatch: %+v", got)
	}
}
