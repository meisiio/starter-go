package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testToken = "consume-token"
	// seed exception e111... has entry_id 0192a7e4-...-7c11 (see initDB seed data)
	reversalEntry = "0192a7e4-6b1d-7c3e-9a41-2f5d8e0b7c11"
	reversalAmt   = 500000
)

type s2Fake struct {
	*httptest.Server
	debit    int64
	notFound bool
	down     bool
	reverses atomic.Int32
	lastRev  struct {
		sync.Mutex
		key, auth, body string
	}
}

func newS2Fake(t *testing.T, debit int64) *s2Fake {
	f := &s2Fake{debit: debit}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/journal-entries/{id}", func(w http.ResponseWriter, r *http.Request) {
		if f.down {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if f.notFound {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"title":"Resource not found","status":404,"code":"NOT_FOUND"}`))
			return
		}
		half := f.debit / 2
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": r.PathValue("id"), "entry_type": "TRANSFER_INTERNAL", "total_amount": f.debit,
			"lines": []map[string]any{
				{"line_no": 1, "account_id": "a", "direction": "DEBIT", "amount": half},
				{"line_no": 2, "account_id": "b", "direction": "DEBIT", "amount": f.debit - half},
				{"line_no": 3, "account_id": "c", "direction": "CREDIT", "amount": f.debit},
			},
		})
	})
	mux.HandleFunc("POST /api/v1/journal-entries/{id}/reverse", func(w http.ResponseWriter, r *http.Request) {
		f.reverses.Add(1)
		b := new(bytes.Buffer)
		_, _ = b.ReadFrom(r.Body)
		f.lastRev.Lock()
		f.lastRev.key, f.lastRev.auth, f.lastRev.body = r.Header.Get("Idempotency-Key"), r.Header.Get("Authorization"), b.String()
		f.lastRev.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"reversal_entry_id":"x"}`))
	})
	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Close)
	return f
}

func approvalsServer(t *testing.T, s2 *s2Fake) (*Server, http.Handler) {
	t.Helper()
	srv := &Server{cfg: Config{ServiceName: "S6-RCN", S2ApprovalsKeyHash: hashToken(testToken), S2ReverseToken: "reverse-token", ApprovalTTLMinutes: 30},
		db: lab5IsolatedDB(t)}
	if s2 != nil {
		srv.s2Client = NewS2Client(S2ClientConfig{BaseURL: s2.URL, Timeout: 2 * time.Second, ReverseToken: "reverse-token",
			Retry: RetryPolicy{MaxAttempts: 1}})
	}
	if err := srv.initDB(); err != nil {
		t.Fatalf("initDB: %v", err)
	}
	return srv, testAuth(srv, srv.routes())
}

func authed(h http.Handler, method, path, key, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testToken)
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// issueApproval proposes and approves a reversal of reversalEntry for the OPEN seed exception.
func issueApproval(t *testing.T, h http.Handler) (approvalID string, exceptionID string) {
	t.Helper()
	rec := call(h, "POST", "/api/v1/exceptions/"+openSeedID+"/correction-proposals", "",
		`{"action_type":"LEDGER_REVERSAL","amount":{"amount":500000,"currency":"IRR"},"reason":"duplicate posting","operator_username":"ali"}`)
	wantStatus(t, rec, 201)
	var p CorrectionProposal
	_ = json.Unmarshal(rec.Body.Bytes(), &p)
	if p.EntryID == nil || *p.EntryID != reversalEntry {
		t.Fatalf("entry_id must default from the exception, got %+v", p.EntryID)
	}
	rec = call(h, "POST", "/api/v1/correction-proposals/"+p.ID+"/approve", "", decision("sara"))
	wantStatus(t, rec, 200)
	_ = json.Unmarshal(rec.Body.Bytes(), &p)
	if p.ApprovalID == nil {
		t.Fatalf("approval_id missing: %s", rec.Body)
	}
	return *p.ApprovalID, openSeedID
}

