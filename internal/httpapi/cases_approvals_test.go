package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"example.com/softwarelab/starter/internal/auth"
	"example.com/softwarelab/starter/internal/clients"
	"example.com/softwarelab/starter/internal/config"
	"example.com/softwarelab/starter/internal/store"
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
			"id": r.PathValue("id"), "entry_type": "TRANSFER_INTERNAL",
			"total_amount": map[string]any{"amount": f.debit, "currency": "IRR"},
			"lines": []map[string]any{
				{"line_no": 1, "account_id": "a", "direction": "DEBIT", "amount": half},
				{"line_no": 2, "account_id": "b", "direction": "DEBIT", "amount": f.debit - half},
				{"line_no": 3, "account_id": "c", "direction": "CREDIT", "amount": f.debit},
			},
		})
	})
	mux.HandleFunc("POST /api/v1/journal-entries/{id}/reverse", func(w http.ResponseWriter, r *http.Request) {
		f.reverses.Add(1)
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(r.Body)
		f.lastRev.Lock()
		f.lastRev.key, f.lastRev.auth, f.lastRev.body = r.Header.Get("Idempotency-Key"), r.Header.Get("Authorization"), buf.String()
		f.lastRev.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"reversal_entry_id":"rev-entry-1"}`))
	})
	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Close)
	return f
}

func approvalsServer(t *testing.T, s2 *s2Fake) (*Server, http.Handler) {
	t.Helper()
	db := isolatedDB(t)
	seedTestFixtures(t, db)
	srv := &Server{
		Cfg: config.Config{
			ServiceName:        "S6-RCN",
			S2ApprovalsKeyHash: auth.HashToken(s2TestToken),
			S2ReverseToken:     "reverse-token",
			ApprovalTTLMinutes: 30,
		},
		DB: db,
	}
	if s2 != nil {
		srv.S2Client = clients.NewS2Client(clients.S2ClientConfig{
			BaseURL: s2.URL, Timeout: 2 * time.Second, ReverseToken: "reverse-token",
			Retry: clients.RetryPolicy{MaxAttempts: 1},
		})
	}
	return srv, testAuth(srv, srv.Routes())
}

func s2Authed(h http.Handler, method, path, key, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+s2TestToken)
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func decision(by string) string { return `{"operator_username":"` + by + `","notes":"checked"}` }

func consumeBody(caseID, entry string, amount int64) string {
	b, _ := json.Marshal(map[string]any{"case_id": caseID, "entry_id": entry, "amount": amount, "currency": "IRR"})
	return string(b)
}

func issueApproval(t *testing.T, h http.Handler) (string, string) {
	t.Helper()
	rec := call(h, "POST", "/api/v1/exceptions/"+openSeedID+"/correction-proposals", "",
		`{"action_type":"LEDGER_REVERSAL","amount":{"amount":500000,"currency":"IRR"},"reason":"duplicate posting","operator_username":"ali"}`)
	wantStatus(t, rec, 201)
	var p CorrectionProposal
	_ = json.Unmarshal(rec.Body.Bytes(), &p)
	rec = call(h, "POST", "/api/v1/correction-proposals/"+p.ID+"/approve", "", decision("sara"))
	wantStatus(t, rec, 200)
	_ = json.Unmarshal(rec.Body.Bytes(), &p)
	if p.ApprovalID == nil {
		t.Fatalf("missing approval_id: %s", rec.Body)
	}
	return *p.ApprovalID, openSeedID
}

// Bug 4: Reject mismatched proposal amount AND keep case UNDER_REVIEW until entry is posted.
func TestProposalAmountValidationAndCaseStaysUnderReview(t *testing.T) {
	srv, h := approvalsServer(t, newS2Fake(t, reversalAmt))

	// Inflated amount 999,999,999 for 500,000 IRR discrepancy must be rejected with 400.
	bad := call(h, "POST", "/api/v1/exceptions/"+openSeedID+"/correction-proposals", "",
		`{"action_type":"LEDGER_ADJUSTMENT","amount":{"amount":999999999,"currency":"IRR"},"reason":"inflated","operator_username":"ali"}`)
	assertProblem(t, bad, 400, "VALIDATION_ERROR")

	// Exact discrepancy amount 500,000 IRR is accepted.
	good := call(h, "POST", "/api/v1/exceptions/"+openSeedID+"/correction-proposals", "",
		`{"action_type":"LEDGER_ADJUSTMENT","amount":{"amount":500000,"currency":"IRR"},"reason":"fee diff","operator_username":"ali"}`)
	wantStatus(t, good, 201)
	var p CorrectionProposal
	_ = json.Unmarshal(good.Body.Bytes(), &p)

	// Self-approval blocked.
	wantStatus(t, call(h, "POST", "/api/v1/correction-proposals/"+p.ID+"/approve", "", decision("ali")), 403)
	// Second operator approves -> event published, case STILL UNDER_REVIEW (not prematurely RESOLVED!).
	wantStatus(t, call(h, "POST", "/api/v1/correction-proposals/"+p.ID+"/approve", "", decision("sara")), 200)

	var status string
	_ = srv.DB.QueryRow(`SELECT status FROM exceptions WHERE id = $1`, openSeedID).Scan(&status)
	if status != "UNDER_REVIEW" {
		t.Fatalf("approving proposal must keep case UNDER_REVIEW until posted, got %q", status)
	}
	var events int
	_ = srv.DB.QueryRow(`SELECT count(*) FROM outbox WHERE routing_key = $1`, store.RoutingKeyCorrectionApproved).Scan(&events)
	if events != 1 {
		t.Fatalf("expected 1 CorrectionApproved outbox event, got %d", events)
	}
}

func TestExecuteReversalClosesExceptionOnlyAfterS2Success(t *testing.T) {
	s2 := newS2Fake(t, reversalAmt)
	srv, h := approvalsServer(t, s2)
	id, caseID := issueApproval(t, h)
	path := "/api/v1/approvals/" + id + "/execute"

	wantStatus(t, call(h, "POST", path, "", ""), 400)
	rec := call(h, "POST", path, "op-exec-1", "")
	wantStatus(t, rec, 201)

	var status, resolvedBy, notes string
	if err := srv.DB.QueryRow(`SELECT status, resolved_by, resolution_notes FROM exceptions WHERE id = $1`, caseID).
		Scan(&status, &resolvedBy, &notes); err != nil {
		t.Fatal(err)
	}
	if status != "RESOLVED" || resolvedBy != "ali" || !strings.Contains(notes, "rev-entry-1") {
		t.Fatalf("expected RESOLVED after S2 201, got status=%s by=%s notes=%s", status, resolvedBy, notes)
	}
}

func TestConsumeApprovalReplayAndEntrySingleReversal(t *testing.T) {
	srv, h := approvalsServer(t, newS2Fake(t, reversalAmt))
	id, caseID := issueApproval(t, h)
	path, body := "/api/v1/approvals/"+id+"/consume", consumeBody(caseID, reversalEntry, reversalAmt)

	// Mismatched amount before consumption must return 403 and not consume.
	wantStatus(t, s2Authed(h, "POST", path, "k-bad", consumeBody(caseID, reversalEntry, reversalAmt+1)), 403)

	first := s2Authed(h, "POST", path, "k-1", body)
	wantStatus(t, first, 200)
	replay := s2Authed(h, "POST", path, "k-1", body)
	wantStatus(t, replay, 200)
	if !sameJSON(first.Body.Bytes(), replay.Body.Bytes()) {
		t.Fatalf("replay mismatch:\n%s\n%s", first.Body, replay.Body)
	}
	assertProblem(t, s2Authed(h, "POST", path, "k-1", consumeBody(caseID, reversalEntry, 1)), 409, "IDEMPOTENCY_KEY_REUSED")
	assertProblem(t, s2Authed(h, "POST", path, "k-2", body), 409, "CONFLICT")

	// Replay survives idempotency_keys cleanup.
	_, _ = srv.DB.Exec(`DELETE FROM idempotency_keys`)
	wantStatus(t, s2Authed(h, "POST", path, "k-1", body), 200)
}
