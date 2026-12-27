package httpapi

// Attack tests mapped from docs/threat-model.md (16 original + 1 mentor-review test = 17).
// Each test sends a hostile request and checks both the status code and that nothing changed.

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"example.com/softwarelab/starter/internal/auth"
	"example.com/softwarelab/starter/internal/clients"
	"example.com/softwarelab/starter/internal/config"
	"example.com/softwarelab/starter/internal/logging"
)

type attackEnv struct {
	srv                     *Server
	h                       http.Handler
	ali, sara, s2Key, s1Key string
}

func newAttackEnv(t *testing.T) attackEnv {
	t.Helper()
	db := isolatedDB(t)
	seedTestFixtures(t, db)
	e := attackEnv{ali: rand.Text(), sara: rand.Text(), s2Key: rand.Text(), s1Key: rand.Text()}
	cfg := config.Config{
		ServiceName:         "S6-RCN",
		ApprovalTTLMinutes:  30,
		Operators:           "ali:" + auth.HashToken(e.ali) + ",sara:" + auth.HashToken(e.sara),
		S2ApprovalsKeyHash:  auth.HashToken(e.s2Key),
		S1ExceptionsKeyHash: auth.HashToken(e.s1Key),
	}
	a, err := auth.NewAuthenticator(cfg)
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	e.srv = &Server{Cfg: cfg, DB: db, Auth: a}
	e.h = e.srv.Routes()
	return e
}