func consumeBody(caseID, entry string, amount int64) string {
	b, _ := json.Marshal(map[string]any{"case_id": caseID, "entry_id": entry, "amount": amount, "currency": "IRR"})
	return string(b)
}

func decodeProblemCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var p ProblemDetails
	_ = json.Unmarshal(rec.Body.Bytes(), &p)
	return p.Code
}

func TestApprovalIssuedOnlyWhenLedgerAmountMatches(t *testing.T) {
	// amount is the debit total over several lines (2 DEBIT lines here), not total_amount of one line
	s2 := newS2Fake(t, reversalAmt)
	srv, h := approvalsServer(t, s2)
	id, caseID := issueApproval(t, h)

	var status, exc string
	if err := srv.db.QueryRow(`SELECT status FROM reversal_approvals WHERE approval_id = $1`, id).Scan(&status); err != nil || status != "APPROVED" {
		t.Fatalf("approval row: %q %v", status, err)
	}
	if err := srv.db.QueryRow(`SELECT status FROM exceptions WHERE id = $1`, caseID).Scan(&exc); err != nil || exc != "UNDER_REVIEW" {
		t.Fatalf("a reversal approval must keep the case UNDER_REVIEW until S2 acts, got %q", exc)
	}
	var evt int
	_ = srv.db.QueryRow(`SELECT count(*) FROM outbox WHERE routing_key = $1 AND payload->'data'->>'approval_id' = $2`, RoutingKeyCorrectionApproved, id).Scan(&evt)
	if evt != 1 {
		t.Fatalf("CorrectionApproved event with approval_id: %d", evt)
	}
}

func TestApprovalRefusedWhenLedgerDisagreesOrIsUnavailable(t *testing.T) {
	for name, c := range map[string]struct {
		setup func(*s2Fake)
		want  int
	}{
		"amount differs": {func(f *s2Fake) { f.debit = 999 }, 409},
		"entry missing":  {func(f *s2Fake) { f.notFound = true }, 409},
		"S2 down":        {func(f *s2Fake) { f.down = true }, 503},
	} {
		t.Run(name, func(t *testing.T) {
			s2 := newS2Fake(t, reversalAmt)
			c.setup(s2)
			srv, h := approvalsServer(t, s2)
			rec := call(h, "POST", "/api/v1/exceptions/"+openSeedID+"/correction-proposals", "",
				`{"action_type":"LEDGER_REVERSAL","amount":{"amount":500000,"currency":"IRR"},"reason":"x","operator_username":"ali"}`)
			var p CorrectionProposal
			_ = json.Unmarshal(rec.Body.Bytes(), &p)
			wantStatus(t, call(h, "POST", "/api/v1/correction-proposals/"+p.ID+"/approve", "", decision("sara")), c.want)
			var n int
			var st string
			_ = srv.db.QueryRow(`SELECT count(*) FROM reversal_approvals`).Scan(&n)
			_ = srv.db.QueryRow(`SELECT status FROM correction_proposals WHERE id = $1`, p.ID).Scan(&st)
			if n != 0 || st != "PENDING" {
				t.Fatalf("no approval may exist and the proposal stays PENDING: approvals=%d proposal=%s", n, st)
			}
		})
	}
}

func TestReversalProposalRequiresAnEntry(t *testing.T) {
	_, h := approvalsServer(t, nil)
	// the second seed exception has an entry too; make one without by passing an invalid id
	wantStatus(t, call(h, "POST", "/api/v1/exceptions/"+openSeedID+"/correction-proposals", "",
		`{"action_type":"LEDGER_REVERSAL","entry_id":"nope","amount":{"amount":1,"currency":"IRR"},"reason":"x","operator_username":"ali"}`), 400)
}

