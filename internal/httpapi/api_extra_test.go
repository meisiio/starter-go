package httpapi

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"example.com/softwarelab/starter/internal/config"
	"example.com/softwarelab/starter/internal/store"
	"github.com/google/uuid"
)

func TestAPIHealthReturns200AndMatchesSchema(t *testing.T) {
	rec := doReq(testAuth(noDBServer(), noDBServer().Routes()), http.MethodGet, "/health", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var body HealthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if body.Status != "ok" || body.Service != "S6-RCN" || body.Version == "" {
		t.Errorf("unexpected body: %+v", body)
	}
	if _, err := time.Parse(time.RFC3339, body.Timestamp); err != nil {
		t.Errorf("timestamp %q not RFC3339: %v", body.Timestamp, err)
	}
}

func TestAPIPostHealthReturns405(t *testing.T) {
	s := noDBServer()
	rec := doReq(testAuth(s, s.Routes()), http.MethodPost, "/health", nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /health = %d, want 405", rec.Code)
	}
}

func TestAPIListExceptionsRejectsLimitAbove200(t *testing.T) {
	s := noDBServer()
	assertProblem(t, doReq(testAuth(s, s.Routes()), http.MethodGet, "/api/v1/exceptions?limit=201", nil), http.StatusBadRequest, "VALIDATION_ERROR")
}

func TestAPIListExceptionsRejectsNonPositiveOrNonNumericLimit(t *testing.T) {
	s := noDBServer()
	h := testAuth(s, s.Routes())
	for _, limit := range []string{"0", "-5", "abc"} {
		assertProblem(t, doReq(h, http.MethodGet, "/api/v1/exceptions?limit="+limit, nil), http.StatusBadRequest, "VALIDATION_ERROR")
	}
}

func TestAPIListExceptionsRejectsInvalidCursor(t *testing.T) {
	s := noDBServer()
	assertProblem(t, doReq(testAuth(s, s.Routes()), http.MethodGet, "/api/v1/exceptions?cursor=abc", nil), http.StatusBadRequest, "VALIDATION_ERROR")
}

func TestAPIListExceptionsRejectsUnknownStatus(t *testing.T) {
	s := noDBServer()
	assertProblem(t, doReq(testAuth(s, s.Routes()), http.MethodGet, "/api/v1/exceptions?status=CLOSED", nil), http.StatusBadRequest, "VALIDATION_ERROR")
}

func TestAPIAccountExceptionsRejectsMalformedUUID(t *testing.T) {
	s := noDBServer()
	assertProblem(t, doReq(testAuth(s, s.Routes()), http.MethodGet, "/api/v1/accounts/not-a-uuid/exceptions", nil), http.StatusBadRequest, "VALIDATION_ERROR")
}

func TestGetAccountExceptions_InvalidUUID(t *testing.T) {
	s := &Server{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/accounts/{id}/exceptions", s.GetAccountExceptionsHandler)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/accounts/invalid-uuid-string/exceptions", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	assertProblem(t, rec, http.StatusBadRequest, "VALIDATION_ERROR")
}

func TestAPIReadyReturns503WhenDatabaseIsDown(t *testing.T) {
	db, err := sql.Open("postgres", "postgres://nobody:nothing@127.0.0.1:1/none?sslmode=disable&connect_timeout=1")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := &Server{Cfg: config.Config{ServiceName: "S6-RCN"}, DB: db}
	assertProblem(t, doReq(testAuth(s, s.Routes()), http.MethodGet, "/ready", nil), http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE")
}

func TestAPICorrelationIDIsEchoedAndAppearsInProblemDetails(t *testing.T) {
	const cid = "lab5-correlation-id-123"
	s := noDBServer()
	rec := doReq(testAuth(s, s.Routes()), http.MethodGet, "/api/v1/exceptions?limit=999", map[string]string{"X-Correlation-ID": cid})
	if got := rec.Header().Get("X-Correlation-ID"); got != cid {
		t.Errorf("X-Correlation-ID = %q, want %q", got, cid)
	}
	p := assertProblem(t, rec, http.StatusBadRequest, "VALIDATION_ERROR")
	if p.CorrelationID != cid {
		t.Errorf("problem.correlation_id = %q, want %q", p.CorrelationID, cid)
	}
}

func TestAPICorrelationIDIsGeneratedWhenMissing(t *testing.T) {
	s := noDBServer()
	rec := doReq(testAuth(s, s.Routes()), http.MethodGet, "/health", nil)
	if rec.Header().Get("X-Correlation-ID") == "" {
		t.Error("expected generated X-Correlation-ID")
	}
}

func TestAPIListExceptionsReturns500WhenDatabaseFails(t *testing.T) {
	s := closedDBServer(t)
	assertProblem(t, doReq(testAuth(s, s.Routes()), http.MethodGet, "/api/v1/exceptions", nil), http.StatusInternalServerError, "INTERNAL_ERROR")
}

func TestAPIAccountExceptionsReturns500WhenDatabaseFails(t *testing.T) {
	s := closedDBServer(t)
	assertProblem(t, doReq(testAuth(s, s.Routes()), http.MethodGet, "/api/v1/accounts/"+seedAccountID+"/exceptions", nil), http.StatusInternalServerError, "INTERNAL_ERROR")
}

func TestAPITriggerJobReturns500WhenDatabaseFails(t *testing.T) {
	s := closedDBServer(t)
	assertProblem(t, doReq(testAuth(s, s.Routes()), http.MethodPost, "/api/v1/reconciliations/jobs", nil), http.StatusInternalServerError, "INTERNAL_ERROR")
}

func TestAPICORSPreflightAllowsOnlyConfiguredOrigin(t *testing.T) {
	s := noDBServer()
	s.Cfg.CORSOrigins = []string{"http://localhost:5173"}
	h := testAuth(s, s.Routes())
	for origin, want := range map[string]string{"http://localhost:5173": "http://localhost:5173", "https://evil.example": ""} {
		rec := doReq(h, http.MethodOptions, "/api/v1/exceptions", map[string]string{"Origin": origin})
		if rec.Code != http.StatusNoContent {
			t.Errorf("status = %d, want 204", rec.Code)
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != want {
			t.Errorf("origin %s: ACAO = %q, want %q", origin, got, want)
		}
	}
}

func TestUnitWriteProblemUsesRFC9457Shape(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/anything", nil)
	rec := httptest.NewRecorder()
	WriteProblem(rec, req, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid limit", "limit must not exceed 200")
	p := assertProblem(t, rec, http.StatusBadRequest, "VALIDATION_ERROR")
	if p.Type != "https://errors.labbank.example/validation-error" {
		t.Errorf("type = %q", p.Type)
	}
}

func TestUnitValidExceptionStatuses(t *testing.T) {
	for _, s := range []string{"OPEN", "UNDER_REVIEW", "RESOLVED", "DISMISSED"} {
		if !ValidExceptionStatuses[s] {
			t.Errorf("status %q should be accepted", s)
		}
	}
	for _, s := range []string{"", "open", "REJECTED", "CLOSED"} {
		if ValidExceptionStatuses[s] {
			t.Errorf("status %q should be rejected", s)
		}
	}
}

func TestIntegrationStatusCheckConstraint(t *testing.T) {
	db := isolatedDB(t)
	if err := insertException(db, "DISMISSED", time.Now().UTC()); err != nil {
		t.Errorf("DISMISSED must be accepted: %v", err)
	}
	if err := insertException(db, "CLOSED", time.Now().UTC()); err == nil {
		t.Error("CLOSED must be rejected by CHECK constraint")
	}
}

func TestIntegrationListExceptionsPaginatesAndFilters(t *testing.T) {
	srv, router := seededServer(t)
	base := time.Now().UTC().Add(time.Hour)
	for i, status := range []string{"OPEN", "DISMISSED", "OPEN"} {
		if err := insertException(srv.DB, status, base.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatalf("insert %s: %v", status, err)
		}
	}
	total := countRows(t, srv.DB, "exceptions")

	seen := map[string]bool{}
	var last time.Time
	target := "/api/v1/exceptions?limit=2"
	for page := 0; page < 10; page++ {
		rec := doReq(router, http.MethodGet, target, nil)
		wantStatus(t, rec, http.StatusOK)
		var resp ExceptionsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		for _, it := range resp.Items {
			if seen[it.ID] {
				t.Errorf("duplicate item %s", it.ID)
			}
			seen[it.ID] = true
			if it.CreatedAt.Before(last) {
				t.Errorf("out of order at %s", it.ID)
			}
			last = it.CreatedAt
		}
		if resp.NextCursor == nil {
			break
		}
		target = "/api/v1/exceptions?limit=2&cursor=" + url.QueryEscape(*resp.NextCursor)
	}
	if len(seen) != total {
		t.Errorf("saw %d items, db has %d", len(seen), total)
	}
	rec := doReq(router, http.MethodGet, "/api/v1/exceptions?status=DISMISSED", nil)
	wantStatus(t, rec, http.StatusOK)
	var filtered ExceptionsResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &filtered)
	if len(filtered.Items) != 1 || filtered.Items[0].Status != "DISMISSED" {
		t.Errorf("unexpected filtered: %+v", filtered.Items)
	}
}

func TestOutboxRerunSameWindowEmitsOnlyOneEventPerDiscrepancy(t *testing.T) {
	db := isolatedDB(t)
	srv := newBaseServer(db)
	s2, s3, s5 := newStubNeighborsWithDiscrepancies(t, 2)
	srv.S2Client, srv.S3Client, srv.S5Client = makeClients(s2.URL, s3.URL, s5.URL)
	router := testAuth(srv, srv.Routes())

	body := `{"from_time":"2026-12-12T00:00:00Z","to_time":"2026-12-13T00:00:00Z","scope":"ALL"}`
	wantStatus(t, doJSONPost(router, "/api/v1/reconciliation-runs", body, map[string]string{"Idempotency-Key": uuid.NewString()}), 201)
	wantStatus(t, doJSONPost(router, "/api/v1/reconciliation-runs", body, map[string]string{"Idempotency-Key": uuid.NewString()}), 201)

	if got := countRows(t, db, "exceptions"); got != 2 {
		t.Fatalf("exceptions after 2 runs = %d, want 2", got)
	}
	var out int
	_ = db.QueryRow(`SELECT COUNT(*) FROM outbox WHERE routing_key = $1`, store.RoutingKeyExceptionOpened).Scan(&out)
	if out != 2 {
		t.Fatalf("outbox ExceptionOpened = %d, want 2", out)
	}
}

func TestReconciliationPartialStatusWhenS5Unavailable(t *testing.T) {
	db := isolatedDB(t)
	srv := newBaseServer(db)
	s2, s3, s5 := newStubNeighborsWithDiscrepancies(t, 2)
	s5.Close()
	srv.S2Client, srv.S3Client, srv.S5Client = makeClients(s2.URL, s3.URL, s5.URL)
	router := testAuth(srv, srv.Routes())

	rec := doJSONPost(router, "/api/v1/reconciliation-runs",
		`{"from_time":"2026-12-12T00:00:00Z","to_time":"2026-12-13T00:00:00Z","scope":"ALL"}`,
		map[string]string{"Idempotency-Key": uuid.NewString()})
	wantStatus(t, rec, http.StatusCreated)
	var job ReconciliationJob
	_ = json.Unmarshal(rec.Body.Bytes(), &job)
	if job.Status != "PARTIAL" {
		t.Fatalf("status = %q, want PARTIAL", job.Status)
	}
}

func TestResolveExceptionStaleVersionReturns409(t *testing.T) {
	srv, router := seededServer(t)
	rec := call(router, http.MethodPatch, "/api/v1/exceptions/"+openSeedID+"/resolve", "",
		`{"action":"RESOLVED","notes":"stale edit","operator_username":"auditor_stale","version":99}`)
	assertProblem(t, rec, http.StatusConflict, "CONFLICT")
	var status string
	var version int
	if err := srv.DB.QueryRow(`SELECT status, version FROM exceptions WHERE id = $1`, openSeedID).Scan(&status, &version); err != nil {
		t.Fatal(err)
	}
	if status != "OPEN" || version != 1 {
		t.Fatalf("got %s v%d, want OPEN v1", status, version)
	}
}
