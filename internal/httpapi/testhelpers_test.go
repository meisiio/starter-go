package httpapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"example.com/softwarelab/starter/internal/auth"
	"example.com/softwarelab/starter/internal/config"
	"example.com/softwarelab/starter/internal/migrations"
	"github.com/google/uuid"
	_ "github.com/lib/pq"
)

const (
	seedAccountID  = "a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11"
	seedAccount2ID = "b1ffcd00-0d1c-4fe9-cc7e-7cc0ce491b22"
	seedJobID      = "0192a7e4-6b1d-7c3e-9a41-2f5d8e0b7c11"
	openSeedID     = "e1111111-1111-1111-1111-111111111111"
	reviewSeedID   = "e2222222-2222-2222-2222-222222222222"
	reversalEntry  = "0192a7e4-6b1d-7c3e-9a41-2f5d8e0b7c11"
	reversalAmt    = 500000
	s2TestToken    = "consume-token-test-only"
)

var testTokens sync.Map

func testTokenFor(name string) string {
	v, _ := testTokens.LoadOrStore(name, rand.Text())
	return v.(string)
}

func testOperators(names ...string) string {
	var b strings.Builder
	for _, n := range names {
		b.WriteString(n + ":" + auth.HashToken(testTokenFor(n)) + ",")
	}
	return b.String()
}

func testAuth(srv *Server, h http.Handler) http.Handler {
	names := []string{"ali", "sara", "reza", "a", "auditor_stale"}
	for i := 0; i <= 20; i++ {
		names = append(names, fmt.Sprintf("auditor_%02d", i), fmt.Sprintf("auditor_inst_%02d", i))
	}
	cfg := srv.Cfg
	cfg.Operators = testOperators(names...)
	a, err := auth.NewAuthenticator(cfg)
	if err != nil {
		panic(err)
	}
	srv.Auth = a

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serviceRoute := strings.HasPrefix(r.URL.Path, "/api/v1/approvals/") &&
			(r.Method == http.MethodGet || strings.HasSuffix(r.URL.Path, "/consume"))
		if r.Header.Get("Authorization") == "" && !serviceRoute {
			who := "ali"
			if r.Body != nil {
				raw, _ := io.ReadAll(r.Body)
				r.Body = io.NopCloser(bytes.NewReader(raw))
				var b struct {
					Operator string `json:"operator_username"`
				}
				if json.Unmarshal(raw, &b) == nil && b.Operator != "" {
					who = b.Operator
				}
			}
			r.Header.Set("Authorization", "Bearer "+testTokenFor(who))
		}
		h.ServeHTTP(w, r)
	})
}

func isolatedDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		dsn = os.Getenv("DATABASE_URL")
	}
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL / DATABASE_URL is not set: skipping PostgreSQL test")
	}
	admin, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open admin db: %v", err)
	}
	if err := admin.Ping(); err != nil {
		admin.Close()
		t.Fatalf("ping admin db: %v", err)
	}
	schema := "httpapi_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
		admin.Close()
		t.Fatalf("create schema: %v", err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec("DROP SCHEMA " + schema + " CASCADE")
		admin.Close()
	})
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	db, err := sql.Open("postgres", u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := migrations.Run(context.Background(), db); err != nil {
		t.Fatalf("migrations.Run: %v", err)
	}
	return db
}

func seedTestFixtures(t *testing.T, db *sql.DB) {
	t.Helper()
	if _, err := db.Exec(`
		INSERT INTO bank_accounts (account_id, account_number, iban, created_at) VALUES
		($1, 'AC-1001-2026', 'IR120120000000000000000001', NOW() - INTERVAL '30 days'),
		($2, 'AC-1002-2026', 'IR120120000000000000000002', NOW() - INTERVAL '30 days')
	`, seedAccountID, seedAccount2ID); err != nil {
		t.Fatalf("seed bank_accounts: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO reconciliation_jobs (id, business_date, status, scope, total_checked, matched_count, discrepancy_count, started_at, completed_at)
		VALUES ($1, '2026-10-31', 'COMPLETED', 'ALL', 1422, 1420, 2, NOW() - INTERVAL '2 hours', NOW() - INTERVAL '1 hour')
	`, seedJobID); err != nil {
		t.Fatalf("seed job: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO exceptions (id, job_id, account_id, reference_id, entry_id, discrepancy_type,
		    expected_amount, actual_amount, difference_amount, currency, status, resolution_notes, version, created_at, updated_at)
		VALUES
		($1, $3, $4, 'f1111111-1111-1111-1111-111111111111', $5, 'AMOUNT_MISMATCH', 25000000, 24500000, 500000, 'IRR', 'OPEN', 'fee mismatch', 1, NOW() - INTERVAL '90 minutes', NOW() - INTERVAL '90 minutes'),
		($2, $3, $4, 'f2222222-2222-2222-2222-222222222222', '0192a7e4-6b1d-7c3e-9a41-2f5d8e0b7c22', 'MISSING_IN_SETTLEMENT', 10000000, 0, 10000000, 'IRR', 'UNDER_REVIEW', 'missing in clearing', 1, NOW() - INTERVAL '60 minutes', NOW() - INTERVAL '60 minutes')
	`, openSeedID, reviewSeedID, seedJobID, seedAccountID, reversalEntry); err != nil {
		t.Fatalf("seed exceptions: %v", err)
	}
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

func doReq(h http.Handler, method, target string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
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

func assertProblem(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, wantCode string) ProblemDetails {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, wantStatus, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/problem+json") {
		t.Errorf("Content-Type = %q, want application/problem+json", ct)
	}
	var p ProblemDetails
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("invalid problem JSON: %v", err)
	}
	if p.Code != wantCode || p.Status != wantStatus {
		t.Errorf("problem code/status = %s/%d, want %s/%d", p.Code, p.Status, wantCode, wantStatus)
	}
	if p.Type == "" || p.Title == "" || p.Detail == "" {
		t.Errorf("problem missing required fields: %+v", p)
	}
	return p
}

func jsonField(t *testing.T, rec *httptest.ResponseRecorder, name string) string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode: %v (%s)", err, rec.Body)
	}
	v, _ := m[name].(string)
	if v == "" {
		t.Fatalf("field %s missing: %s", name, rec.Body)
	}
	return v
}

func sameJSON(a, b []byte) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}

func newBaseServer(db *sql.DB) *Server {
	return &Server{Cfg: config.Config{ServiceName: "S6-RCN", ApprovalTTLMinutes: 30, GracePeriodMinutes: 15, StaleTransferMinutes: 120}, DB: db}
}

func unusedTime() time.Time { return time.Time{} }