func TestConsumeApprovalSuccessAndReplay(t *testing.T) {
	_, h := approvalsServer(t, newS2Fake(t, reversalAmt))
	id, caseID := issueApproval(t, h)
	path := "/api/v1/approvals/" + id + "/consume"
	body := consumeBody(caseID, reversalEntry, reversalAmt)

	first := authed(h, "POST", path, "k-1", body)
	wantStatus(t, first, 200)
	var resp ConsumeApprovalResponse
	_ = json.Unmarshal(first.Body.Bytes(), &resp)
	if resp.Status != "CONSUMED" || resp.ApprovedBy != "sara" || resp.ApprovedAt.IsZero() || resp.ApprovalID != id ||
		resp.CaseID != caseID || resp.EntryID != reversalEntry || resp.Amount != reversalAmt || resp.Currency != "IRR" {
		t.Fatalf("unexpected consume response: %s", first.Body)
	}

	// same key + same body (answer lost): identical answer, still a single consumption
	replay := authed(h, "POST", path, "k-1", body)
	wantStatus(t, replay, 200)
	if !sameJSON(replay.Body.Bytes(), first.Body.Bytes()) {
		t.Fatalf("replay differs:\n%s\n%s", first.Body, replay.Body)
	}
	// same key + other body
	rec := authed(h, "POST", path, "k-1", consumeBody(caseID, reversalEntry, 1))
	wantStatus(t, rec, 409)
	if c := decodeProblemCode(t, rec); c != "IDEMPOTENCY_KEY_REUSED" {
		t.Fatalf("code = %s", c)
	}
	// other key on a consumed approval
	rec = authed(h, "POST", path, "k-2", body)
	wantStatus(t, rec, 409)
	if c := decodeProblemCode(t, rec); c != "CONFLICT" {
		t.Fatalf("code = %s", c)
	}
	// GET shows the final state
	rec = authed(h, "GET", "/api/v1/approvals/"+id, "", "")
	wantStatus(t, rec, 200)
	if !strings.Contains(rec.Body.String(), `"status":"CONSUMED"`) {
		t.Fatalf("GET: %s", rec.Body)
	}
}

func TestConsumeReplayWorksAfterIdempotencyKeysAreCleanedUp(t *testing.T) {
	srv, h := approvalsServer(t, newS2Fake(t, reversalAmt))
	id, caseID := issueApproval(t, h)
	path, body := "/api/v1/approvals/"+id+"/consume", consumeBody(caseID, reversalEntry, reversalAmt)
	first := authed(h, "POST", path, "k-old", body)
	wantStatus(t, first, 200)
	if _, err := srv.db.Exec(`DELETE FROM idempotency_keys`); err != nil { // what the 24h cleanup does
		t.Fatal(err)
	}
	replay := authed(h, "POST", path, "k-old", body)
	wantStatus(t, replay, 200)
	if !sameJSON(replay.Body.Bytes(), first.Body.Bytes()) {
		t.Fatalf("replay differs after cleanup:\n%s\n%s", first.Body, replay.Body)
	}
}

