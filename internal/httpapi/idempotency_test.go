package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/google/uuid"
)

func TestIdempotencyFirstRequestCreatesOneEffect(t *testing.T) {
	srv, router := seededServer(t)
	beforeJobs := countRows(t, srv.DB, "reconciliation_jobs")
	key := uuid.NewString()
	body := `{"from_time":"2026-12-05T00:00:00Z","to_time":"2026-12-06T00:00:00Z","scope":"ALL"}`
	rec := doJSONPost(router, "/api/v1/reconciliation-runs", body, map[string]string{"Idempotency-Key": key})
	wantStatus(t, rec, http.StatusCreated)
	if countRows(t, srv.DB, "reconciliation_jobs") != beforeJobs+1 {
		t.Fatalf("expected 1 new job")
	}
	if countRows(t, srv.DB, "idempotency_keys") != 1 {
		t.Fatalf("expected 1 idempotency key")
	}
}

func TestIdempotencyRepeatSameKeySameBodyReturnsSameResponseAndOneEffect(t *testing.T) {
	srv, router := seededServer(t)
	beforeJobs := countRows(t, srv.DB, "reconciliation_jobs")
	key := uuid.NewString()
	rec1 := doJSONPost(router, "/api/v1/reconciliation-runs", `{"from_time":"2026-12-05T00:00:00Z","to_time":"2026-12-06T00:00:00Z","scope":"ALL"}`, map[string]string{"Idempotency-Key": key})
	rec2 := doJSONPost(router, "/api/v1/reconciliation-runs", `{ "scope": "ALL", "to_time": "2026-12-06T00:00:00Z", "from_time": "2026-12-05T00:00:00Z" }`, map[string]string{"Idempotency-Key": key})
	wantStatus(t, rec1, http.StatusCreated)
	wantStatus(t, rec2, http.StatusCreated)
	var j1, j2 ReconciliationJob
	_ = json.Unmarshal(rec1.Body.Bytes(), &j1)
	_ = json.Unmarshal(rec2.Body.Bytes(), &j2)
	if j1.ID != j2.ID || countRows(t, srv.DB, "reconciliation_jobs") != beforeJobs+1 {
		t.Fatalf("replay created duplicate job: %s vs %s", j1.ID, j2.ID)
	}
}

func TestIdempotencySameKeyDifferentBodyReturns409Reused(t *testing.T) {
	srv, router := seededServer(t)
	beforeJobs := countRows(t, srv.DB, "reconciliation_jobs")
	key := uuid.NewString()
	wantStatus(t, doJSONPost(router, "/api/v1/reconciliation-runs", `{"from_time":"2026-12-05T00:00:00Z","to_time":"2026-12-06T00:00:00Z","scope":"ALL"}`, map[string]string{"Idempotency-Key": key}), 201)
	assertProblem(t, doJSONPost(router, "/api/v1/reconciliation-runs", `{"from_time":"2026-12-04T00:00:00Z","to_time":"2026-12-06T00:00:00Z","scope":"PAYA"}`, map[string]string{"Idempotency-Key": key}), 409, "IDEMPOTENCY_KEY_REUSED")
	if countRows(t, srv.DB, "reconciliation_jobs") != beforeJobs+1 {
		t.Fatalf("expected still 1 job")
	}
}

func TestIdempotencyConcurrentRequestsCreateOnlyOneEffect(t *testing.T) {
	srv, router := seededServer(t)
	beforeJobs := countRows(t, srv.DB, "reconciliation_jobs")
	key := uuid.NewString()
	body := `{"from_time":"2026-12-05T00:00:00Z","to_time":"2026-12-06T00:00:00Z","scope":"ALL"}`
	const workers = 5
	start := make(chan struct{})
	results := make([]*httptest.ResponseRecorder, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(idx int) {
			defer wg.Done()
			<-start
			results[idx] = doJSONPost(router, "/api/v1/reconciliation-runs", body, map[string]string{"Idempotency-Key": key})
		}(i)
	}
	close(start)
	wg.Wait()
	var firstID string
	for i, rec := range results {
		wantStatus(t, rec, http.StatusCreated)
		var j ReconciliationJob
		_ = json.Unmarshal(rec.Body.Bytes(), &j)
		if firstID == "" {
			firstID = j.ID
		} else if j.ID != firstID {
			t.Errorf("worker %d got %s, want %s", i, j.ID, firstID)
		}
	}
	if countRows(t, srv.DB, "reconciliation_jobs") != beforeJobs+1 {
		t.Fatalf("expected 1 job after concurrent requests")
	}
}
