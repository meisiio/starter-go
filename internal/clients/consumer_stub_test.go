package clients

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func neighborClient(timeout time.Duration) *S2Client {
	base := strings.TrimRight(os.Getenv("NEIGHBOR_BASE_URL"), "/")
	if base == "" {
		base = strings.TrimRight(os.Getenv("S2_LEDGER_BASE_URL"), "/")
	}
	return NewS2Client(S2ClientConfig{
		BaseURL:      base,
		Timeout:      timeout,
		ReadToken: os.Getenv("S6_TO_S2_SERVICE_TOKEN"),
	})
}

const lab5JournalPage = `{
  "items": [{
    "id": "0192a7e4-6b1d-7c3e-9a41-2f5d8e0b7c11",
    "entry_number": 1,
    "entry_type": "TRANSFER_EXTERNAL",
    "reference_id": "f1111111-1111-1111-1111-111111111111",
    "total_amount": 2500000,
    "posted_at": "2026-11-01T10:00:00Z",
    "business_date": "2026-11-01",
    "lines": [{"line_no": 1, "account_id": "a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11",
               "direction": "DEBIT", "amount": 2500000, "balance_after": 7500000}]
  }],
  "next_cursor": null
}`

func TestStubNeighborSuccessIsParsed(t *testing.T) {
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/journal-entries" || r.URL.Query().Get("limit") != "10" {
			t.Errorf("unexpected request to stub: %s", r.URL.String())
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(lab5JournalPage))
	}))
	defer stub.Close()
	t.Setenv("NEIGHBOR_BASE_URL", stub.URL)

	page, err := neighborClient(2*time.Second).FetchJournalEntries(context.Background(), JournalEntryQuery{Limit: 10})
	if err != nil {
		t.Fatalf("FetchJournalEntries: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].TotalAmount != 2500000 || page.Items[0].Lines[0].Direction != "DEBIT" || page.NextCursor != nil {
		t.Fatalf("unexpected page: %+v", page)
	}
}

func TestStubNeighborProblemDetailsBecomesTypedError(t *testing.T) {
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"type":"https://errors.labbank.example/service-unavailable","title":"Service unavailable","status":503,"code":"SERVICE_UNAVAILABLE","detail":"ledger database is down"}`))
	}))
	defer stub.Close()
	t.Setenv("NEIGHBOR_BASE_URL", stub.URL)

	_, err := neighborClient(2*time.Second).FetchJournalEntries(context.Background(), JournalEntryQuery{})
	var pe *S2ProblemError
	if !errors.As(err, &pe) || pe.StatusCode != http.StatusServiceUnavailable || pe.Code != "SERVICE_UNAVAILABLE" {
		t.Fatalf("error = %v, want 503 SERVICE_UNAVAILABLE *S2ProblemError", err)
	}
}

func TestStubNeighborSlowResponseIsAnUpstreamTimeout(t *testing.T) {
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
		}
	}))
	defer stub.Close()
	t.Setenv("NEIGHBOR_BASE_URL", stub.URL)

	_, err := neighborClient(100*time.Millisecond).FetchJournalEntries(context.Background(), JournalEntryQuery{})
	if !errors.Is(err, ErrUpstreamTimeout) {
		t.Errorf("error = %v, want ErrUpstreamTimeout", err)
	}
}

func TestStubNeighborDownIsServiceUnavailable(t *testing.T) {
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	t.Setenv("NEIGHBOR_BASE_URL", stub.URL)
	stub.Close()

	_, err := neighborClient(time.Second).FetchJournalEntries(context.Background(), JournalEntryQuery{})
	if !errors.Is(err, ErrServiceUnavailable) {
		t.Errorf("error = %v, want ErrServiceUnavailable", err)
	}
}
