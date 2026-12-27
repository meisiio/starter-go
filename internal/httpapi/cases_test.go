package httpapi

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"example.com/softwarelab/starter/internal/store"
)

func casesServer(t *testing.T) (*Server, http.Handler) {
	t.Helper()
	db := isolatedDB(t)
	seedTestFixtures(t, db)
	srv := newBaseServer(db)
	return srv, testAuth(srv, srv.Routes())
}

func propose(t *testing.T, h http.Handler, excID, by string) CorrectionProposal {
	t.Helper()
	amt := `500000`
	if excID == reviewSeedID {
		amt = `10000000`
	}
	rec := call(h, "POST", "/api/v1/exceptions/"+excID+"/correction-proposals", "",
		`{"action_type":"LEDGER_ADJUSTMENT","amount":{"amount":`+amt+`,"currency":"IRR"},"reason":"fee difference","operator_username":"`+by+`"}`)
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
	if d.Status != "UNDER_REVIEW" || d.Version != 2 || d.AccountID == nil || *d.AccountID == "" || d.ResolvedBy != nil {
		t.Fatalf("unexpected case: %+v", d)
	}
	wantStatus(t, call(h, "POST", path, "", `{"operator_username":"ali"}`), 409)
}

func TestCaseProposalApprovedBySecondOperator(t *testing.T) {
	srv, h := casesServer(t)
	p := propose(t, h, openSeedID, "ali")
	base := "/api/v1/correction-proposals/" + p.ID

	var status string
	if err := srv.DB.QueryRow(`SELECT status FROM exceptions WHERE id = $1`, openSeedID).Scan(&status); err != nil || status != "UNDER_REVIEW" {
		t.Fatalf("after proposing: status=%q err=%v", status, err)
	}
	wantStatus(t, call(h, "POST", base+"/approve", "", decision("ali")), 403)
	wantStatus(t, call(h, "POST", base+"/approve", "", decision("sara")), 200)

	// Per mentor Bug #4: approving a proposal keeps the case UNDER_REVIEW until the entry is posted.
	if err := srv.DB.QueryRow(`SELECT status FROM exceptions WHERE id = $1`, openSeedID).Scan(&status); err != nil || status != "UNDER_REVIEW" {
		t.Fatalf("after approval: status=%q err=%v, want UNDER_REVIEW", status, err)
	}
	var events int
	if err := srv.DB.QueryRow(`SELECT count(*) FROM outbox WHERE routing_key = $1`, store.RoutingKeyCorrectionApproved).Scan(&events); err != nil || events != 1 {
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
		`{"action_type":"LEDGER_REVERSAL","amount":{"amount":25000000,"currency":"IRR"},"reason":"x","operator_username":"reza"}`), 409)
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
		`{"action_type":"LEDGER_REVERSAL","amount":{"amount":25000000,"currency":"IRR"},"reason":" ","operator_username":"a"}`,
		`{"action_type":"LEDGER_ADJUSTMENT","amount":{"amount":999999999,"currency":"IRR"},"reason":"inflated","operator_username":"a"}`,
	} {
		wantStatus(t, call(h, "POST", path, "", body), 400)
	}
	missing := "99999999-9999-4999-8999-999999999999"
	wantStatus(t, call(h, "GET", "/api/v1/correction-proposals/"+missing, "", ""), 404)
	wantStatus(t, call(h, "GET", "/api/v1/exceptions/"+missing+"/correction-proposals", "", ""), 404)
	wantStatus(t, call(h, "POST", "/api/v1/correction-proposals/"+missing+"/approve", "", decision("a")), 404)
}