func TestConsumeRejections(t *testing.T) {
	srv, h := approvalsServer(t, newS2Fake(t, reversalAmt))
	id, caseID := issueApproval(t, h)
	path := "/api/v1/approvals/" + id + "/consume"
	good := consumeBody(caseID, reversalEntry, reversalAmt)
	other := "99999999-9999-4999-8999-999999999999"

	// authentication
	req := httptest.NewRequest("POST", path, strings.NewReader(good))
	req.Header.Set("Idempotency-Key", "k")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	wantStatus(t, rec, 401)
	req.Header.Set("Authorization", "Bearer wrong")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	wantStatus(t, rec, 401)
	wantStatus(t, call(h, "GET", "/api/v1/approvals/"+id, "", ""), 401)

	wantStatus(t, authed(h, "POST", path, "", good), 400)                                   // no key
	wantStatus(t, authed(h, "POST", path, "k", `{"case_id":"x"}`), 400)                     // bad body
	wantStatus(t, authed(h, "POST", "/api/v1/approvals/"+other+"/consume", "k", good), 404) // unknown
	wantStatus(t, authed(h, "POST", path, "k", consumeBody(other, reversalEntry, reversalAmt)), 403)
	wantStatus(t, authed(h, "POST", path, "k", consumeBody(caseID, other, reversalAmt)), 403)
	wantStatus(t, authed(h, "POST", path, "k", consumeBody(caseID, reversalEntry, reversalAmt+1)), 403)
	wantStatus(t, authed(h, "POST", path, "k", strings.Replace(good, "IRR", "USD", 1)), 403)

	var st string
	_ = srv.db.QueryRow(`SELECT status FROM reversal_approvals WHERE approval_id = $1`, id).Scan(&st)
	if st != "APPROVED" {
		t.Fatalf("rejected attempts must not consume: %s", st)
	}

	// revoked
	wantStatus(t, call(h, "POST", "/api/v1/approvals/"+id+"/revoke", "", `{"operator_username":"sara","notes":"wrong entry"}`), 200)
	wantStatus(t, authed(h, "POST", path, "k", good), 409)
	wantStatus(t, call(h, "POST", "/api/v1/approvals/"+id+"/revoke", "", `{"operator_username":"sara","notes":"again"}`), 409)
	rec = authed(h, "GET", "/api/v1/approvals/"+id, "", "")
	if !strings.Contains(rec.Body.String(), `"status":"REVOKED"`) {
		t.Fatalf("GET: %s", rec.Body)
	}
}

func TestConsumeExpiredApproval(t *testing.T) {
	srv, h := approvalsServer(t, newS2Fake(t, reversalAmt))
	id, caseID := issueApproval(t, h)
	if _, err := srv.db.Exec(`UPDATE reversal_approvals SET expires_at = NOW() - INTERVAL '1 second' WHERE approval_id = $1`, id); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, authed(h, "POST", "/api/v1/approvals/"+id+"/consume", "k", consumeBody(caseID, reversalEntry, reversalAmt)), 409)
	rec := authed(h, "GET", "/api/v1/approvals/"+id, "", "")
	if !strings.Contains(rec.Body.String(), `"status":"EXPIRED"`) {
		t.Fatalf("GET: %s", rec.Body)
	}
}

func TestConcurrentConsume_ExactlyOneWins(t *testing.T) {
	srv, h := approvalsServer(t, newS2Fake(t, reversalAmt))
	id, caseID := issueApproval(t, h)
	path, body := "/api/v1/approvals/"+id+"/consume", consumeBody(caseID, reversalEntry, reversalAmt)
	var wg sync.WaitGroup
	start := make(chan struct{})
	codes := make(chan int, 12)
	for i := 0; i < 12; i++ {
		key := "race-" + string(rune('a'+i)) // 12 different operations racing for one approval
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			codes <- authed(h, "POST", path, key, body).Code
		}()
	}
	close(start)
	wg.Wait()
	close(codes)
	got := map[int]int{}
	for c := range codes {
		got[c]++
	}
	if got[200] != 1 || got[409] != 11 {
		t.Fatalf("status codes = %v, want one 200 and eleven 409", got)
	}
	var n int
	_ = srv.db.QueryRow(`SELECT count(*) FROM reversal_approvals WHERE status = 'CONSUMED'`).Scan(&n)
	if n != 1 {
		t.Fatalf("consumed rows = %d", n)
	}
}

func TestConcurrentConsume_SameKeyIsOneEffect(t *testing.T) {
	_, h := approvalsServer(t, newS2Fake(t, reversalAmt))
	id, caseID := issueApproval(t, h)
	path, body := "/api/v1/approvals/"+id+"/consume", consumeBody(caseID, reversalEntry, reversalAmt)
	var wg sync.WaitGroup
	codes := make(chan int, 10)
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); codes <- authed(h, "POST", path, "same", body).Code }()
	}
	wg.Wait()
	close(codes)
	for c := range codes {
		if c != 200 && c != 409 { // 409 = "request in progress" for a racing duplicate; never a 5xx
			t.Fatalf("unexpected status %d", c)
		}
	}
	wantStatus(t, authed(h, "POST", path, "same", body), 200)
}

