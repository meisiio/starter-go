package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	openSeedID   = "e1111111-1111-1111-1111-111111111111" // OPEN in seed data
	reviewSeedID = "e2222222-2222-2222-2222-222222222222" // UNDER_REVIEW in seed data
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

func propose(t *testing.T, h http.Handler, excID, by string) CorrectionProposal {
	t.Helper()
	rec := call(h, "POST", "/api/v1/exceptions/"+excID+"/correction-proposals", "",
		`{"action_type":"LEDGER_ADJUSTMENT","amount":{"amount":500000,"currency":"IRR"},"reason":"fee difference","operator_username":"`+by+`"}`)
	wantStatus(t, rec, http.StatusCreated)
	var p CorrectionProposal
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	return p
}

func decision(by string) string { return `{"operator_username":"` + by + `","notes":"checked"}` }

func TestCaseStartReview(t *testing.T) {
	_, h := casesServer(t)
	path := "/api/v1/exceptions/" + openSeedID + "/review"
	wantStatus(t, call(h, "POST", path, "", `{"operator_username":"ali","version":99}`), 409)
	rec := call(h, "POST", path, "", `{"operator_username":"ali","version":1}`)
	wantStatus(t, rec, 200)
	var d Discrepancy
	_ = json.Unmarshal(rec.Body.Bytes(), &d)
	if d.Status != "UNDER_REVIEW" || d.Version != 2 || d.AccountID == "" || d.ResolvedBy != nil {
		t.Fatalf("unexpected case: %+v", d)
	}
	wantStatus(t, call(h, "POST", path, "", `{"operator_username":"ali"}`), 409)
}

func TestCaseProposalApprovedBySecondOperator(t *testing.T) {
	srv, h := casesServer(t)
	p := propose(t, h, openSeedID, "ali")
	base := "/api/v1/correction-proposals/" + p.ID

	var status string
	if err := srv.db.QueryRow(`SELECT status FROM exceptions WHERE id = $1`, openSeedID).Scan(&status); err != nil || status != "UNDER_REVIEW" {
		t.Fatalf("after proposing: status=%q err=%v", status, err)
	}
	wantStatus(t, call(h, "POST", base+"/approve", "", decision(" ALI ")), 403)
	wantStatus(t, call(h, "POST", base+"/approve", "", decision("sara")), 200)

	if err := srv.db.QueryRow(`SELECT status FROM exceptions WHERE id = $1`, openSeedID).Scan(&status); err != nil || status != "RESOLVED" {
		t.Fatalf("after approval: status=%q err=%v", status, err)
	}
	var events int
	if err := srv.db.QueryRow(`SELECT count(*) FROM outbox WHERE routing_key = $1`, RoutingKeyCorrectionApproved).Scan(&events); err != nil || events != 1 {
		t.Fatalf("outbox events=%d err=%v", events, err)
	}
	wantStatus(t, call(h, "POST", base+"/reject", "", decision("sara")), 409)
}

