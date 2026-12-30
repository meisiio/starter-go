package config

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"strconv"
	"strings"
)

const (
	DefaultS2BaseURL         = "http://localhost:8082"
	DefaultS3BaseURL         = "http://localhost:8083"
	DefaultS5BaseURL         = "http://localhost:8085"
	DefaultUpstreamTimeoutMs = 800
)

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

	// Neighbor service tokens (outbound Authorization: Bearer ...).
	S2ServiceToken string
	S2ReverseToken string
	S3ServiceToken string
	S5ServiceToken string

	// Reconciliation timing & nightly scheduler settings.
	ApprovalTTLMinutes   int
	GracePeriodMinutes   int
	StaleTransferMinutes int
	LookbackHours        int
	ReverseTimeoutMs     int
	NightlyEnabled       bool
	NightlyHourTehran    int
	NightlyMinuteTehran  int

	// Session 12: inbound caller identities (only SHA-256 hashes, never raw keys).
	Operators           string
	S2ApprovalsKeyHash  string
	S1ExceptionsKeyHash string
	CORSOrigins         []string
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// FirstNonEmpty returns the first non-empty trimmed env variable value from names.
func FirstNonEmpty(names ...string) string {
	for _, n := range names {
		if v := strings.TrimSpace(os.Getenv(n)); v != "" {
			return v
		}
	}
	return ""
}

// KeyHash returns the hash of a service key: NAME_SHA256 if set, otherwise the hash of the
// first non-empty variable among name and fallbacks.
func KeyHash(name string, fallbacks ...string) string {
	if h := strings.TrimSpace(os.Getenv(name + "_SHA256")); h != "" {
		return h
	}
	for _, n := range append([]string{name}, fallbacks...) {
		if v := os.Getenv(n); v != "" {
			return hashToken(v)
		}
	}
	return ""
}

// ParseOrigins reads a comma-separated allow-list. "*" is never accepted.
func ParseOrigins(raw string) []string {
	var out []string
	for _, o := range strings.Split(raw, ",") {
		if o = strings.TrimSuffix(strings.TrimSpace(o), "/"); o != "" && o != "*" {
			out = append(out, o)
		}
	}
	return out
}

// EnvInt parses a strictly positive integer env var or returns fallback.
func EnvInt(key string, fallback int) int {
	if raw := strings.TrimSpace(os.Getenv(key)); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			return n
		}
	}
	return fallback
}

// EnvIntAllowZero parses a non-negative integer env var (0 allowed) or returns fallback.
func EnvIntAllowZero(key string, fallback int) int {
	if raw := strings.TrimSpace(os.Getenv(key)); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 0 {
			return n
		}
	}
	return fallback
}

// EnvBool parses a boolean env var or returns fallback.
func EnvBool(key string, fallback bool) bool {
	if raw := strings.TrimSpace(os.Getenv(key)); raw != "" {
		if b, err := strconv.ParseBool(raw); err == nil {
			return b
		}
	}
	return fallback
}