func TestEntryCanOnlyBeReversedOnceThroughS6(t *testing.T) {
	srv, h := approvalsServer(t, newS2Fake(t, reversalAmt))
	id1, caseID := issueApproval(t, h)
	wantStatus(t, authed(h, "POST", "/api/v1/approvals/"+id1+"/consume", "k1", consumeBody(caseID, reversalEntry, reversalAmt)), 200)
	// a second approval for the same entry (e.g. issued before the first was consumed)
	if _, err := srv.db.Exec(`UPDATE exceptions SET status = 'OPEN' WHERE id = $1`, caseID); err != nil {
		t.Fatal(err)
	}
	id2, _ := issueApproval(t, h)
	wantStatus(t, authed(h, "POST", "/api/v1/approvals/"+id2+"/consume", "k2", consumeBody(caseID, reversalEntry, reversalAmt)), 409)
}

func TestDirectResolveBlockedWhileApprovalOutstanding(t *testing.T) {
	_, h := approvalsServer(t, newS2Fake(t, reversalAmt))
	id, caseID := issueApproval(t, h)
	resolve := "/api/v1/exceptions/" + caseID + "/resolve"
	rb := `{"action":"DISMISSED","notes":"skip","operator_username":"ali"}`
	wantStatus(t, call(h, "PATCH", resolve, "", rb), 409)
	// once consumed the operator can close the case
	wantStatus(t, authed(h, "POST", "/api/v1/approvals/"+id+"/consume", "k", consumeBody(caseID, reversalEntry, reversalAmt)), 200)
	wantStatus(t, call(h, "PATCH", resolve, "", `{"action":"RESOLVED","notes":"reversal posted by S2","operator_username":"ali"}`), 200)
}

func TestExecuteCallsS2WithKeyTokenAndApprovalReferences(t *testing.T) {
	s2 := newS2Fake(t, reversalAmt)
	_, h := approvalsServer(t, s2)
	id, caseID := issueApproval(t, h)
	path := "/api/v1/approvals/" + id + "/execute"

	wantStatus(t, call(h, "POST", path, "", ""), 400) // key required
	rec := call(h, "POST", path, "op-1", "")
	wantStatus(t, rec, 201)
	s2.lastRev.Lock()
	key, auth, body := s2.lastRev.key, s2.lastRev.auth, s2.lastRev.body
	s2.lastRev.Unlock()
	var sent ReverseRequest
	_ = json.Unmarshal([]byte(body), &sent)
	if key != "op-1" || auth != "Bearer reverse-token" || sent.CaseID != caseID || sent.ApprovalID != id || sent.Reason != "duplicate posting" ||
		sent.EntryID != reversalEntry || sent.Amount.Amount != reversalAmt || sent.Amount.Currency != "IRR" {
		t.Fatalf("S2 received key=%q auth=%q body=%s", key, auth, body)
	}

	wantStatus(t, call(h, "POST", "/api/v1/approvals/"+id+"/revoke", "", `{"operator_username":"sara","notes":"no"}`), 200)
	wantStatus(t, call(h, "POST", path, "op-2", ""), 409)
	if s2.reverses.Load() != 1 {
		t.Fatalf("S2 reverse calls = %d, want 1", s2.reverses.Load())
	}
}

func TestExecuteReportsUnavailableS2AsProblemDetails(t *testing.T) {
	s2 := newS2Fake(t, reversalAmt)
	_, h := approvalsServer(t, s2)
	id, _ := issueApproval(t, h)
	s2.Close()
	rec := call(h, "POST", "/api/v1/approvals/"+id+"/execute", "op-1", "")
	wantStatus(t, rec, 503)
}

// sameJSON compares documents ignoring whitespace (PostgreSQL jsonb re-formats stored bodies).
func sameJSON(a, b []byte) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}
