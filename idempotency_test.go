package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/google/uuid"
)

func doJSONPost(h http.Handler, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// Section 3 Test 1: First request with Idempotency-Key creates exactly one reconciliation job.
func TestIdempotencyFirstRequestCreatesOneEffect(t *testing.T) {
	srv, router := lab5SeededServer(t)
	beforeJobs := lab5CountRows(t, srv.db, "reconciliation_jobs")

	key := uuid.NewString()
	body := `{"from_time":"2026-12-05T00:00:00Z","to_time":"2026-12-06T00:00:00Z","scope":"ALL"}`
	rec := doJSONPost(router, "/api/v1/reconciliation-runs", body, map[string]string{
		"Idempotency-Key": key,
	})

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body: %s)", rec.Code, rec.Body.String())
	}

	var job ReconciliationJob
	if err := json.Unmarshal(rec.Body.Bytes(), &job); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if _, err := uuid.Parse(job.ID); err != nil {
		t.Fatalf("job.ID %q is not a UUID", job.ID)
	}

	afterJobs := lab5CountRows(t, srv.db, "reconciliation_jobs")
	if afterJobs != beforeJobs+1 {
		t.Errorf("reconciliation_jobs count = %d, want %d", afterJobs, beforeJobs+1)
	}
	if got := lab5CountRows(t, srv.db, "idempotency_keys"); got != 1 {
		t.Errorf("idempotency_keys count = %d, want 1", got)
	}
}

// Section 3 Test 2: Repeating the same Idempotency-Key + same body returns the identical response
// and produces still only one database effect.
func TestIdempotencyRepeatSameKeySameBodyReturnsSameResponseAndOneEffect(t *testing.T) {
	srv, router := lab5SeededServer(t)
	beforeJobs := lab5CountRows(t, srv.db, "reconciliation_jobs")

	key := uuid.NewString()
	body1 := `{"from_time":"2026-12-05T00:00:00Z","to_time":"2026-12-06T00:00:00Z","scope":"ALL"}`
	// Same semantic JSON body with different key order / whitespace to verify canonical hashing.
	body2 := `{ "scope": "ALL", "to_time": "2026-12-06T00:00:00Z", "from_time": "2026-12-05T00:00:00Z" }`

	rec1 := doJSONPost(router, "/api/v1/reconciliation-runs", body1, map[string]string{"Idempotency-Key": key})
	if rec1.Code != http.StatusCreated {
		t.Fatalf("first call status = %d, want 201 (body: %s)", rec1.Code, rec1.Body.String())
	}

	rec2 := doJSONPost(router, "/api/v1/reconciliation-runs", body2, map[string]string{"Idempotency-Key": key})
	if rec2.Code != http.StatusCreated {
		t.Fatalf("second call status = %d, want 201 (body: %s)", rec2.Code, rec2.Body.String())
	}

	var job1, job2 ReconciliationJob
	if err := json.Unmarshal(rec1.Body.Bytes(), &job1); err != nil {
		t.Fatalf("unmarshal job1: %v", err)
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &job2); err != nil {
		t.Fatalf("unmarshal job2: %v", err)
	}
	if job1.ID != job2.ID {
		t.Errorf("replayed job ID = %s, want identical %s", job2.ID, job1.ID)
	}

	afterJobs := lab5CountRows(t, srv.db, "reconciliation_jobs")
	if afterJobs != beforeJobs+1 {
		t.Errorf("reconciliation_jobs count = %d, want %d (duplicate effect created!)", afterJobs, beforeJobs+1)
	}
}

// Section 3 Test 3: Reusing the same Idempotency-Key with a different body returns 409 IDEMPOTENCY_KEY_REUSED.
func TestIdempotencySameKeyDifferentBodyReturns409Reused(t *testing.T) {
	srv, router := lab5SeededServer(t)
	beforeJobs := lab5CountRows(t, srv.db, "reconciliation_jobs")

	key := uuid.NewString()
	bodyA := `{"from_time":"2026-12-05T00:00:00Z","to_time":"2026-12-06T00:00:00Z","scope":"ALL"}`
	bodyB := `{"from_time":"2026-12-04T00:00:00Z","to_time":"2026-12-06T00:00:00Z","scope":"PAYA"}`

	rec1 := doJSONPost(router, "/api/v1/reconciliation-runs", bodyA, map[string]string{"Idempotency-Key": key})
	if rec1.Code != http.StatusCreated {
		t.Fatalf("first call status = %d, want 201", rec1.Code)
	}

	rec2 := doJSONPost(router, "/api/v1/reconciliation-runs", bodyB, map[string]string{"Idempotency-Key": key})
	lab5AssertProblem(t, rec2, http.StatusConflict, "IDEMPOTENCY_KEY_REUSED")

	afterJobs := lab5CountRows(t, srv.db, "reconciliation_jobs")
	if afterJobs != beforeJobs+1 {
		t.Errorf("reconciliation_jobs count = %d, want %d", afterJobs, beforeJobs+1)
	}
}

// Section 3 Concurrency Test: Simultaneous requests with the same Idempotency-Key serialize via
// INSERT ... ON CONFLICT DO NOTHING so only one job is created.
func TestIdempotencyConcurrentRequestsCreateOnlyOneEffect(t *testing.T) {
	srv, router := lab5SeededServer(t)
	beforeJobs := lab5CountRows(t, srv.db, "reconciliation_jobs")

	key := uuid.NewString()
	body := `{"from_time":"2026-12-05T00:00:00Z","to_time":"2026-12-06T00:00:00Z","scope":"ALL"}`

	const workers = 5
	startCh := make(chan struct{})
	results := make([]*httptest.ResponseRecorder, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(idx int) {
			defer wg.Done()
			<-startCh
			results[idx] = doJSONPost(router, "/api/v1/reconciliation-runs", body, map[string]string{
				"Idempotency-Key": key,
			})
		}(i)
	}
	close(startCh)
	wg.Wait()

	var firstID string
	for i, rec := range results {
		if rec.Code != http.StatusCreated {
			t.Fatalf("worker %d: status = %d, want 201 (body: %s)", i, rec.Code, rec.Body.String())
		}
		var job ReconciliationJob
		if err := json.Unmarshal(rec.Body.Bytes(), &job); err != nil {
			t.Fatalf("worker %d: invalid JSON: %v", i, err)
		}
		if firstID == "" {
			firstID = job.ID
		} else if job.ID != firstID {
			t.Errorf("worker %d got job ID %s, want %s", i, job.ID, firstID)
		}
	}

	afterJobs := lab5CountRows(t, srv.db, "reconciliation_jobs")
	if afterJobs != beforeJobs+1 {
		t.Errorf("reconciliation_jobs count = %d, want %d after %d concurrent requests", afterJobs, beforeJobs+1, workers)
	}
}