func TestCaseProposalRejectedThenReproposed(t *testing.T) {
	_, h := casesServer(t)
	p := propose(t, h, reviewSeedID, "ali")
	wantStatus(t, call(h, "POST", "/api/v1/correction-proposals/"+p.ID+"/reject", "", decision("sara")), 200)
	propose(t, h, reviewSeedID, "ali")

	list := "/api/v1/exceptions/" + reviewSeedID + "/correction-proposals"
	rec := call(h, "GET", list+"?limit=1", "", "")
	wantStatus(t, rec, 200)
	var page struct {
		Items      []CorrectionProposal `json:"items"`
		NextCursor *string              `json:"next_cursor"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &page)
	if len(page.Items) != 1 || page.Items[0].Status != "REJECTED" || page.NextCursor == nil {
		t.Fatalf("first page: %s", rec.Body)
	}
	rec = call(h, "GET", list+"?limit=1&cursor="+*page.NextCursor, "", "")
	wantStatus(t, rec, 200)
	page.NextCursor = nil
	_ = json.Unmarshal(rec.Body.Bytes(), &page)
	if len(page.Items) != 1 || page.Items[0].Status != "PENDING" || page.NextCursor != nil {
		t.Fatalf("second page: %s", rec.Body)
	}
}

func TestCasePendingProposalBlocksSecondProposalAndDirectResolve(t *testing.T) {
	_, h := casesServer(t)
	propose(t, h, openSeedID, "ali")
	wantStatus(t, call(h, "POST", "/api/v1/exceptions/"+openSeedID+"/correction-proposals", "",
		`{"action_type":"LEDGER_REVERSAL","amount":{"amount":1,"currency":"IRR"},"reason":"x","operator_username":"reza"}`), 409)
	wantStatus(t, call(h, "PATCH", "/api/v1/exceptions/"+openSeedID+"/resolve", "",
		`{"action":"RESOLVED","notes":"bypass","operator_username":"ali"}`), 409)
}

func TestCaseProposalValidationAndNotFound(t *testing.T) {
	_, h := casesServer(t)
	path := "/api/v1/exceptions/" + openSeedID + "/correction-proposals"
	for _, body := range []string{
		`{`,
		`{"action_type":"NOPE","amount":{"amount":1,"currency":"IRR"},"reason":"x","operator_username":"a"}`,
		`{"action_type":"LEDGER_REVERSAL","reason":"x","operator_username":"a"}`,
		`{"action_type":"LEDGER_REVERSAL","amount":{"amount":1.5,"currency":"IRR"},"reason":"x","operator_username":"a"}`,
		`{"action_type":"LEDGER_REVERSAL","amount":{"amount":-1,"currency":"IRR"},"reason":"x","operator_username":"a"}`,
		`{"action_type":"LEDGER_REVERSAL","amount":{"amount":1,"currency":"IRR"},"reason":" ","operator_username":"a"}`,
		`{"action_type":"LEDGER_REVERSAL","amount":{"amount":1,"currency":"IRR"},"reason":"x"}`,
	} {
		wantStatus(t, call(h, "POST", path, "", body), 400)
	}
	missing := "99999999-9999-4999-8999-999999999999"
	wantStatus(t, call(h, "GET", "/api/v1/correction-proposals/"+missing, "", ""), 404)
	wantStatus(t, call(h, "GET", "/api/v1/exceptions/"+missing+"/correction-proposals", "", ""), 404)
	wantStatus(t, call(h, "POST", "/api/v1/correction-proposals/"+missing+"/approve", "", decision("a")), 404)
}

func TestCaseIdempotencyOnProposalAndResolve(t *testing.T) {
	srv, h := casesServer(t)
	path := "/api/v1/exceptions/" + openSeedID + "/correction-proposals"
	body := `{"action_type":"LEDGER_ADJUSTMENT","amount":{"amount":5,"currency":"IRR"},"reason":"x","operator_username":"ali"}`
	a, b := call(h, "POST", path, "k1", body), call(h, "POST", path, "k1", body)
	wantStatus(t, a, 201)
	wantStatus(t, b, 201)
	var pa, pb CorrectionProposal
	_ = json.Unmarshal(a.Body.Bytes(), &pa)
	_ = json.Unmarshal(b.Body.Bytes(), &pb)
	if pa.ID == "" || pa.ID != pb.ID {
		t.Fatalf("replay returned a different proposal: %s vs %s", a.Body, b.Body)
	}
	rec := call(h, "POST", path, "k1", strings.Replace(body, `"x"`, `"y"`, 1))
	wantStatus(t, rec, 409)
	if !strings.Contains(rec.Body.String(), "IDEMPOTENCY_KEY_REUSED") {
		t.Fatalf("body: %s", rec.Body)
	}
	var n int
	if err := srv.db.QueryRow(`SELECT count(*) FROM correction_proposals`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("proposals=%d err=%v", n, err)
	}

	resolve := "/api/v1/exceptions/" + reviewSeedID + "/resolve"
	rb := `{"action":"DISMISSED","notes":"timing","operator_username":"ali"}`
	wantStatus(t, call(h, "PATCH", resolve, "k2", rb), 200)
	wantStatus(t, call(h, "PATCH", resolve, "k2", rb), 200)
	wantStatus(t, call(h, "PATCH", resolve, "", rb), 409)
}

func TestConcurrentApproveAndReject_OnlyOneDecisionWins(t *testing.T) {
	srv, h := casesServer(t)
	p := propose(t, h, openSeedID, "ali")
	var wg sync.WaitGroup
	codes := make(chan int, 10)
	start := make(chan struct{})
	for i := 0; i < 10; i++ {
		verb := []string{"approve", "reject"}[i%2]
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			codes <- call(h, "POST", "/api/v1/correction-proposals/"+p.ID+"/"+verb, "", decision("sara")).Code
		}()
	}
	close(start)
	wg.Wait()
	close(codes)
	got := map[int]int{}
	for c := range codes {
		got[c]++
	}
	if got[200] != 1 || got[409] != 9 {
		t.Fatalf("status codes = %v, want one 200 and nine 409", got)
	}
	var status string
	var events int
	if err := srv.db.QueryRow(`SELECT status FROM correction_proposals WHERE id = $1`, p.ID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if err := srv.db.QueryRow(`SELECT count(*) FROM outbox WHERE routing_key = $1`, RoutingKeyCorrectionApproved).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if (status == "APPROVED") != (events == 1) {
		t.Fatalf("proposal is %s but %d approval events were enqueued", status, events)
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

func TestReconcileDuplicateEntryPointsAtTheLaterPosting(t *testing.T) {
	ref := "11111111-1111-4111-8111-111111111111"
	orig, dup := "aaaaaaaa-0000-4000-8000-000000000001", "aaaaaaaa-0000-4000-8000-000000000002"
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	// the duplicate is listed first on purpose: order of the list must not matter
	e := []JournalEntryDto{
		{ID: dup, EntryNumber: 2, ReferenceID: &ref, EntryType: "TRANSFER_INTERNAL", TotalAmount: 100, PostedAt: t0.Add(time.Second)},
		{ID: orig, EntryNumber: 1, ReferenceID: &ref, EntryType: "TRANSFER_INTERNAL", TotalAmount: 100, PostedAt: t0},
	}
	o := reconcileRecords(e, true, nil, true, &SettlementReportResponse{}, true)
	if o.DiscrepancyCount != 1 || o.Discrepancies[0].EntryID == nil || *o.Discrepancies[0].EntryID != dup {
		t.Fatalf("entry_id must be the duplicate posting %s, got %+v", dup, o.Discrepancies)
	}
}
