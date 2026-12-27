package httpapi

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"example.com/softwarelab/starter/internal/clients"
	"example.com/softwarelab/starter/internal/config"
	"example.com/softwarelab/starter/internal/store"
	"github.com/lib/pq"
)

func TestFaultInjectionSlowUpstreamReturns504WithinDeadline(t *testing.T) {
	var attempts atomic.Int32
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		select {
		case <-time.After(3 * time.Second):
			w.WriteHeader(http.StatusOK)
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()

	srv := &Server{
		Cfg: config.Config{ServiceName: "S6-RCN"},
		S2Client: clients.NewS2Client(clients.S2ClientConfig{
			BaseURL: slow.URL, Timeout: 150 * time.Millisecond,
			Retry: clients.RetryPolicy{MaxAttempts: 3, InitialInterval: 50 * time.Millisecond, MaxInterval: 200 * time.Millisecond, RandomizationFactor: 0.5, Multiplier: 2.0},
		}),
	}
	start := time.Now()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/reconciliation-runs", bytes.NewBufferString(`{}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Correlation-ID", "fault-slow-504")
	rec := httptest.NewRecorder()
	testAuth(srv, srv.Routes()).ServeHTTP(rec, req)
	if time.Since(start) >= 2500*time.Millisecond {
		t.Errorf("took too long")
	}
	p := assertProblem(t, rec, http.StatusGatewayTimeout, "UPSTREAM_TIMEOUT")
	if p.CorrelationID != "fault-slow-504" || attempts.Load() != 3 {
		t.Errorf("cid=%q attempts=%d", p.CorrelationID, attempts.Load())
	}
}

func TestFaultInjection503UpstreamReturns503WithinDeadline(t *testing.T) {
	var attempts atomic.Int32
	unavail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"type":"https://errors.labbank.example/service-unavailable","title":"Down","status":503,"code":"SERVICE_UNAVAILABLE","detail":"ledger down"}`))
	}))
	defer unavail.Close()

	srv := &Server{
		Cfg: config.Config{ServiceName: "S6-RCN"},
		S2Client: clients.NewS2Client(clients.S2ClientConfig{
			BaseURL: unavail.URL, Timeout: 300 * time.Millisecond,
			Retry: clients.RetryPolicy{MaxAttempts: 3, InitialInterval: 50 * time.Millisecond, MaxInterval: 200 * time.Millisecond, RandomizationFactor: 0.5, Multiplier: 2.0},
		}),
	}
	rec := doReq(testAuth(srv, srv.Routes()), http.MethodGet, "/api/v1/ledger/trial-balance", map[string]string{"X-Correlation-ID": "fault-503-tb"})
	p := assertProblem(t, rec, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE")
	if p.CorrelationID != "fault-503-tb" || attempts.Load() != 3 {
		t.Errorf("cid=%q attempts=%d", p.CorrelationID, attempts.Load())
	}
}

func TestDBErrorMappingNeverReturns500ForConcurrencyErrors(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
	}{
		{"unique_violation 23505", &pq.Error{Code: "23505"}, http.StatusConflict, "CONFLICT"},
		{"check_violation 23514", &pq.Error{Code: "23514"}, http.StatusUnprocessableEntity, "BUSINESS_RULE_VIOLATION"},
		{"serialization_failure 40001", &pq.Error{Code: "40001"}, http.StatusConflict, "CONFLICT"},
		{"deadlock_detected 40P01", &pq.Error{Code: "40P01"}, http.StatusConflict, "CONFLICT"},
		{"lock_not_available 55P03", &pq.Error{Code: "55P03"}, http.StatusConflict, "CONFLICT"},
		{"ErrConflict sentinel", store.ErrConflict, http.StatusConflict, "CONFLICT"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPatch, "/api/v1/exceptions/test/resolve", nil)
			writeDBError(rec, req, "S6-RCN", tc.err, "Database Error")
			assertProblem(t, rec, tc.wantStatus, tc.wantCode)
		})
	}
}
