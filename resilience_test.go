package main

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

// Section 2 (Fault Injection - CI, no Docker):
// Mock upstream delays 3 seconds; S6 must time out, retry at most 3 attempts total,
// return within caller deadline, and answer 504 UPSTREAM_TIMEOUT in RFC 9457 Problem Details.
func TestFaultInjectionSlowUpstreamReturns504WithinDeadline(t *testing.T) {
	var attempts atomic.Int32
	slowUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		select {
		case <-time.After(3 * time.Second):
			w.WriteHeader(http.StatusOK)
		case <-r.Context().Done():
		}
	}))
	defer slowUpstream.Close()

	fastRetry := RetryPolicy{
		MaxAttempts:         3,
		InitialInterval:     50 * time.Millisecond,
		MaxInterval:         200 * time.Millisecond,
		RandomizationFactor: 0.5,
		Multiplier:          2.0,
	}

	srv := &Server{
		cfg: Config{ServiceName: "S6-RCN"},
		s2Client: NewS2Client(S2ClientConfig{
			BaseURL: slowUpstream.URL,
			Timeout: 150 * time.Millisecond,
			Retry:   fastRetry,
		}),
	}
	router := lab5Router(srv)

	start := time.Now()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/reconciliation-runs", bytes.NewBufferString(`{}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Correlation-ID", "fault-slow-504")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	elapsed := time.Since(start)

	if elapsed >= 2500*time.Millisecond {
		t.Errorf("request took %v, expected bounded completion well under 3s upstream delay", elapsed)
	}
	p := lab5AssertProblem(t, rec, http.StatusGatewayTimeout, "UPSTREAM_TIMEOUT")
	if p.CorrelationID != "fault-slow-504" {
		t.Errorf("correlation_id = %q, want fault-slow-504", p.CorrelationID)
	}
	if got := attempts.Load(); got == 0 || got > 3 {
		t.Errorf("attempts = %d, want 1..3", got)
	}
	if got := attempts.Load(); got != 3 {
		t.Errorf("attempts = %d, want 3 (1 initial + 2 retries)", got)
	}
}

// Section 2 (Fault Injection - CI, no Docker):
// Mock upstream returns 503; S6 retries up to 3 attempts total and returns 503 SERVICE_UNAVAILABLE.
func TestFaultInjection503UpstreamReturns503WithinDeadline(t *testing.T) {
	var attempts atomic.Int32
	unavailUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"type":"https://errors.labbank.example/service-unavailable","title":"Down","status":503,"code":"SERVICE_UNAVAILABLE","detail":"ledger down"}`))
	}))
	defer unavailUpstream.Close()

	fastRetry := RetryPolicy{
		MaxAttempts:         3,
		InitialInterval:     50 * time.Millisecond,
		MaxInterval:         200 * time.Millisecond,
		RandomizationFactor: 0.5,
		Multiplier:          2.0,
	}

	srv := &Server{
		cfg: Config{ServiceName: "S6-RCN"},
		s2Client: NewS2Client(S2ClientConfig{
			BaseURL: unavailUpstream.URL,
			Timeout: 300 * time.Millisecond,
			Retry:   fastRetry,
		}),
	}
	router := lab5Router(srv)

	start := time.Now()
	rec := lab5Do(router, http.MethodGet, "/api/v1/ledger/trial-balance", map[string]string{
		"X-Correlation-ID": "fault-503-tb",
	})
	elapsed := time.Since(start)

	if elapsed >= 2*time.Second {
		t.Errorf("request took %v, expected bounded retry completion", elapsed)
	}
	p := lab5AssertProblem(t, rec, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE")
	if p.CorrelationID != "fault-503-tb" {
		t.Errorf("correlation_id = %q, want fault-503-tb", p.CorrelationID)
	}
	if got := attempts.Load(); got != 3 {
		t.Errorf("attempts = %d, want 3 (max retries exceeded)", got)
	}
}

// Section 2: Non-transient 4xx errors (e.g. 400, 404) must NEVER be retried.
func TestFaultInjection4xxIsNeverRetried(t *testing.T) {
	var attempts atomic.Int32
	badReqUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"type":"https://errors.labbank.example/validation-error","title":"Bad Request","status":400,"code":"VALIDATION_ERROR","detail":"bad date"}`))
	}))
	defer badReqUpstream.Close()

	client := NewS5Client(S5ClientConfig{
		BaseURL: badReqUpstream.URL,
		Timeout: 300 * time.Millisecond,
		Retry: RetryPolicy{
			MaxAttempts:     3,
			InitialInterval: 20 * time.Millisecond,
		},
	})

	_, err := client.FetchSettlementReport(context.Background(), "bad-date")
	if err == nil {
		t.Fatal("expected error for 400 response, got nil")
	}
	if got := attempts.Load(); got != 1 {
		t.Errorf("400 Bad Request was retried: attempts = %d, want 1", got)
	}
}

// Section 2: Transient 503 followed by 200 succeeds on retry within 3 attempts.
func TestFaultInjectionTransientRecoveryOnRetry(t *testing.T) {
	var attempts atomic.Int32
	flaky := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n < 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(SettlementReportResponse{
			ReportID:     "0192a7e4-6b1d-7c3e-9a41-2f5d8e0b7c11",
			BusinessDate: "2026-12-06",
			TotalRecords: 0,
			TotalAmount:  Money{Amount: 0, Currency: "IRR"},
			GeneratedAt:  time.Now().UTC(),
			Transactions: []SettlementTransactionItem{},
		})
	}))
	defer flaky.Close()

	client := NewS5Client(S5ClientConfig{
		BaseURL: flaky.URL,
		Timeout: 300 * time.Millisecond,
		Retry: RetryPolicy{
			MaxAttempts:     3,
			InitialInterval: 20 * time.Millisecond,
		},
	})

	rep, err := client.FetchSettlementReport(context.Background(), "2026-12-06")
	if err != nil {
		t.Fatalf("expected retry recovery, got error: %v", err)
	}
	if rep.BusinessDate != "2026-12-06" {
		t.Errorf("business_date = %q, want 2026-12-06", rep.BusinessDate)
	}
	if got := attempts.Load(); got != 2 {
		t.Errorf("attempts = %d, want 2", got)
	}
}

// Section 2: POST is only retried when Idempotency-Key is present and stays constant across retries.
func TestUnitPostRetryRequiresIdempotencyKey(t *testing.T) {
	var attempts atomic.Int32
	var seenKeys []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		seenKeys = append(seenKeys, r.Header.Get("Idempotency-Key"))
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	httpClient := newPooledHTTPClient(300 * time.Millisecond)
	fastRetry := RetryPolicy{MaxAttempts: 3, InitialInterval: 10 * time.Millisecond}

	// Without Idempotency-Key -> must NOT retry POST
	attempts.Store(0)
	seenKeys = nil
	_, _, _ = resilientDo(context.Background(), httpClient, "TEST", fastRetry, func() (*http.Request, error) {
		return http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL, bytes.NewReader([]byte(`{}`)))
	})
	if got := attempts.Load(); got != 1 {
		t.Errorf("POST without Idempotency-Key attempts = %d, want 1", got)
	}

	// With Idempotency-Key -> retries up to 3 times with the exact same key
	attempts.Store(0)
	seenKeys = nil
	const fixedKey = "fixed-idem-key-001"
	_, _, _ = resilientDo(context.Background(), httpClient, "TEST", fastRetry, func() (*http.Request, error) {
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

// Section 2: Every upstream client reads its timeout from its dedicated environment variable.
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
