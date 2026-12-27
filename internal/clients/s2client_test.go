package clients

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"example.com/softwarelab/starter/internal/logging"
)

func TestS2Client_FetchJournalEntries(t *testing.T) {
	testCursor := "cursor_page_2"
	refID := "0192a7e4-6b1d-7c3e-9a41-2f5d8e0b7c11"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/journal-entries" {
			t.Errorf("unexpected path: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if cid := r.Header.Get("X-Correlation-ID"); cid != "test-cid-123" {
			t.Errorf("expected X-Correlation-ID test-cid-123, got: %s", cid)
		}
		if r.URL.Query().Get("limit") != "50" {
			t.Errorf("expected limit=50, got: %s", r.URL.Query().Get("limit"))
		}
		resp := PagedJournalEntries{
			Items: []JournalEntryDto{
				{
					ID:           "0192a7e4-0001-7c3e-9a41-000000000001",
					EntryNumber:  501,
					EntryType:    "TRANSFER_INTERNAL",
					ReferenceID:  &refID,
					TotalAmount:  25000000,
					PostedAt:     time.Now().UTC(),
					BusinessDate: "2026-10-31",
					Lines: []JournalLineDto{
						{LineNo: 1, AccountID: "acc-1", Direction: "DEBIT", Amount: 25000000, BalanceAfter: 75000000},
						{LineNo: 2, AccountID: "acc-2", Direction: "CREDIT", Amount: 25000000, BalanceAfter: 25000000},
					},
				},
			},
			NextCursor: &testCursor,
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	client := NewS2Client(S2ClientConfig{BaseURL: server.URL, Timeout: 2 * time.Second})
	ctx := logging.WithCorrelationID(context.Background(), "test-cid-123")
	result, err := client.FetchJournalEntries(ctx, JournalEntryQuery{Limit: 50})
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	if len(result.Items) != 1 || result.Items[0].TotalAmount != 25000000 {
		t.Fatalf("unexpected items: %+v", result.Items)
	}
	if result.NextCursor == nil || *result.NextCursor != testCursor {
		t.Errorf("expected next_cursor %s, got %v", testCursor, result.NextCursor)
	}
}

func TestS2Client_FetchTrialBalance(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/reports/trial-balance" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(TrialBalanceResponse{
			AsOfDate:    "2026-10-31",
			TotalDebit:  100000000,
			TotalCredit: 100000000,
			IsBalanced:  true,
			Accounts: []TrialBalanceAccountDto{
				{AccountID: "acc-1", TotalDebits: 100000000, TotalCredits: 0, Balance: 100000000},
				{AccountID: "acc-2", TotalDebits: 0, TotalCredits: 100000000, Balance: -100000000},
			},
		})
	}))
	defer server.Close()

	tb, err := NewS2Client(S2ClientConfig{BaseURL: server.URL, Timeout: 2 * time.Second}).FetchTrialBalance(context.Background())
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	if !tb.IsBalanced || tb.TotalDebit != tb.TotalCredit {
		t.Errorf("unexpected trial balance: %+v", tb)
	}
}

func TestS2Client_FetchTrialBalance_Unbalanced(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(TrialBalanceResponse{
			AsOfDate: "2026-10-31", TotalDebit: 100000000, TotalCredit: 95000000, IsBalanced: false,
		})
	}))
	defer server.Close()

	_, err := NewS2Client(S2ClientConfig{BaseURL: server.URL, Timeout: 2 * time.Second}).FetchTrialBalance(context.Background())
	if !errors.Is(err, ErrTrialBalanceFailed) {
		t.Fatalf("expected ErrTrialBalanceFailed, got: %v", err)
	}
}

func TestS2Client_ProblemDetailsError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"type":"https://errors.labbank.example/not-found","title":"Account Not Found","status":404,"code":"NOT_FOUND","detail":"Account ID not found in ledger database"}`))
	}))
	defer server.Close()

	_, err := NewS2Client(S2ClientConfig{BaseURL: server.URL, Timeout: 2 * time.Second}).FetchJournalEntries(context.Background(), JournalEntryQuery{})
	var s2Err *S2ProblemError
	if !errors.As(err, &s2Err) || s2Err.StatusCode != http.StatusNotFound || s2Err.Code != "NOT_FOUND" {
		t.Fatalf("expected 404 NOT_FOUND *S2ProblemError, got %v", err)
	}
}
