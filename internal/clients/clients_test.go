package clients

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestContractFixtureS2RealShapeAndAuth(t *testing.T) {
	const token = "s2-read-token-example-value"
	const revToken = "s2-rev-token-example-value"
	var sawEntriesAuth, sawEntryAuth, sawTBAuth, sawRevAuth string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/v1/journal-entries":
			sawEntriesAuth = r.Header.Get("Authorization")
			if sawEntriesAuth != "Bearer "+token {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{{
					"id":           "0192a7e9-0001-7000-8000-000000000001",
					"entry_number": 42,
					"entry_type":   "TRANSFER_INTERNAL",
					"reference_id": "11111111-1111-4111-8111-111111111111",
					"total_amount": map[string]any{"amount": 250000, "currency": "IRR"},
					"posted_at":    "2026-12-27T10:00:00Z",
					"is_reversed":  true,
					"lines": []map[string]any{
						{"line_no": 1, "account_id": "acc-1", "direction": "DEBIT", "amount": 250000, "balance_after": 0},
					},
				}},
				"next_cursor": nil,
			})
		case r.Method == "GET" && r.URL.Path == "/api/v1/journal-entries/e-1":
			sawEntryAuth = r.Header.Get("Authorization")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           "e-1",
				"total_amount": map[string]any{"amount": 5000, "currency": "IRR"},
				"lines":        []map[string]any{{"line_no": 1, "direction": "DEBIT", "amount": 5000}},
			})
		case r.Method == "GET" && r.URL.Path == "/api/v1/reports/trial-balance":
			sawTBAuth = r.Header.Get("Authorization")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"as_of_date": "2026-12-27", "total_debit": 100, "total_credit": 100, "is_balanced": true,
				"accounts": []map[string]any{{"account_id": "a1", "total_debit": 100, "total_credit": 0, "balance": 100}},
			})
		case r.Method == "POST" && r.URL.Path == "/api/v1/journal-entries/e-1/reverse":
			sawRevAuth = r.Header.Get("Authorization")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"entry_id":"rev-1"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := NewS2Client(S2ClientConfig{BaseURL: srv.URL, ReadToken: token, ReverseToken: revToken, Retry: RetryPolicy{MaxAttempts: 1}})
	page, err := c.FetchJournalEntries(context.Background(), JournalEntryQuery{Limit: 10})
	if err != nil {
		t.Fatalf("FetchJournalEntries: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].TotalAmount != 250000 || !page.Items[0].IsReversed {
		t.Fatalf("unexpected entry: %+v", page.Items)
	}
	entry, err := c.FetchJournalEntry(context.Background(), "e-1")
	if err != nil || entry.DebitTotal() != 5000 {
		t.Fatalf("FetchJournalEntry: %+v err=%v", entry, err)
	}
	tb, err := c.FetchTrialBalance(context.Background())
	if err != nil || tb.Accounts[0].TotalDebits != 100 {
		t.Fatalf("FetchTrialBalance: %+v err=%v", tb, err)
	}
	if st, _, err := c.ReverseEntry(context.Background(), "k1", "e-1", ReverseRequest{EntryID: "e-1"}); err != nil || st != 201 {
		t.Fatalf("ReverseEntry: st=%d err=%v", st, err)
	}
	if sawEntriesAuth != "Bearer "+token || sawEntryAuth != "Bearer "+token || sawTBAuth != "Bearer "+token || sawRevAuth != "Bearer "+revToken {
		t.Fatalf("auth headers mismatch: %q %q %q %q", sawEntriesAuth, sawEntryAuth, sawTBAuth, sawRevAuth)
	}
}

func TestContractFixtureS3RealShapeAndAuth(t *testing.T) {
	const token = "s3-neighbor-token-example"
	var sawAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth = r.Header.Get("Authorization")
		if sawAuth != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{{
				"id":                "33333333-3333-4333-8333-333333333333",
				"source_account_id": "a1",
				"dest_account_id":   "a2",
				"amount":            2500,
				"currency":          "IRR",
				"is_internal":       true,
				"status":            "SETTLED",
				"created_at":        "2026-12-27T10:00:00Z",
			}},
			"next_cursor": nil,
		})
	}))
	defer srv.Close()

	c := NewS3Client(S3ClientConfig{BaseURL: srv.URL, Token: token, Retry: RetryPolicy{MaxAttempts: 1}})
	page, err := c.FetchTransfers(context.Background(), TransferQuery{Limit: 10})
	if err != nil {
		t.Fatalf("FetchTransfers: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].Amount.Amount != 2500 || page.Items[0].Type != "INTERNAL" || page.Items[0].Status != "SETTLED" || page.Items[0].DestAccountID != "a2" {
		t.Fatalf("unexpected transfer: %+v", page.Items)
	}
}