func (e attackEnv) send(method, path, token, body string, headers ...string) *httptest.ResponseRecorder {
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

func (e attackEnv) state(t *testing.T) string {
	t.Helper()
	var s string
	err := e.srv.DB.QueryRow(`SELECT concat_ws('|',
		(SELECT COALESCE(string_agg(id::text || status || version || COALESCE(resolved_by,''), ',' ORDER BY id), '') FROM exceptions),
		(SELECT COALESCE(string_agg(id::text || status || proposed_by || COALESCE(decided_by,''), ',' ORDER BY id), '') FROM correction_proposals),
		(SELECT COALESCE(string_agg(approval_id::text || status, ',' ORDER BY approval_id), '') FROM reversal_approvals),
		(SELECT count(*) FROM reconciliation_jobs),
		(SELECT count(*) FROM outbox))`).Scan(&s)
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	return s
}

const (
	proposalsPath = "/api/v1/exceptions/" + openSeedID + "/correction-proposals"
	resolvePath   = "/api/v1/exceptions/" + openSeedID + "/resolve"
	otherID       = "99999999-9999-4999-8999-999999999999"
)

func proposalBody(amount string) string {
	return `{"action_type":"LEDGER_ADJUSTMENT","amount":{"amount":` + amount + `,"currency":"IRR"},"reason":"fee"}`
}

var operatorRoutes = [][2]string{
	{"GET", "/api/v1/exceptions"},
	{"GET", "/api/v1/exceptions/" + openSeedID},
	{"PATCH", resolvePath},
	{"POST", "/api/v1/exceptions/" + openSeedID + "/review"},
	{"POST", proposalsPath},
	{"GET", proposalsPath},
	{"GET", "/api/v1/correction-proposals/" + otherID},
	{"POST", "/api/v1/correction-proposals/" + otherID + "/approve"},
	{"POST", "/api/v1/correction-proposals/" + otherID + "/reject"},
	{"POST", "/api/v1/approvals/" + otherID + "/revoke"},
	{"POST", "/api/v1/approvals/" + otherID + "/execute"},
	{"POST", "/api/v1/reconciliation-runs"},
	{"GET", "/api/v1/reconciliation-runs"},
	{"GET", "/api/v1/reconciliation-runs/" + otherID},
	{"POST", "/api/v1/reconciliations/jobs"},
	{"GET", "/api/v1/reconciliations/jobs"},
	{"GET", "/api/v1/reconciliations/jobs/" + otherID},
	{"GET", "/api/v1/ledger/trial-balance"},
}

var serviceRoutes = [][2]string{
	{"GET", "/api/v1/approvals/" + otherID},
	{"POST", "/api/v1/approvals/" + otherID + "/consume"},
}

func TestAttackNoOrUnknownCredentialIs401(t *testing.T) {
	e := newAttackEnv(t)
	before := e.state(t)
	routes := append(append([][2]string{}, operatorRoutes...), serviceRoutes...)
	routes = append(routes, [2]string{"GET", "/api/v1/accounts/" + otherID + "/exceptions"})
	for _, rt := range routes {
		for _, token := range []string{"", "not-a-key", e.ali + "x"} {
			rec := e.send(rt[0], rt[1], token, `{"action":"DISMISSED","notes":"x"}`)
			if rec.Code != 401 {
				t.Errorf("%s %s (token %d chars): got %d, want 401", rt[0], rt[1], len(token), rec.Code)
			}
		}
	}
	if after := e.state(t); after != before {
		t.Errorf("state changed:\n%s\n%s", before, after)
	}
}

func TestAttackForgedJWTIsRejected(t *testing.T) {
	e := newAttackEnv(t)
	enc := base64.RawURLEncoding.EncodeToString
	forged := enc([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + enc([]byte(`{"sub":"sara","role":"operator"}`)) + "."
	before := e.state(t)
	wantStatus(t, e.send("PATCH", resolvePath, forged, `{"action":"DISMISSED","notes":"x"}`), 401)
	if e.state(t) != before {
		t.Error("state changed")
	}
}

func TestAttackServiceKeyOnOperatorEndpointIs403(t *testing.T) {
	e := newAttackEnv(t)
	before := e.state(t)
	for _, key := range []string{e.s2Key, e.s1Key} {
		for _, rt := range operatorRoutes {
			rec := e.send(rt[0], rt[1], key, `{"action":"DISMISSED","notes":"x","operator_username":"ali"}`)
			if rec.Code != 403 {
				t.Errorf("%s %s with a service key: got %d, want 403", rt[0], rt[1], rec.Code)
			}
		}
	}
	if e.state(t) != before {
		t.Error("state changed")
	}
}

func approveReversal(t *testing.T, e attackEnv) string {
	t.Helper()
	s2 := newS2Fake(t, reversalAmt)
	e.srv.S2Client = clients.NewS2Client(clients.S2ClientConfig{BaseURL: s2.URL, Timeout: 2 * time.Second, Retry: clients.RetryPolicy{MaxAttempts: 1}})
	rec := e.send("POST", proposalsPath, e.ali,
		`{"action_type":"LEDGER_REVERSAL","amount":{"amount":25000000,"currency":"IRR"},"reason":"dup"}`)
	wantStatus(t, rec, 201)
	pid := jsonField(t, rec, "id")
	rec = e.send("POST", "/api/v1/correction-proposals/"+pid+"/approve", e.sara, `{"notes":"ok"}`)
	wantStatus(t, rec, 200)
	return jsonField(t, rec, "approval_id")
}

func TestAttackOnlyS2MayConsumeAnApproval(t *testing.T) {
	e := newAttackEnv(t)
	id := approveReversal(t, e)
	path := "/api/v1/approvals/" + id + "/consume"
	before := e.state(t)
	for _, token := range []string{e.s1Key, e.ali} {
		wantStatus(t, e.send("POST", path, token, consumeBody(openSeedID, reversalEntry, reversalAmt), "Idempotency-Key", "k"), 403)
		wantStatus(t, e.send("GET", "/api/v1/approvals/"+id, token, ""), 403)
	}
	if e.state(t) != before {
		t.Error("approval changed")
	}
}

func TestAttackBOLAConsumeApprovalForAnotherObject(t *testing.T) {
	e := newAttackEnv(t)
	path := "/api/v1/approvals/" + approveReversal(t, e) + "/consume"
	before := e.state(t)
	wantStatus(t, e.send("POST", path, e.s2Key, consumeBody(reviewSeedID, reversalEntry, reversalAmt), "Idempotency-Key", "k1"), 403)
	wantStatus(t, e.send("POST", path, e.s2Key, consumeBody(openSeedID, otherID, reversalAmt), "Idempotency-Key", "k2"), 403)
	if e.state(t) != before {
		t.Error("approval was consumed")
	}
}

func TestAttackSpoofedOperatorNameCannotSelfApprove(t *testing.T) {
	e := newAttackEnv(t)
	rec := e.send("POST", proposalsPath, e.ali, proposalBody("500000"))
	wantStatus(t, rec, 201)
	path := "/api/v1/correction-proposals/" + jsonField(t, rec, "id") + "/approve"
	before := e.state(t)
	wantStatus(t, e.send("POST", path, e.ali, `{"notes":"ok","operator_username":"sara"}`), 403)
	if e.state(t) != before {
		t.Error("proposal was approved by its own author")
	}
}

func TestAttackOperatorNameInBodyIsIgnored(t *testing.T) {
	e := newAttackEnv(t)
	wantStatus(t, e.send("PATCH", resolvePath, e.ali, `{"action":"DISMISSED","notes":"x","operator_username":"sara"}`), 200)
	var by string
	if err := e.srv.DB.QueryRow(`SELECT resolved_by FROM exceptions WHERE id = $1`, openSeedID).Scan(&by); err != nil || by != "ali" {
		t.Errorf("resolved_by = %q (%v), want ali", by, err)
	}
}

func TestAttackMassAssignmentOnProposalIsIgnored(t *testing.T) {
	e := newAttackEnv(t)
	rec := e.send("POST", proposalsPath, e.ali, `{"action_type":"LEDGER_ADJUSTMENT","amount":{"amount":500000,"currency":"IRR"},
		"reason":"x","status":"APPROVED","proposed_by":"sara","decided_by":"sara"}`)
	wantStatus(t, rec, 201)
	var status, by, decided string
	err := e.srv.DB.QueryRow(`SELECT status, proposed_by, COALESCE(decided_by,'') FROM correction_proposals`).Scan(&status, &by, &decided)
	if err != nil || status != "PENDING" || by != "ali" || decided != "" {
		t.Errorf("status=%q proposed_by=%q decided_by=%q err=%v", status, by, decided, err)
	}
}

func TestAttackInvalidAmountIs400(t *testing.T) {
	e := newAttackEnv(t)
	before := e.state(t)
	for _, amount := range []string{"-1000", "0", "10.5", `"1000"`, "9223372036854775808", "1e3", "null"} {
		if rec := e.send("POST", proposalsPath, e.ali, proposalBody(amount)); rec.Code != 400 {
			t.Errorf("amount %s: got %d, want 400 (%s)", amount, rec.Code, rec.Body)
		}
	}
	if e.state(t) != before {
		t.Error("a proposal was created")
	}
}

func TestAttackMalformedInputIs400(t *testing.T) {
	e := newAttackEnv(t)
	before := e.state(t)
	cases := [][3]string{
		{"POST", proposalsPath, proposalBody("500000") + `{"x":1}`},
		{"PATCH", resolvePath, `{"action":"DISMISSED","notes":"a\u0000b"}`},
		{"PATCH", resolvePath, `{"action":"DISMISSED","notes":"` + strings.Repeat("a", MaxTextLength+1) + `"}`},
		{"POST", "/api/v1/reconciliation-runs", `{"scope":"EVERYTHING"}`},
		{"GET", "/api/v1/exceptions?limit=100000", ""},
	}
	for _, c := range cases {
		if rec := e.send(c[0], c[1], e.ali, c[2]); rec.Code != 400 {
			t.Errorf("%s %s: got %d, want 400 (%.200s)", c[0], c[1], rec.Code, rec.Body)
		}
	}
	wantStatus(t, e.send("PATCH", resolvePath, e.ali, `{"action":"DISMISSED","notes":"x"}`,
		"Idempotency-Key", strings.Repeat("k", auth.MaxIdempotencyKeyLen+1)), 400)
	if e.state(t) != before {
		t.Error("state changed")
	}
}

func TestAttackOversizedBodyIs413(t *testing.T) {
	e := newAttackEnv(t)
	before := e.state(t)
	huge := `{"action":"DISMISSED","notes":"` + strings.Repeat("a", 10<<20) + `"}`
	for _, c := range [][2]string{{"PATCH", resolvePath}, {"POST", proposalsPath}, {"POST", "/api/v1/reconciliation-runs"}} {
		wantStatus(t, e.send(c[0], c[1], e.ali, huge), 413)
		req := httptest.NewRequest(c[0], c[1], io.MultiReader(strings.NewReader(huge)))
		req.ContentLength = -1
		req.Header.Set("Authorization", "Bearer "+e.ali)
		rec := httptest.NewRecorder()
		e.h.ServeHTTP(rec, req)
		wantStatus(t, rec, 413)
	}
	if e.state(t) != before {
		t.Error("state changed")
	}
}

func TestAttackErrorsDoNotEchoInput(t *testing.T) {
	e := newAttackEnv(t)
	const marker = "zzMARKERzz"
	for _, path := range []string{
		"/api/v1/exceptions/" + marker,
		"/api/v1/accounts/" + marker + "/exceptions",
		"/api/v1/exceptions?cursor=" + marker,
		"/api/v1/" + marker,
	} {
		rec := e.send("GET", path, e.ali, "")
		if rec.Code < 400 || strings.Contains(rec.Body.String(), marker) {
			t.Errorf("GET %s: %d %s", path, rec.Code, rec.Body)
		}
	}
}

func TestAttackReusedIdempotencyKeyByAnotherOperator(t *testing.T) {
	e := newAttackEnv(t)
	body := `{"action":"DISMISSED","notes":"x"}`
	wantStatus(t, e.send("PATCH", resolvePath, e.ali, body, "Idempotency-Key", "shared"), 200)
	wantStatus(t, e.send("PATCH", resolvePath, e.sara, body, "Idempotency-Key", "shared"), 409)
}

func TestAttackCORSFromUnknownOriginGetsNoHeader(t *testing.T) {
	e := newAttackEnv(t)
	for _, method := range []string{"GET", "OPTIONS"} {
		rec := e.send(method, "/health", "", "", "Origin", "https://evil.example")
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Errorf("%s: Access-Control-Allow-Origin = %q", method, got)
		}
	}
	if got := config.ParseOrigins("*, http://localhost:5173/"); len(got) != 1 || got[0] != "http://localhost:5173" {
		t.Errorf("ParseOrigins = %v", got)
	}
}

func TestAttackHostileCorrelationIDIsReplaced(t *testing.T) {
	e := newAttackEnv(t)
	rec := e.send("GET", "/health", "", "", "X-Correlation-ID", `<script>"x"`)
	if got := rec.Header().Get("X-Correlation-ID"); !logging.CorrelationIDPattern.MatchString(got) {
		t.Errorf("X-Correlation-ID = %q", got)
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" || rec.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Errorf("security headers missing: %v", rec.Header())
	}
}

func TestAttackUnconfiguredOrAmbiguousCredentialsFailClosed(t *testing.T) {
	h := (&Server{}).Routes()
	req := httptest.NewRequest("GET", "/api/v1/exceptions", nil)
	req.Header.Set("Authorization", "Bearer ")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	wantStatus(t, rec, 401)

	same := auth.HashToken("t")
	for name, cfg := range map[string]config.Config{
		"one token, two operators":  {Operators: "ali:" + same + ",sara:" + same},
		"same name twice":           {Operators: "ali:" + same + ",ALI:" + auth.HashToken("u")},
		"operator = service key":    {Operators: "ali:" + same, S2ApprovalsKeyHash: same},
		"raw token instead of hash": {Operators: "ali:raw-token"},
		"hash of empty token":       {Operators: "ali:" + auth.HashToken("")},
	} {
		if _, err := auth.NewAuthenticator(cfg); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestAttackReverseRefusalDoesNotLeakUpstream401(t *testing.T) {
	e := newAttackEnv(t)
	s2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_ = jsonOK(w, map[string]any{
				"id": r.PathValue("id"), "entry_type": "TRANSFER_INTERNAL",
				"total_amount": map[string]any{"amount": reversalAmt, "currency": "IRR"},
				"lines":        []map[string]any{{"line_no": 1, "account_id": "a", "direction": "DEBIT", "amount": reversalAmt}},
			})
			return
		}
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"title":"Unauthorized","status":401,"code":"UNAUTHORIZED","detail":"bad s2 token"}`))
	}))
	defer s2.Close()
	e.srv.S2Client = clients.NewS2Client(clients.S2ClientConfig{
		BaseURL: s2.URL, Timeout: 2 * time.Second, ReverseToken: "wrong", Retry: clients.RetryPolicy{MaxAttempts: 1},
	})
	rec := e.send("POST", proposalsPath, e.ali,
		`{"action_type":"LEDGER_REVERSAL","amount":{"amount":25000000,"currency":"IRR"},"reason":"dup"}`)
	wantStatus(t, rec, 201)
	pid := jsonField(t, rec, "id")
	rec = e.send("POST", "/api/v1/correction-proposals/"+pid+"/approve", e.sara, `{"notes":"ok"}`)
	wantStatus(t, rec, 200)
	appID := jsonField(t, rec, "approval_id")
	execRec := e.send("POST", "/api/v1/approvals/"+appID+"/execute", e.ali, "", "Idempotency-Key", "exec-401-test")
	if execRec.Code != http.StatusServiceUnavailable && execRec.Code != http.StatusBadGateway {
		t.Fatalf("upstream 401 on S2 reverse must map to 502/503, got %d: %s", execRec.Code, execRec.Body)
	}
}

func jsonOK(w http.ResponseWriter, v any) error {
	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(v)
}
