package httpapi

import (
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"example.com/softwarelab/starter/internal/auth"
	"example.com/softwarelab/starter/internal/clients"
	"example.com/softwarelab/starter/internal/config"
)

type secEnv struct {
	srv                *Server
	h                  http.Handler
	ali, sara, s2, s1  string
}

func newSecEnv(t *testing.T) *secEnv {
	t.Helper()
	db := isolatedDB(t)
	seedTestFixtures(t, db)
	e := &secEnv{ali: rand.Text(), sara: rand.Text(), s2: rand.Text(), s1: rand.Text()}
	cfg := config.Config{
		ServiceName:         "S6-RCN",
		Operators:           "ali:" + auth.HashToken(e.ali) + ",sara:" + auth.HashToken(e.sara),
		S2ApprovalsKeyHash:  auth.HashToken(e.s2),
		S1ExceptionsKeyHash: auth.HashToken(e.s1),
		ApprovalTTLMinutes:  30,
	}
	a, err := auth.NewAuthenticator(cfg)
	if err != nil {
		t.Fatal(err)
	}
	e.srv = &Server{Cfg: cfg, DB: db, Auth: a}
	e.h = e.srv.Routes()
	return e
}

func (e *secEnv) send(method, path, token, body string, headers ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

func TestAttackUnauthenticatedExecuteAndOperatorEndpointsAre401(t *testing.T) {
	e := newSecEnv(t)
	routes := [][2]string{
		{"GET", "/api/v1/exceptions"},
		{"GET", "/api/v1/exceptions/" + openSeedID},
		{"PATCH", "/api/v1/exceptions/" + openSeedID + "/resolve"},
		{"POST", "/api/v1/reconciliation-runs"},
		{"POST", "/api/v1/exceptions/" + openSeedID + "/correction-proposals"},
		{"POST", "/api/v1/approvals/0192a7e4-6b1d-7c3e-9a41-2f5d8e0b7c99/execute"},
		{"GET", "/api/v1/accounts/" + seedAccountID + "/exceptions"},
	}
	for _, rt := range routes {
		assertProblem(t, e.send(rt[0], rt[1], "", ""), 401, "UNAUTHORIZED")
		assertProblem(t, e.send(rt[0], rt[1], "wrong-token", ""), 401, "UNAUTHORIZED")
	}
}

func TestAttackServiceKeysCannotUseOperatorEndpoints(t *testing.T) {
	e := newSecEnv(t)
	assertProblem(t, e.send("GET", "/api/v1/exceptions", e.s1, ""), 403, "FORBIDDEN")
	assertProblem(t, e.send("GET", "/api/v1/exceptions", e.s2, ""), 403, "FORBIDDEN")
	assertProblem(t, e.send("POST", "/api/v1/approvals/0192a7e4-6b1d-7c3e-9a41-2f5d8e0b7c99/execute", e.s2, ""), 403, "FORBIDDEN")
	wantStatus(t, e.send("GET", "/api/v1/accounts/"+seedAccountID+"/exceptions", e.s1, ""), 200)
}

func TestAttackSpoofedOperatorNameCannotSelfApprove(t *testing.T) {
	e := newSecEnv(t)
	rec := e.send("POST", "/api/v1/exceptions/"+openSeedID+"/correction-proposals", e.ali,
		`{"action_type":"LEDGER_ADJUSTMENT","amount":{"amount":500000,"currency":"IRR"},"reason":"fee","operator_username":"ali"}`)
	wantStatus(t, rec, 201)
	pid := jsonField(t, rec, "id")
	if got := jsonField(t, rec, "proposed_by"); got != "ali" {
		t.Fatalf("proposed_by = %q, want ali", got)
	}
	// Ali pretends to be "sara" in the body -> still rejected with 403!
	assertProblem(t, e.send("POST", "/api/v1/correction-proposals/"+pid+"/approve", e.ali,
		`{"operator_username":"sara","notes":"spoofed"}`), 403, "FORBIDDEN")
}

func TestAttackOversizedBodyAndCORSAndCorrelationID(t *testing.T) {
	e := newSecEnv(t)
	big := strings.Repeat("a", auth.MaxBodyBytes+10)
	assertProblem(t, e.send("POST", "/api/v1/reconciliation-runs", e.ali, big), 413, "PAYLOAD_TOO_LARGE")

	rec := e.send("GET", "/api/v1/exceptions", e.ali, "", "Origin", "https://evil.example", "X-Correlation-ID", "bad\nid\n"+strings.Repeat("x", 80))
	wantStatus(t, rec, 200)
	if rec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("unknown Origin must not receive CORS header")
	}
	if len(rec.Header().Get("X-Correlation-ID")) > 64 {
		t.Fatalf("hostile correlation ID not replaced: %q", rec.Header().Get("X-Correlation-ID"))
	}
}

func TestAttackEmptyCredentialsFailClosed(t *testing.T) {
	a, err := auth.NewAuthenticator(config.Config{})
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{Cfg: config.Config{ServiceName: "S6-RCN"}, Auth: a}
	assertProblem(t, doReq(srv.Routes(), "GET", "/api/v1/exceptions", nil), 401, "UNAUTHORIZED")
}

func TestAttackReverseRefusalDoesNotLeakUpstream401(t *testing.T) {
	e := newSecEnv(t)
	s2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": reversalEntry, "total_amount": 500000,
				"lines": []map[string]any{{"line_no": 1, "direction": "DEBIT", "amount": 500000}},
			})
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer s2.Close()
	e.srv.S2Client = clients.NewS2Client(clients.S2ClientConfig{BaseURL: s2.URL, Timeout: 2 * time.Second, Retry: clients.RetryPolicy{MaxAttempts: 1}})
	rec := e.send("POST", "/api/v1/exceptions/"+openSeedID+"/correction-proposals", e.ali,
		`{"action_type":"LEDGER_REVERSAL","amount":{"amount":500000,"currency":"IRR"},"reason":"dup"}`)
	pid := jsonField(t, rec, "id")
	appRec := e.send("POST", "/api/v1/correction-proposals/"+pid+"/approve", e.sara, `{"notes":"ok"}`)
	appID := jsonField(t, appRec, "approval_id")
	assertProblem(t, e.send("POST", "/api/v1/approvals/"+appID+"/execute", e.ali, "", "Idempotency-Key", "k-rev"), 503, "SERVICE_UNAVAILABLE")
}
