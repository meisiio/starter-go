package httpapi

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"example.com/softwarelab/starter/internal/clients"
	"example.com/softwarelab/starter/internal/config"
	"github.com/google/uuid"
)

func TestAPIHealthReadyAndValidation(t *testing.T) {
	srv := newBaseServer(nil)
	h := testAuth(srv, srv.Routes())

	rec := doReq(h, http.MethodGet, "/health", nil)
	wantStatus(t, rec, http.StatusOK)
	var health HealthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &health); err != nil || health.Status != "ok" {
		t.Fatalf("health = %+v err=%v", health, err)
	}
	if rec.Header().Get("X-Correlation-ID") == "" {
		t.Error("expected generated X-Correlation-ID")
	}

	assertProblem(t, doReq(h, http.MethodPost, "/health", nil), 405, "METHOD_NOT_ALLOWED")
	assertProblem(t, doReq(h, http.MethodGet, "/api/v1/nope", nil), 404, "NOT_FOUND")
	assertProblem(t, doReq(h, http.MethodGet, "/api/v1/exceptions?limit=201", nil), 400, "VALIDATION_ERROR")
	assertProblem(t, doReq(h, http.MethodGet, "/api/v1/exceptions?status=CLOSED", nil), 400, "VALIDATION_ERROR")
	assertProblem(t, doReq(h, http.MethodGet, "/api/v1/exceptions?cursor=abc", nil), 400, "VALIDATION_ERROR")
	assertProblem(t, doReq(h, http.MethodGet, "/api/v1/accounts/not-a-uuid/exceptions", nil), 400, "VALIDATION_ERROR")

	const cid = "cid-check-123"
	rCid := doReq(h, http.MethodGet, "/api/v1/exceptions?limit=999", map[string]string{"X-Correlation-ID": cid})
	if p := assertProblem(t, rCid, 400, "VALIDATION_ERROR"); p.CorrelationID != cid || rCid.Header().Get("X-Correlation-ID") != cid {
		t.Fatalf("correlation id mismatch: hdr=%q body=%q", rCid.Header().Get("X-Correlation-ID"), p.CorrelationID)
	}
}

func TestAPIReady503AndNoFake350Fallback(t *testing.T) {
	badDB, err := sql.Open("postgres", "postgres://nobody:nothing@127.0.0.1:1/none?sslmode=disable&connect_timeout=1")
	if err != nil {
		t.Fatal(err)
	}
	defer badDB.Close()
	srv := newBaseServer(badDB)
	h := testAuth(srv, srv.Routes())
	assertProblem(t, doReq(h, http.MethodGet, "/ready", nil), 503, "SERVICE_UNAVAILABLE")

	// Bug 6: Triggering a run without configured upstreams MUST return 503, never fake 350 matched!
	rec := call(h, "POST", "/api/v1/reconciliation-runs", "", `{"scope":"ALL"}`)
	assertProblem(t, rec, 503, "SERVICE_UNAVAILABLE")
}

func TestAPIDocsAreEmbedded(t *testing.T) {
	t.Chdir(t.TempDir())
	srv := newBaseServer(nil)
	h := testAuth(srv, srv.Routes())
	for _, p := range []string{"/docs/openapi.yaml", "/docs/swagger.yaml", "/docs/swagger.json"} {
		wantStatus(t, call(h, "GET", p, "", ""), 200)
	}
}

func TestAPIDBExceptionsOpenCountPaginationAndAccountEndpoint(t *testing.T) {
	db := isolatedDB(t)
	seedTestFixtures(t, db)
	srv := newBaseServer(db)
	h := testAuth(srv, srv.Routes())

	wantStatus(t, doReq(h, http.MethodGet, "/ready", nil), 200)

	// Add a RESOLVED item to prove open_count excludes closed cases.
	if _, err := db.Exec(`
		INSERT INTO exceptions (id, account_id, reference_id, discrepancy_type, expected_amount, actual_amount, difference_amount, status)
		VALUES ($1, NULL, $2, 'AMOUNT_MISMATCH', 100, 100, 0, 'RESOLVED')
	`, uuid.NewString(), uuid.NewString()); err != nil {
		t.Fatal(err)
	}

	rec := doReq(h, http.MethodGet, "/api/v1/exceptions?limit=1", nil)
	wantStatus(t, rec, 200)
	var page ExceptionsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if page.OpenCount != 2 {
		t.Fatalf("open_count = %d, want 2 (1 OPEN + 1 UNDER_REVIEW, excluding RESOLVED)", page.OpenCount)
	}
	if page.NextCursor == nil {
		t.Fatal("expected next_cursor")
	}

	// Null account_id must serialize cleanly as null on list and get.
	seenNull := false
	cur := ""
	for i := 0; i < 5; i++ {
		target := "/api/v1/exceptions?limit=1"
		if cur != "" {
			target += "&cursor=" + url.QueryEscape(cur)
		}
		r := doReq(h, http.MethodGet, target, nil)
		wantStatus(t, r, 200)
		var p ExceptionsResponse
		_ = json.Unmarshal(r.Body.Bytes(), &p)
		for _, it := range p.Items {
			if it.AccountID == nil {
				seenNull = true
				rGet := doReq(h, http.MethodGet, "/api/v1/exceptions/"+it.ID, nil)
				wantStatus(t, rGet, 200)
			}
		}
		if p.NextCursor == nil {
			break
		}
		cur = *p.NextCursor
	}
	if !seenNull {
		t.Fatal("expected to read exception with NULL account_id")
	}

	// S1 Consumer loop endpoint.
	rAcc := doReq(h, http.MethodGet, "/api/v1/accounts/"+seedAccountID+"/exceptions", nil)
	wantStatus(t, rAcc, 200)
	var items []AccountExceptionItem
	_ = json.Unmarshal(rAcc.Body.Bytes(), &items)
	if len(items) != 2 {
		t.Fatalf("got %d account exceptions, want 2", len(items))
	}
	rEmpty := doReq(h, http.MethodGet, "/api/v1/accounts/"+seedAccount2ID+"/exceptions", nil)
	wantStatus(t, rEmpty, 200)
	if strings.TrimSpace(rEmpty.Body.String()) != "[]" {
		t.Fatalf("want [], got %s", rEmpty.Body.String())
	}
	assertProblem(t, doReq(h, http.MethodGet, "/api/v1/accounts/"+uuid.NewString()+"/exceptions", nil), 404, "NOT_FOUND")
}

