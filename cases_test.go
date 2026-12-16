package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func casesServer(t *testing.T) (*Server, http.Handler) {
	t.Helper()
	srv := &Server{cfg: Config{ServiceName: "S6-RCN"}, db: lab5IsolatedDB(t)}
	if err := srv.initDB(); err != nil {
		t.Fatalf("initDB: %v", err)
	}
	return srv, srv.routes()
}

func call(h http.Handler, method, path, key, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func wantStatus(t *testing.T, rec *httptest.ResponseRecorder, want int) {
	t.Helper()
	if rec.Code != want {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, want, rec.Body.String())
	}
}

func TestReconciliationJobsListIsPaginated(t *testing.T) {
	srv, h := casesServer(t)
	if _, err := srv.db.Exec(`INSERT INTO reconciliation_jobs (id, started_at)
		VALUES ('33333333-3333-4333-8333-333333333333', now())`); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	path := "/api/v1/reconciliation-runs?limit=1"
	for i := 0; i < 3 && path != ""; i++ {
		rec := call(h, "GET", path, "", "")
		wantStatus(t, rec, 200)
		var page struct {
			Items      []ReconciliationJob `json:"items"`
			NextCursor *string             `json:"next_cursor"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		for _, j := range page.Items {
			seen[j.ID] = true
		}
		path = ""
		if page.NextCursor != nil {
			path = "/api/v1/reconciliation-runs?limit=1&cursor=" + *page.NextCursor
		}
	}
	if len(seen) != 2 || path != "" {
		t.Fatalf("seen=%v remaining=%q", seen, path)
	}
	wantStatus(t, call(h, "GET", "/api/v1/reconciliation-runs?limit=201", "", ""), 400)
}

func TestUnknownRouteAndMethodReturnProblemDetails(t *testing.T) {
	h := (&Server{}).routes()
	for _, c := range []struct {
		method, path string
		status       int
		code         string
	}{
		{"GET", "/api/v1/nope", 404, "NOT_FOUND"},
		{"DELETE", "/api/v1/exceptions", 405, "METHOD_NOT_ALLOWED"},
	} {
		rec := call(h, c.method, c.path, "", "")
		wantStatus(t, rec, c.status)
		if rec.Header().Get("Content-Type") != "application/problem+json" || !strings.Contains(rec.Body.String(), c.code) {
			t.Errorf("%s %s: %s %s", c.method, c.path, rec.Header().Get("Content-Type"), rec.Body)
		}
	}
}

func TestDocsAreEmbedded(t *testing.T) {
	t.Chdir(t.TempDir())
	h := (&Server{}).routes()
	for _, p := range []string{"/docs/openapi.yaml", "/docs/swagger.yaml", "/docs/swagger.json"} {
		wantStatus(t, call(h, "GET", p, "", ""), 200)
	}
}

func TestTehranBusinessDates(t *testing.T) {
	at := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	for _, c := range []struct {
		from, to string
		want     []string
	}{
		// a full Tehran day is 20:30Z -> 20:30Z
		{"2026-12-15T20:30:00Z", "2026-12-16T20:30:00Z", []string{"2026-12-16"}},
		{"2026-12-16T20:29:59Z", "2026-12-16T20:30:01Z", []string{"2026-12-16", "2026-12-17"}},
		{"2026-12-16T00:00:00Z", "2026-12-17T00:00:00Z", []string{"2026-12-16", "2026-12-17"}},
	} {
		if got := tehranBusinessDates(at(c.from), at(c.to)); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s..%s = %v, want %v", c.from, c.to, got, c.want)
		}
	}
}

func TestReconcileDuplicatePosting(t *testing.T) {
	ref := "11111111-1111-4111-8111-111111111111"
	e := []JournalEntryDto{
		{ID: "a", ReferenceID: &ref, EntryType: "TRANSFER_INTERNAL", TotalAmount: 100},
		{ID: "b", ReferenceID: &ref, EntryType: "TRANSFER_INTERNAL", TotalAmount: 100},
	}
	o := reconcileRecords(e, true, nil, true, &SettlementReportResponse{}, true)
	if o.MatchedCount != 0 || o.DiscrepancyCount != 1 || o.Discrepancies[0].DiscrepancyType != "DUPLICATE_ENTRY" {
		t.Fatalf("unexpected outcome: %+v", o)
	}
}

func TestReconcileReversalAndRepeatedRowAreNotDuplicates(t *testing.T) {
	ref := "11111111-1111-4111-8111-111111111111"
	first := JournalEntryDto{ID: "a", ReferenceID: &ref, EntryType: "TRANSFER_INTERNAL", TotalAmount: 100}
	e := []JournalEntryDto{first, first, {ID: "b", ReferenceID: &ref, EntryType: "REVERSAL", TotalAmount: 100}}
	o := reconcileRecords(e, true, nil, true, &SettlementReportResponse{}, true)
	if o.DiscrepancyCount != 0 {
		t.Fatalf("unexpected outcome: %+v", o)
	}
}

func TestReconcilePaymentVsLedgerAmount(t *testing.T) {
	ref := "11111111-1111-4111-8111-111111111111"
	e := []JournalEntryDto{{ID: "a", ReferenceID: &ref, EntryType: "TRANSFER_INTERNAL", TotalAmount: 9000}}
	tr := []TransferDto{{ID: ref, Status: "COMPLETED", Amount: Money{100, "IRR"}}}
	o := reconcileRecords(e, true, tr, true, &SettlementReportResponse{}, true)
	if o.MatchedCount != 0 || o.DiscrepancyCount != 1 || o.Discrepancies[0].DiscrepancyType != "AMOUNT_MISMATCH" {
		t.Fatalf("unexpected outcome: %+v", o)
	}
}

func TestReconcileFailedTransferThatWasPostedIsNotMatched(t *testing.T) {
	ref := "11111111-1111-4111-8111-111111111111"
	e := []JournalEntryDto{{ID: "a", ReferenceID: &ref, EntryType: "TRANSFER_INTERNAL", TotalAmount: 100}}
	o := reconcileRecords(e, true, []TransferDto{{ID: ref, Status: "FAILED"}}, true, &SettlementReportResponse{}, true)
	if o.MatchedCount != 0 || o.DiscrepancyCount != 1 || o.Discrepancies[0].DiscrepancyType != "STATUS_CONFLICT" {
		t.Fatalf("unexpected outcome: %+v", o)
	}
}

func TestReconcileUnverifiedExternalIsNotMatchedWhenS5Down(t *testing.T) {
	e := []JournalEntryDto{
		{ID: "a", EntryType: "TRANSFER_EXTERNAL", TotalAmount: 100},
		{ID: "b", EntryType: "TRANSFER_INTERNAL", TotalAmount: 7},
	}
	o := reconcileRecords(e, true, nil, true, nil, false)
	if o.Status != "PARTIAL" || o.MatchedCount != 1 || o.TotalAmountReconciled != 7 {
		t.Fatalf("unexpected outcome: %+v", o)
	}
}