// Load reads Config from the current process environment.
func Load() Config {
	serviceName := FirstNonEmpty("SERVICE_NAME")
	if serviceName == "" {
		serviceName = "S6-RCN"
	}
	listenAddr := FirstNonEmpty("LISTEN_ADDR")
	if listenAddr == "" {
		if port := FirstNonEmpty("PORT"); port != "" {
			listenAddr = ":" + strings.TrimPrefix(port, ":")
		} else {
			listenAddr = ":8086"
		}
	}
	dbHost := FirstNonEmpty("DB_HOST")
	if dbHost == "" {
		dbHost = "127.0.0.1"
	}
	dbPort := FirstNonEmpty("DB_PORT")
	if dbPort == "" {
		dbPort = "5432"
	}
	dbUser := FirstNonEmpty("DB_USER")
	if dbUser == "" {
		dbUser = "postgres"
	}
	dbPassword := os.Getenv("DB_PASSWORD")
	if dbPassword == "" {
		dbPassword = "postgres"
	}
	dbName := FirstNonEmpty("DB_NAME")
	if dbName == "" {
		dbName = "labbank_s6"
	}
	dbSSLMode := FirstNonEmpty("DB_SSLMODE")
	if dbSSLMode == "" {
		dbSSLMode = "disable"
	}
	s2BaseURL := FirstNonEmpty("S2_LEDGER_BASE_URL", "NEIGHBOR_BASE_URL")
	if s2BaseURL == "" {
		s2BaseURL = DefaultS2BaseURL
	}
	s3BaseURL := FirstNonEmpty("S3_PAYMENT_BASE_URL")
	if s3BaseURL == "" {
		s3BaseURL = DefaultS3BaseURL
	}
	s5BaseURL := FirstNonEmpty("S5_SETTLEMENT_BASE_URL")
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
		S2BaseURL:            strings.TrimRight(s2BaseURL, "/"),
		S3BaseURL:            strings.TrimRight(s3BaseURL, "/"),
		S5BaseURL:            strings.TrimRight(s5BaseURL, "/"),
		LedgerTimeoutMs:      EnvInt("LEDGER_TIMEOUT_MS", DefaultUpstreamTimeoutMs),
		PaymentTimeoutMs:     EnvInt("PAYMENT_TIMEOUT_MS", DefaultUpstreamTimeoutMs),
		SettlementTimeoutMs:  EnvInt("SETTLEMENT_TIMEOUT_MS", DefaultUpstreamTimeoutMs),
		RabbitMQURL:          os.Getenv("RABBITMQ_URL"),
		OutboxPollIntervalMs: EnvInt("OUTBOX_POLL_INTERVAL_MS", 500),
		S2ServiceToken:       FirstNonEmpty("S6_TO_S2_SERVICE_TOKEN", "S2_SERVICE_TOKEN", "S2_READ_TOKEN", "S2_REVERSE_TOKEN"),
		S2ReverseToken:       FirstNonEmpty("S2_REVERSE_TOKEN", "S6_TO_S2_SERVICE_TOKEN", "S2_SERVICE_TOKEN"),
		S3ServiceToken:       FirstNonEmpty("S6_TO_S3_SERVICE_TOKEN", "S3_SERVICE_TOKEN", "S3_NEIGHBOR_STATUS_BEARER_TOKEN"),
		S5ServiceToken:       FirstNonEmpty("S6_TO_S5_SERVICE_TOKEN", "S5_SERVICE_TOKEN"),
		ApprovalTTLMinutes:   EnvInt("APPROVAL_TTL_MINUTES", 30),
		GracePeriodMinutes:   EnvIntAllowZero("RECONCILIATION_GRACE_MINUTES", 15),
		StaleTransferMinutes: EnvIntAllowZero("STALE_TRANSFER_THRESHOLD_MINUTES", 120),
		LookbackHours:        EnvIntAllowZero("RECONCILIATION_LOOKBACK_HOURS", 72),
		ReverseTimeoutMs:     EnvInt("LEDGER_REVERSE_TIMEOUT_MS", 6000),
		NightlyEnabled:       EnvBool("NIGHTLY_RECONCILIATION_ENABLED", true),
		NightlyHourTehran:    EnvIntAllowZero("NIGHTLY_RECONCILIATION_HOUR_TEHRAN", 0) % 24,
		NightlyMinuteTehran:  EnvIntAllowZero("NIGHTLY_RECONCILIATION_MINUTE_TEHRAN", 15) % 60,
		Operators:            os.Getenv("RCN_OPERATORS"),
		S2ApprovalsKeyHash:   KeyHash("S2_TO_S6_APPROVALS_KEY", "APPROVALS_CONSUME_TOKEN"),
		S1ExceptionsKeyHash:  KeyHash("S1_TO_S6_EXCEPTIONS_KEY"),
		CORSOrigins:          ParseOrigins(os.Getenv("CORS_ALLOWED_ORIGINS")),
	}
}
