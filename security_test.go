package main

// Attack tests of session 12 (docs/threat-model.md). Each one sends a hostile request and
// checks both the status code and that nothing changed. Keys are generated at run time.

import (
	"crypto/rand"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type attackEnv struct {
	srv                     *Server
	h                       http.Handler
	ali, sara, s2Key, s1Key string
}

func newAttackEnv(t *testing.T) attackEnv {
	t.Helper()
	e := attackEnv{ali: rand.Text(), sara: rand.Text(), s2Key: rand.Text(), s1Key: rand.Text()}
	e.srv = &Server{db: lab5IsolatedDB(t), cfg: Config{
		ServiceName:         "S6-RCN",
		ApprovalTTLMinutes:  30,
		Operators:           "ali:" + hashToken(e.ali) + ",sara:" + hashToken(e.sara),
		S2ApprovalsKeyHash:  hashToken(e.s2Key),
		S1ExceptionsKeyHash: hashToken(e.s1Key),
	}}
	if err := e.srv.initDB(); err != nil {
		t.Fatalf("initDB: %v", err)
	}
	e.h = e.srv.routes()
	return e
}

// send performs a request with the given token ("" = no Authorization header).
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

// state is a fingerprint of everything an attacker could want to change.
func (e attackEnv) state(t *testing.T) string {
	t.Helper()
	var s string
	err := e.srv.db.QueryRow(`SELECT concat_ws('|',
		(SELECT string_agg(id::text || status || version || COALESCE(resolved_by,''), ',' ORDER BY id) FROM exceptions),
		(SELECT string_agg(id::text || status || proposed_by || COALESCE(decided_by,''), ',' ORDER BY id) FROM correction_proposals),
		(SELECT string_agg(approval_id::text || status, ',' ORDER BY approval_id) FROM reversal_approvals),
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

// S6 takes no customer token: a forged "alg":"none" JWT naming an operator is nothing.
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

func TestAttackServiceKeyOnOperatorEndpointIs403(t *testing.T) { // BFLA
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

// approveReversal: ali proposes, sara approves (no S2 client, so no ledger check).
func approveReversal(t *testing.T, e attackEnv) string {
	t.Helper()
	s2 := newS2Fake(t, reversalAmt)
	e.srv.s2Client = NewS2Client(S2ClientConfig{BaseURL: s2.URL, Timeout: 2 * time.Second, Retry: RetryPolicy{MaxAttempts: 1}})
	rec := e.send("POST", proposalsPath, e.ali,
		`{"action_type":"LEDGER_REVERSAL","amount":{"amount":500000,"currency":"IRR"},"reason":"dup"}`)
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

// BOLA: a valid S2 key, but the approval is used for another case or ledger entry.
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

// The two-person rule: ali proposes and approves, claiming in the body to be sara.
func TestAttackSpoofedOperatorNameCannotSelfApprove(t *testing.T) {
	e := newAttackEnv(t)
	rec := e.send("POST", proposalsPath, e.ali, proposalBody("5"))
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
	if err := e.srv.db.QueryRow(`SELECT resolved_by FROM exceptions WHERE id = $1`, openSeedID).Scan(&by); err != nil || by != "ali" {
		t.Errorf("resolved_by = %q (%v), want ali", by, err)
	}
}

func TestAttackMassAssignmentOnProposalIsIgnored(t *testing.T) {
	e := newAttackEnv(t)
	rec := e.send("POST", proposalsPath, e.ali, `{"action_type":"LEDGER_ADJUSTMENT","amount":{"amount":5,"currency":"IRR"},
		"reason":"x","status":"APPROVED","proposed_by":"sara","decided_by":"sara"}`)
	wantStatus(t, rec, 201)
	var status, by, decided string
	err := e.srv.db.QueryRow(`SELECT status, proposed_by, COALESCE(decided_by,'') FROM correction_proposals`).Scan(&status, &by, &decided)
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
		{"POST", proposalsPath, proposalBody("5") + `{"x":1}`}, // trailing data
		{"PATCH", resolvePath, `{"action":"DISMISSED","notes":"a\u0000b"}`},
		{"PATCH", resolvePath, `{"action":"DISMISSED","notes":"` + strings.Repeat("a", maxTextLength+1) + `"}`},
		{"POST", "/api/v1/reconciliation-runs", `{"scope":"EVERYTHING"}`},
		{"GET", "/api/v1/exceptions?limit=100000", ""},
	}
	for _, c := range cases {
		if rec := e.send(c[0], c[1], e.ali, c[2]); rec.Code != 400 {
			t.Errorf("%s %s: got %d, want 400 (%.200s)", c[0], c[1], rec.Code, rec.Body)
		}
	}
	wantStatus(t, e.send("PATCH", resolvePath, e.ali, `{"action":"DISMISSED","notes":"x"}`,
		"Idempotency-Key", strings.Repeat("k", maxIdempotencyKeyLen+1)), 400)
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
		// Chunked upload: no Content-Length to look at.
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
	if got := parseOrigins("*, http://localhost:5173/"); len(got) != 1 || got[0] != "http://localhost:5173" {
		t.Errorf("parseOrigins = %v", got)
	}
}

func TestAttackHostileCorrelationIDIsReplaced(t *testing.T) {
	e := newAttackEnv(t)
	rec := e.send("GET", "/health", "", "", "X-Correlation-ID", `<script>"x"`)
	if got := rec.Header().Get("X-Correlation-ID"); !correlationIDPattern.MatchString(got) {
		t.Errorf("X-Correlation-ID = %q", got)
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" || rec.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Errorf("security headers missing: %v", rec.Header())
	}
}

// Without any configured key, and with a broken list, everything protected is closed.
func TestAttackUnconfiguredOrAmbiguousCredentialsFailClosed(t *testing.T) {
	h := (&Server{}).routes()
	req := httptest.NewRequest("GET", "/api/v1/exceptions", nil)
	req.Header.Set("Authorization", "Bearer ")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	wantStatus(t, rec, 401)

	same := hashToken("t")
	for name, cfg := range map[string]Config{
		"one token, two operators":  {Operators: "ali:" + same + ",sara:" + same},
		"same name twice":           {Operators: "ali:" + same + ",ALI:" + hashToken("u")},
		"operator = service key":    {Operators: "ali:" + same, S2ApprovalsKeyHash: same},
		"raw token instead of hash": {Operators: "ali:raw-token"},
		"hash of empty token":       {Operators: "ali:" + hashToken("")},
	} {
		if _, err := newAuthenticator(cfg); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