// Must-Fix #4: Reversal amount must equal the single full S2 entry amount, never the diff or duplicate sum.
func TestReversalAmountValidationStrict(t *testing.T) {
	srv, h := casesServer(t)

	// On AMOUNT_MISMATCH (expected=25M, actual=24.5M, diff=500k): 500k reversal must be rejected.
	assertProblem(t, call(h, "POST", "/api/v1/exceptions/"+openSeedID+"/correction-proposals", "",
		`{"action_type":"LEDGER_REVERSAL","amount":{"amount":500000,"currency":"IRR"},"reason":"wrong partial","operator_username":"ali"}`), 400, "VALIDATION_ERROR")

	// Exact single entry amount 25M is accepted.
	wantStatus(t, call(h, "POST", "/api/v1/exceptions/"+openSeedID+"/correction-proposals", "",
		`{"action_type":"LEDGER_REVERSAL","amount":{"amount":25000000,"currency":"IRR"},"reason":"full reversal","operator_username":"ali"}`), 201)

	// On DUPLICATE_ENTRY (two 100k postings -> expected=100k, actual=200k, diff=-100k):
	// 200k sum must be rejected; 100k single posting must be accepted.
	dupExcID := "e3333333-3333-3333-3333-333333333333"
	if _, err := srv.DB.Exec(`
		INSERT INTO exceptions (id, job_id, account_id, reference_id, entry_id, discrepancy_type,
		    expected_amount, actual_amount, difference_amount, currency, status, version)
		VALUES ($1, $2, $3, 'f3333333-3333-3333-3333-333333333333', '0192a7e4-6b1d-7c3e-9a41-2f5d8e0b7c33',
		    'DUPLICATE_ENTRY', 100000, 200000, -100000, 'IRR', 'OPEN', 1)
	`, dupExcID, seedJobID, seedAccountID); err != nil {
		t.Fatal(err)
	}
	assertProblem(t, call(h, "POST", "/api/v1/exceptions/"+dupExcID+"/correction-proposals", "",
		`{"action_type":"LEDGER_REVERSAL","amount":{"amount":200000,"currency":"IRR"},"reason":"sum rejected","operator_username":"ali"}`), 400, "VALIDATION_ERROR")
	wantStatus(t, call(h, "POST", "/api/v1/exceptions/"+dupExcID+"/correction-proposals", "",
		`{"action_type":"LEDGER_REVERSAL","amount":{"amount":100000,"currency":"IRR"},"reason":"single dup","operator_username":"ali"}`), 201)
}

func TestCaseIdempotencyOnProposalAndResolve(t *testing.T) {
	srv, h := casesServer(t)
	path := "/api/v1/exceptions/" + openSeedID + "/correction-proposals"
	body := `{"action_type":"LEDGER_ADJUSTMENT","amount":{"amount":500000,"currency":"IRR"},"reason":"x","operator_username":"ali"}`
	a, b := call(h, "POST", path, "k1", body), call(h, "POST", path, "k1", body)
	wantStatus(t, a, 201)
	wantStatus(t, b, 201)
	var pa, pb CorrectionProposal
	_ = json.Unmarshal(a.Body.Bytes(), &pa)
	_ = json.Unmarshal(b.Body.Bytes(), &pb)
	if pa.ID == "" || pa.ID != pb.ID {
		t.Fatalf("replay returned different proposal: %s vs %s", a.Body, b.Body)
	}
	rec := call(h, "POST", path, "k1", strings.Replace(body, `"x"`, `"y"`, 1))
	wantStatus(t, rec, 409)
	if !strings.Contains(rec.Body.String(), "IDEMPOTENCY_KEY_REUSED") {
		t.Fatalf("body: %s", rec.Body)
	}
	var n int
	if err := srv.DB.QueryRow(`SELECT count(*) FROM correction_proposals`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("proposals=%d err=%v", n, err)
	}
	resolve := "/api/v1/exceptions/" + reviewSeedID + "/resolve"
	rb := `{"action":"DISMISSED","notes":"timing","operator_username":"ali"}`
	wantStatus(t, call(h, "PATCH", resolve, "k2", rb), 200)
	wantStatus(t, call(h, "PATCH", resolve, "k2", rb), 200)
	wantStatus(t, call(h, "PATCH", resolve, "", rb), 409)
}

func TestReconciliationJobsListIsPaginated(t *testing.T) {
	srv, h := casesServer(t)
	if _, err := srv.DB.Exec(`INSERT INTO reconciliation_jobs (id, started_at)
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
	srv := &Server{}
	h := testAuth(srv, srv.Routes())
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
	srv := &Server{}
	h := testAuth(srv, srv.Routes())
	for _, p := range []string{"/docs/openapi.yaml", "/docs/swagger.yaml", "/docs/swagger.json"} {
		wantStatus(t, call(h, "GET", p, "", ""), 200)
	}
}
