package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
)

// newStubNeighborsWithDiscrepancies creates real HTTP stub servers for S2, S3, and S5
// producing exactly `count` deterministic discrepancies in a reconciliation window
// (half AMOUNT_MISMATCH between S2 and S5, half MISSING_IN_SETTLEMENT in S2).
func newStubNeighborsWithDiscrepancies(t *testing.T, count int) (*httptest.Server, *httptest.Server, *httptest.Server) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	today := now.Format("2006-01-02")

	entries := make([]JournalEntryDto, 0, count)
	transfers := make([]TransferDto, 0, count)
	stlItems := make([]SettlementTransactionItem, 0, count/2)

	for i := 1; i <= count; i++ {
		ref := fmt.Sprintf("10000000-0000-4000-8000-%012d", i)
		entryID := fmt.Sprintf("20000000-0000-4000-8000-%012d", i)
		refCopy := ref
		amt := int64(1_000_000 * i)

		entries = append(entries, JournalEntryDto{
			ID:           entryID,
			EntryNumber:  int64(5000 + i),
			EntryType:    "TRANSFER_EXTERNAL",
			ReferenceID:  &refCopy,
			TotalAmount:  amt,
			PostedAt:     now,
			BusinessDate: today,
			Lines: []JournalLineDto{
				{LineNo: 1, AccountID: "a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11", Direction: "DEBIT", Amount: amt, BalanceAfter: 50_000_000},
			},
		})
		transfers = append(transfers, TransferDto{
			ID:              ref,
			SourceAccountID: "a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11",
			Amount:          Money{Amount: amt, Currency: "IRR"},
			Type:            "EXTERNAL",
			Status:          "COMPLETED",
			CreatedAt:       now,
		})
		// First half: reported in S5 with 100,000 IRR fee mismatch -> AMOUNT_MISMATCH.
		// Second half: omitted from S5 -> MISSING_IN_SETTLEMENT.
		if i <= count/2 {
			stlItems = append(stlItems, SettlementTransactionItem{
				TransactionReference: fmt.Sprintf("TX-CONC-%04d", i),
				TransferID:           ref,
				AccountID:            "a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11",
				Amount:               Money{Amount: amt - 100_000, Currency: "IRR"},
				Status:               "SETTLED",
				SettledAt:            now,
			})
		}
	}

	s2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"items": entries, "next_cursor": nil})
	}))
	t.Cleanup(s2.Close)

	s3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"items": transfers, "next_cursor": nil})
	}))
	t.Cleanup(s3.Close)

	s5 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(SettlementReportResponse{
			ReportID:     "0192a7e9-5555-7000-8000-000000000010",
			BusinessDate: today,
			TotalRecords: len(stlItems),
			TotalAmount:  Money{Amount: 10_000_000, Currency: "IRR"},
			GeneratedAt:  now,
			Transactions: stlItems,
		})
	}))
	t.Cleanup(s5.Close)

	return s2, s3, s5
}