func TestAPIReopenResolvedDiscrepancyAndAutoCloseMissingInSettlement(t *testing.T) {
	db := isolatedDB(t)
	ref := "99999999-9999-4999-8999-000000000001"
	t0 := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)

	s2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items": []map[string]any{{
				"id": "0192a7e9-0001-7000-8000-000000000099", "entry_number": 1, "entry_type": "TRANSFER_EXTERNAL",
				"reference_id": ref, "total_amount": map[string]any{"amount": 500000, "currency": "IRR"},
				"posted_at": t0.Format(time.RFC3339),
			}},
		})
	}))
	defer s2.Close()
	s3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{{
				"id": ref, "amount": 500000, "currency": "IRR", "is_internal": false, "status": "SETTLED", "created_at": t0.Format(time.RFC3339),
			}},
		})
	}))
	defer s3.Close()

	var s5HasTx bool
	s5 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		txs := []map[string]any{}
		if s5HasTx {
			txs = append(txs, map[string]any{
				"transactionId": ref, "amount": 500000, "currency": "IRR", "settlementType": "PAYA",
				"status": "SETTLED_CONFIRMED", "settledAt": t0.Add(time.Minute).Format(time.RFC3339),
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"transactions": txs})
	}))
	defer s5.Close()

	srv := &Server{
		Cfg:      config.Config{ServiceName: "S6-RCN", GracePeriodMinutes: 0},
		DB:       db,
		S2Client: clients.NewS2Client(clients.S2ClientConfig{BaseURL: s2.URL, Retry: clients.RetryPolicy{MaxAttempts: 1}}),
		S3Client: clients.NewS3Client(clients.S3ClientConfig{BaseURL: s3.URL, Retry: clients.RetryPolicy{MaxAttempts: 1}}),
		S5Client: clients.NewS5Client(clients.S5ClientConfig{BaseURL: s5.URL, Retry: clients.RetryPolicy{MaxAttempts: 1}}),
	}
	h := testAuth(srv, srv.Routes())

	body := `{"from_time":"` + t0.Add(-time.Hour).Format(time.RFC3339) + `","to_time":"` + t0.Add(time.Hour).Format(time.RFC3339) + `","scope":"ALL"}`

	// Run 1: MISSING_IN_SETTLEMENT opened with NULL account_id.
	r1 := call(h, "POST", "/api/v1/reconciliation-runs", "", body)
	wantStatus(t, r1, 201)
	var excID string
	var acct sql.NullString
	if err := db.QueryRow(`SELECT id::text, account_id::text FROM exceptions WHERE reference_id = $1`, ref).Scan(&excID, &acct); err != nil {
		t.Fatal(err)
	}
	if acct.Valid {
		t.Fatalf("account_id must be NULL when unknown, got %q", acct.String)
	}

	// Resolve it manually; Run 2 while discrepancy STILL EXISTS must reopen a fresh OPEN case!
	wantStatus(t, call(h, "PATCH", "/api/v1/exceptions/"+excID+"/resolve", "", `{"action":"RESOLVED","notes":"closed too early","operator_username":"ali"}`), 200)
	wantStatus(t, call(h, "POST", "/api/v1/reconciliation-runs", "", body), 201)
	var total, open int
	_ = db.QueryRow(`SELECT COUNT(*) FROM exceptions WHERE reference_id = $1`, ref).Scan(&total)
	_ = db.QueryRow(`SELECT COUNT(*) FROM exceptions WHERE reference_id = $1 AND status = 'OPEN'`, ref).Scan(&open)
	if total != 2 || open != 1 {
		t.Fatalf("expected resolved history preserved + 1 reopened OPEN case: total=%d open=%d", total, open)
	}

	// Run 3: S5 now confirms the transfer settled -> the OPEN MISSING_IN_SETTLEMENT auto-closes!
	s5HasTx = true
	wantStatus(t, call(h, "POST", "/api/v1/reconciliation-runs", "", body), 201)
	_ = db.QueryRow(`SELECT COUNT(*) FROM exceptions WHERE reference_id = $1 AND status = 'OPEN'`, ref).Scan(&open)
	if open != 0 {
		t.Fatalf("expected auto-close of MISSING_IN_SETTLEMENT, open=%d", open)
	}
}
