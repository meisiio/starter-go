package httpapi

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestAPIReadyReturns200WhenDatabaseIsUp(t *testing.T) {
	_, router := seededServer(t)
	rec := doReq(router, http.MethodGet, "/ready", nil)
	wantStatus(t, rec, http.StatusOK)
	var body ReadyResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Status != "ready" || body.Database != "connected" {
		t.Errorf("unexpected body: %+v", body)
	}
}

func TestAPIListExceptionsEmptyResultIsEmptyArrayNotNull(t *testing.T) {
	_, router := seededServer(t)
	rec := doReq(router, http.MethodGet, "/api/v1/exceptions?status=DISMISSED", nil)
	wantStatus(t, rec, http.StatusOK)
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	items, ok := body["items"].([]any)
	if !ok || len(items) != 0 || body["next_cursor"] != nil {
		t.Fatalf("unexpected body: %s", rec.Body)
	}
}

func TestAPIAccountExceptionsUnknownAccountReturnsEmptyArray(t *testing.T) {
	_, router := seededServer(t)
	rec := doReq(router, http.MethodGet, "/api/v1/accounts/"+uuid.NewString()+"/exceptions", nil)
	wantStatus(t, rec, http.StatusOK)
	if got := strings.TrimSpace(rec.Body.String()); got != "[]" {
		t.Fatalf("body = %s, want []", got)
	}
}

func TestAPIAccountExceptionsSeededAccountReturnsItems(t *testing.T) {
	_, router := seededServer(t)
	rec := doReq(router, http.MethodGet, "/api/v1/accounts/"+seedAccountID+"/exceptions", nil)
	wantStatus(t, rec, http.StatusOK)
	var items []AccountExceptionItem
	if err := json.Unmarshal(rec.Body.Bytes(), &items); err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 {
		t.Fatalf("got %d items, want 2", len(items))
	}
	types := map[string]bool{}
	for _, it := range items {
		types[it.DiscrepancyType] = true
		if it.ReferenceID == "" || it.Currency != "IRR" || it.Difference != it.ExpectedAmount-it.ActualAmount {
			t.Errorf("bad item: %+v", it)
		}
	}
	if !types["AMOUNT_MISMATCH"] || !types["MISSING_IN_SETTLEMENT"] {
		t.Errorf("unexpected types: %v", types)
	}
}

func TestAPIAccountExceptionsKnownAccountWithoutExceptionsReturnsEmptyArray(t *testing.T) {
	_, router := seededServer(t)
	rec := doReq(router, http.MethodGet, "/api/v1/accounts/"+seedAccount2ID+"/exceptions", nil)
	wantStatus(t, rec, http.StatusOK)
	if got := strings.TrimSpace(rec.Body.String()); got != "[]" {
		t.Errorf("body = %s, want []", got)
	}
}

func TestAPITriggerJobCreatesAndStoresJob(t *testing.T) {
	srv, router := seededServer(t)
	rec := doReq(router, http.MethodPost, "/api/v1/reconciliations/jobs", nil)
	wantStatus(t, rec, http.StatusCreated)
	var job ReconciliationJob
	if err := json.Unmarshal(rec.Body.Bytes(), &job); err != nil {
		t.Fatal(err)
	}
	if _, err := uuid.Parse(job.ID); err != nil {
		t.Errorf("job id %q not UUID", job.ID)
	}
	if job.Status != "COMPLETED" || !job.ToTime.After(job.FromTime) || job.TotalAmountReconciled.Currency != "IRR" {
		t.Errorf("unexpected job: %+v", job)
	}
	var n int
	if err := srv.DB.QueryRow(`SELECT COUNT(*) FROM reconciliation_jobs WHERE id = $1`, job.ID).Scan(&n); err != nil || n != 1 {
		t.Errorf("job not stored: n=%d err=%v", n, err)
	}
}