// Critical Section 1 (RCN-FR-05):
// Stubs S2, S3, S5 yield exactly 10 discrepancies for a window.
// Five concurrent reconciliation runs execute for the same window.
// Invariant: exactly 10 exception cases exist in DB; zero duplicate (reference_id, discrepancy_type) pairs.
func TestConcurrentReconciliationRuns_NoDuplicateExceptions(t *testing.T) {
	db := lab5IsolatedDB(t)
	db.SetMaxOpenConns(30)
	db.SetMaxIdleConns(25)

	s2, s3, s5 := newStubNeighborsWithDiscrepancies(t, 10)
	srv := &Server{
		cfg:      Config{ServiceName: "S6-RCN"},
		db:       db,
		s2Client: NewS2Client(S2ClientConfig{BaseURL: s2.URL, Timeout: 3 * time.Second}),
		s3Client: NewS3Client(S3ClientConfig{BaseURL: s3.URL, Timeout: 3 * time.Second}),
		s5Client: NewS5Client(S5ClientConfig{BaseURL: s5.URL, Timeout: 3 * time.Second}),
	}
	if err := srv.initDB(); err != nil {
		t.Fatalf("initDB: %v", err)
	}
	// Clear seeded exceptions so the DB assertion counts strictly the 10 discrepancies from this window.
	if _, err := db.Exec(`DELETE FROM exceptions; DELETE FROM outbox;`); err != nil {
		t.Fatalf("clean exceptions: %v", err)
	}

	httpSrv := httptest.NewServer(lab5Router(srv))
	defer httpSrv.Close()

	const workers = 5
	body := []byte(`{"from_time":"2026-12-12T00:00:00Z","to_time":"2026-12-13T00:00:00Z","scope":"ALL"}`)

	var created atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			req, _ := http.NewRequest(http.MethodPost, httpSrv.URL+"/api/v1/reconciliation-runs", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", fmt.Sprintf("rcn-fr05-worker-%d-%s", i, uuid.NewString()))
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Errorf("worker %d request failed: %v", i, err)
				return
			}
			raw, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusCreated {
				created.Add(1)
			} else {
				t.Errorf("worker %d got unexpected status %d: %s", i, resp.StatusCode, string(raw))
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if created.Load() != workers {
		t.Fatalf("want %d created runs, got %d", workers, created.Load())
	}

	// Assert invariant directly in PostgreSQL.
	var totalExceptions, duplicatePairs, outboxEvents int
	if err := db.QueryRow(`SELECT COUNT(*) FROM exceptions`).Scan(&totalExceptions); err != nil {
		t.Fatalf("count exceptions: %v", err)
	}
	if err := db.QueryRow(`
		SELECT COUNT(*) FROM (
			SELECT reference_id, discrepancy_type
			FROM exceptions
			GROUP BY reference_id, discrepancy_type
			HAVING COUNT(*) > 1
		) dups
	`).Scan(&duplicatePairs); err != nil {
		t.Fatalf("count duplicate pairs: %v", err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM outbox WHERE routing_key = $1`, RoutingKeyExceptionOpened).Scan(&outboxEvents); err != nil {
		t.Fatalf("count outbox: %v", err)
	}

	if totalExceptions != 10 {
		t.Fatalf("DB invariant violated: exceptions count = %d, want exactly 10", totalExceptions)
	}
	if duplicatePairs != 0 {
		t.Fatalf("DB invariant violated: found %d duplicate (reference_id, discrepancy_type) pairs", duplicatePairs)
	}
	if outboxEvents != 10 {
		t.Fatalf("DB invariant violated: ExceptionOpened outbox events = %d, want exactly 10", outboxEvents)
	}
}

// Critical Section 2 (RCN-FR-04):
// One OPEN exception; 10 concurrent PATCH /api/v1/exceptions/{id}/resolve requests that all saw
// the exception as OPEN (version 1) and attempt to resolve it with different resolution notes.
// Invariant: exactly 1 succeeds (200), 9 receive 409 CONFLICT, and the DB stores the winner's notes.
func TestConcurrentResolveException_OnlyOneWins(t *testing.T) {
	db := lab5IsolatedDB(t)
	db.SetMaxOpenConns(30)
	db.SetMaxIdleConns(25)

	srv := &Server{cfg: Config{ServiceName: "S6-RCN"}, db: db}
	if err := srv.initDB(); err != nil {
		t.Fatalf("initDB: %v", err)
	}

	excID := uuid.NewString()
	refID := uuid.NewString()
	if _, err := db.Exec(`
		INSERT INTO exceptions
			(id, job_id, account_id, reference_id, discrepancy_type,
			 expected_amount, actual_amount, difference_amount, currency, status, resolution_notes, version)
		VALUES ($1, NULL, 'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11', $2, 'AMOUNT_MISMATCH',
		        25000000, 24500000, 500000, 'IRR', 'OPEN', NULL, 1)
	`, excID, refID); err != nil {
		t.Fatalf("seed open exception: %v", err)
	}

	httpSrv := httptest.NewServer(lab5Router(srv))
	defer httpSrv.Close()

	const workers = 10
	var okCount, conflictCount atomic.Int32
	var mu sync.Mutex
	var winningNotes, winningOperator string

	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 1; i <= workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			notes := fmt.Sprintf("Resolution approved by auditor #%d (adjustment ticket #%d)", i, 1000+i)
			operator := fmt.Sprintf("auditor_%02d", i)
			payload, _ := json.Marshal(map[string]any{
				"action":            "RESOLVED",
				"notes":             notes,
				"operator_username": operator,
				"version":           1,
			})
			<-start
			req, _ := http.NewRequest(http.MethodPatch, httpSrv.URL+"/api/v1/exceptions/"+excID+"/resolve", bytes.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Errorf("worker %d request failed: %v", i, err)
				return
			}
			raw, _ := io.ReadAll(resp.Body)
			resp.Body.Close()

			switch resp.StatusCode {
			case http.StatusOK:
				okCount.Add(1)
				mu.Lock()
				winningNotes = notes
				winningOperator = operator
				mu.Unlock()
			case http.StatusConflict:
				conflictCount.Add(1)
				var p ProblemDetails
				if err := json.Unmarshal(raw, &p); err != nil || p.Code != "CONFLICT" || p.Detail == "" {
					t.Errorf("worker %d invalid 409 Problem Details: %s", i, string(raw))
				}
			default:
				t.Errorf("worker %d got unexpected status %d: %s", i, resp.StatusCode, string(raw))
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if okCount.Load() != 1 || conflictCount.Load() != workers-1 {
		t.Fatalf("want exactly 1 OK and %d Conflict, got %d OK and %d Conflict",
			workers-1, okCount.Load(), conflictCount.Load())
	}

	// Assert invariant directly in PostgreSQL: stored resolution matches the single winner.
	var dbStatus, dbNotes, dbResolvedBy string
	var dbVersion int
	if err := db.QueryRow(`
		SELECT status, COALESCE(resolution_notes, ''), COALESCE(resolved_by, ''), version
		FROM exceptions
		WHERE id = $1
	`, excID).Scan(&dbStatus, &dbNotes, &dbResolvedBy, &dbVersion); err != nil {
		t.Fatalf("query resolved exception: %v", err)
	}
	if dbStatus != "RESOLVED" {
		t.Fatalf("DB status = %q, want RESOLVED", dbStatus)
	}
	if dbNotes != winningNotes || dbResolvedBy != winningOperator {
		t.Fatalf("DB resolution (%q by %q) does not match winning request (%q by %q)",
			dbNotes, dbResolvedBy, winningNotes, winningOperator)
	}
	if dbVersion != 2 {
		t.Fatalf("DB version = %d, want 2", dbVersion)
	}
}

// Section 5: Concurrent Idempotency-Key test on POST /api/v1/reconciliation-runs.
// Ten concurrent requests with the exact same Idempotency-Key and body:
// Invariant: exactly 1 reconciliation_jobs row created; every response is either the same 201 job ID or 409 CONFLICT; zero 500s.
func TestConcurrentIdempotencyKey_TenRequestsOneEffect(t *testing.T) {
	db := lab5IsolatedDB(t)
	db.SetMaxOpenConns(30)
	db.SetMaxIdleConns(25)

	s2, s3, s5 := newStubNeighborsWithDiscrepancies(t, 2)
	srv := &Server{
		cfg:      Config{ServiceName: "S6-RCN"},
		db:       db,
		s2Client: NewS2Client(S2ClientConfig{BaseURL: s2.URL, Timeout: 3 * time.Second}),
		s3Client: NewS3Client(S3ClientConfig{BaseURL: s3.URL, Timeout: 3 * time.Second}),
		s5Client: NewS5Client(S5ClientConfig{BaseURL: s5.URL, Timeout: 3 * time.Second}),
	}
	if err := srv.initDB(); err != nil {
		t.Fatalf("initDB: %v", err)
	}
	beforeJobs := lab5CountRows(t, db, "reconciliation_jobs")

	httpSrv := httptest.NewServer(lab5Router(srv))
	defer httpSrv.Close()

	const workers = 10
	sharedKey := "idem-concurrent-" + uuid.NewString()
	body := []byte(`{"from_time":"2026-12-12T00:00:00Z","to_time":"2026-12-13T00:00:00Z","scope":"ALL"}`)

	var mu sync.Mutex
	var firstJobID string
	var createdCount, conflictCount atomic.Int32

	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			req, _ := http.NewRequest(http.MethodPost, httpSrv.URL+"/api/v1/reconciliation-runs", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", sharedKey)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Errorf("worker %d request failed: %v", i, err)
				return
			}
			raw, _ := io.ReadAll(resp.Body)
			resp.Body.Close()

			switch resp.StatusCode {
			case http.StatusCreated:
				createdCount.Add(1)
				var job ReconciliationJob
				if err := json.Unmarshal(raw, &job); err != nil || job.ID == "" {
					t.Errorf("worker %d invalid 201 body: %s", i, string(raw))
					return
				}
				mu.Lock()
				if firstJobID == "" {
					firstJobID = job.ID
				} else if job.ID != firstJobID {
					t.Errorf("worker %d got second job ID %s, want %s", i, job.ID, firstJobID)
				}
				mu.Unlock()
			case http.StatusConflict:
				conflictCount.Add(1)
			default:
				t.Errorf("worker %d unexpected status %d: %s", i, resp.StatusCode, string(raw))
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if createdCount.Load() < 1 || createdCount.Load()+conflictCount.Load() != workers {
		t.Fatalf("unexpected outcomes: created=%d conflict=%d total=%d", createdCount.Load(), conflictCount.Load(), workers)
	}

	afterJobs := lab5CountRows(t, db, "reconciliation_jobs")
	if afterJobs != beforeJobs+1 {
		t.Fatalf("DB invariant violated: reconciliation_jobs count = %d, want %d (created %d jobs)",
			afterJobs, beforeJobs+1, afterJobs-beforeJobs)
	}
}

// Unit tests for PostgreSQL error mapping (SQLSTATE -> 409/422 Problem Details, never 500)
// and bounded transaction retry (40001 / 40P01).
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
		{"ErrConflict sentinel", ErrConflict, http.StatusConflict, "CONFLICT"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPatch, "/api/v1/exceptions/test/resolve", nil)
			writeDBError(rec, req, tc.err, "Database Error")
			lab5AssertProblem(t, rec, tc.wantStatus, tc.wantCode)
		})
	}
}

func TestWithTxRetryRetriesUpToThreeTimesAndReturnsErrConflict(t *testing.T) {
	var attempts int
	err := withTxRetry(context.Background(), 3, func(ctx context.Context) error {
		attempts++
		return &pq.Error{Code: "40001"}
	})
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3", attempts)
	}
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict", err)
	}

	// Succeeds on 2nd attempt after a 40P01 deadlock.
	attempts = 0
	err = withTxRetry(context.Background(), 3, func(ctx context.Context) error {
		attempts++
		if attempts == 1 {
			return &pq.Error{Code: "40P01"}
		}
		return nil
	})
	if err != nil || attempts != 2 {
		t.Fatalf("want nil error on 2nd attempt, got err=%v attempts=%d", err, attempts)
	}
}

func TestResolveExceptionStaleVersionReturns409(t *testing.T) {
	srv, router := lab5SeededServer(t)

	// Seeded exception e1111111-... starts OPEN with version=1.
	// Sending stale version=99 must return 409 CONFLICT without modifying DB.
	body := `{"action":"RESOLVED","notes":"stale edit","operator_username":"auditor_stale","version":99}`
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/exceptions/e1111111-1111-1111-1111-111111111111/resolve", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	lab5AssertProblem(t, rec, http.StatusConflict, "CONFLICT")

	// DB status must remain OPEN and version must remain 1.
	var status string
	var version int
	if err := srv.db.QueryRow(`SELECT status, version FROM exceptions WHERE id = 'e1111111-1111-1111-1111-111111111111'`).Scan(&status, &version); err != nil {
		t.Fatalf("query exception: %v", err)
	}
	if status != "OPEN" || version != 1 {
		t.Fatalf("got status=%s version=%d, want OPEN / 1", status, version)
	}
}