func TestContractFixtureS5RealShape(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"report_id":     "rep-1",
			"business_date": "2026-12-27",
			"generated_at":  "2026-12-27T20:30:00Z",
			"summary": map[string]any{
				"totalCount": 1, "totalAmount": 2500000, "successCount": 1, "failedCount": 0,
			},
			"transactions": []map[string]any{{
				"transactionId":   "55555555-5555-4555-8555-555555555555",
				"sourceIban":      "IR120990000000000000000001",
				"destinationIban": "IR120120000000000000000002",
				"amount":          2500000,
				"currency":        "IRR",
				"settlementType":  "SATNA",
				"status":          "SETTLED_CONFIRMED",
				"settledAt":       "2026-12-27T11:00:00Z",
			}},
		})
	}))
	defer srv.Close()

	c := NewS5Client(S5ClientConfig{BaseURL: srv.URL, Retry: RetryPolicy{MaxAttempts: 1}})
	rep, err := c.FetchSettlementReport(context.Background(), "2026-12-27")
	if err != nil {
		t.Fatalf("FetchSettlementReport failed on real S5 payload: %v", err)
	}
	if rep.TotalRecords != 1 || rep.TotalAmount.Amount != 2500000 || len(rep.Transactions) != 1 {
		t.Fatalf("unexpected report: %+v", rep)
	}
	tx := rep.Transactions[0]
	if tx.TransferID != "55555555-5555-4555-8555-555555555555" || tx.Amount.Amount != 2500000 || tx.Channel != "SATNA" || tx.Status != "SETTLED_CONFIRMED" {
		t.Fatalf("unexpected tx: %+v", tx)
	}
}

func TestFlexibleMoneyRejectsFloats(t *testing.T) {
	var m FlexibleMoney
	if err := json.Unmarshal([]byte(`12.5`), &m); err == nil {
		t.Fatal("float amount must be rejected")
	}
	if err := json.Unmarshal([]byte(`{"amount":12.5,"currency":"IRR"}`), &m); err == nil {
		t.Fatal("nested float amount must be rejected")
	}
}

func TestResilienceRetriesTransientOnly(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if attempts.Add(1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}, "next_cursor": nil})
	}))
	defer srv.Close()

	c := NewS2Client(S2ClientConfig{BaseURL: srv.URL, Retry: RetryPolicy{MaxAttempts: 3, InitialInterval: 5 * time.Millisecond, MaxInterval: 10 * time.Millisecond}})
	if _, err := c.FetchJournalEntries(context.Background(), JournalEntryQuery{Limit: 1}); err != nil {
		t.Fatalf("expected success on retry 3: %v", err)
	}
	if attempts.Load() != 3 {
		t.Fatalf("attempts = %d, want 3", attempts.Load())
	}

	var calls400 atomic.Int32
	srv400 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls400.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv400.Close()
	c2 := NewS2Client(S2ClientConfig{BaseURL: srv400.URL, Retry: RetryPolicy{MaxAttempts: 3, InitialInterval: 5 * time.Millisecond}})
	_, err := c2.FetchJournalEntries(context.Background(), JournalEntryQuery{Limit: 1})
	if err == nil || calls400.Load() != 1 {
		t.Fatalf("400 must not be retried: calls=%d err=%v", calls400.Load(), err)
	}
}

func TestS2ClientTrialBalanceUnbalanced(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"total_debit": 100, "total_credit": 90, "is_balanced": false})
	}))
	defer srv.Close()
	c := NewS2Client(S2ClientConfig{BaseURL: srv.URL, Retry: RetryPolicy{MaxAttempts: 1}})
	if _, err := c.FetchTrialBalance(context.Background()); !errors.Is(err, ErrTrialBalanceFailed) {
		t.Fatalf("want ErrTrialBalanceFailed, got %v", err)
	}
}
