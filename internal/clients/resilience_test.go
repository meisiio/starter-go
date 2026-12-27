package clients

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestFaultInjection4xxIsNeverRetried(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"type":"https://errors.labbank.example/validation-error","title":"Bad Request","status":400,"code":"VALIDATION_ERROR","detail":"bad date"}`))
	}))
	defer srv.Close()

	_, err := NewS5Client(S5ClientConfig{
		BaseURL: srv.URL, Timeout: 300 * time.Millisecond,
		Retry: RetryPolicy{MaxAttempts: 3, InitialInterval: 20 * time.Millisecond},
	}).FetchSettlementReport(context.Background(), "bad-date")
	if err == nil || attempts.Load() != 1 {
		t.Fatalf("expected 1 attempt without retry on 400, got attempts=%d err=%v", attempts.Load(), err)
	}
}

func TestFaultInjectionTransientRecoveryOnRetry(t *testing.T) {
	var attempts atomic.Int32
	flaky := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) < 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(SettlementReportResponse{
			ReportID: "0192a7e4-6b1d-7c3e-9a41-2f5d8e0b7c11", BusinessDate: "2026-12-06",
			TotalAmount: Money{Amount: 0, Currency: "IRR"}, GeneratedAt: time.Now().UTC(), Transactions: []SettlementTransactionItem{},
		})
	}))
	defer flaky.Close()

	rep, err := NewS5Client(S5ClientConfig{
		BaseURL: flaky.URL, Timeout: 300 * time.Millisecond,
		Retry: RetryPolicy{MaxAttempts: 3, InitialInterval: 20 * time.Millisecond},
	}).FetchSettlementReport(context.Background(), "2026-12-06")
	if err != nil || rep.BusinessDate != "2026-12-06" || attempts.Load() != 2 {
		t.Fatalf("expected retry recovery in 2 attempts, got attempts=%d err=%v", attempts.Load(), err)
	}
}

func TestUnitPostRetryRequiresIdempotencyKey(t *testing.T) {
	var attempts atomic.Int32
	var seenKeys []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		seenKeys = append(seenKeys, r.Header.Get("Idempotency-Key"))
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	httpClient := NewPooledHTTPClient(300 * time.Millisecond)
	fastRetry := RetryPolicy{MaxAttempts: 3, InitialInterval: 10 * time.Millisecond}

	_, _, _ = ResilientDo(context.Background(), httpClient, "TEST", fastRetry, func() (*http.Request, error) {
		return http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL, bytes.NewReader([]byte(`{}`)))
	})
	if got := attempts.Load(); got != 1 {
		t.Errorf("POST without Idempotency-Key attempts = %d, want 1", got)
	}

	attempts.Store(0)
	seenKeys = nil
	const fixedKey = "fixed-idem-key-001"
	_, _, _ = ResilientDo(context.Background(), httpClient, "TEST", fastRetry, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL, bytes.NewReader([]byte(`{}`)))
		if err == nil {
			req.Header.Set("Idempotency-Key", fixedKey)
		}
		return req, err
	})
	if got := attempts.Load(); got != 3 {
		t.Errorf("POST with Idempotency-Key attempts = %d, want 3", got)
	}
	for i, k := range seenKeys {
		if k != fixedKey {
			t.Errorf("attempt %d Idempotency-Key = %q, want %q", i+1, k, fixedKey)
		}
	}
}

func TestUnitLoadS2ConfigTrimsTrailingSlash(t *testing.T) {
	t.Setenv("NEIGHBOR_BASE_URL", "")
	t.Setenv("S2_LEDGER_BASE_URL", "http://ledger.example:8082/")
	cfg := LoadS2Config()
	if cfg.BaseURL != "http://ledger.example:8082" {
		t.Errorf("BaseURL = %q, want trailing slash removed", cfg.BaseURL)
	}
}

func TestUnitUpstreamTimeoutsReadFromEnv(t *testing.T) {
	t.Setenv("LEDGER_TIMEOUT_MS", "450")
	t.Setenv("PAYMENT_TIMEOUT_MS", "550")
	t.Setenv("SETTLEMENT_TIMEOUT_MS", "650")

	if got := LoadS2Config().Timeout; got != 450*time.Millisecond {
		t.Errorf("S2 timeout = %v, want 450ms", got)
	}
	if got := LoadS3Config().Timeout; got != 550*time.Millisecond {
		t.Errorf("S3 timeout = %v, want 550ms", got)
	}
	if got := LoadS5Config().Timeout; got != 650*time.Millisecond {
		t.Errorf("S5 timeout = %v, want 650ms", got)
	}
}
