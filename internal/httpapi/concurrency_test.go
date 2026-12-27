package httpapi

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"example.com/softwarelab/starter/internal/clients"
	"example.com/softwarelab/starter/internal/store"
	"github.com/google/uuid"
)

func makeClients(s2URL, s3URL, s5URL string) (*clients.S2Client, *clients.S3Client, *clients.S5Client) {
	return clients.NewS2Client(clients.S2ClientConfig{BaseURL: s2URL, Timeout: 3 * time.Second, Retry: clients.RetryPolicy{MaxAttempts: 1}}),
		clients.NewS3Client(clients.S3ClientConfig{BaseURL: s3URL, Timeout: 3 * time.Second, Retry: clients.RetryPolicy{MaxAttempts: 1}}),
		clients.NewS5Client(clients.S5ClientConfig{BaseURL: s5URL, Timeout: 3 * time.Second, Retry: clients.RetryPolicy{MaxAttempts: 1}})
}

func TestConcurrentReconciliationRuns_NoDuplicateExceptions(t *testing.T) {
	db := isolatedDB(t)
	db.SetMaxOpenConns(30)
	s2, s3, s5 := newStubNeighborsWithDiscrepancies(t, 10)
	srv := newBaseServer(db)
	srv.S2Client, srv.S3Client, srv.S5Client = makeClients(s2.URL, s3.URL, s5.URL)
	httpSrv := httptest.NewServer(testAuth(srv, srv.Routes()))
	defer httpSrv.Close()

	const workers = 5
	body := []byte(`{"from_time":"2026-12-12T00:00:00Z","to_time":"2026-12-13T00:00:00Z","scope":"ALL"}`)
	var created atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			req, _ := http.NewRequest(http.MethodPost, httpSrv.URL+"/api/v1/reconciliation-runs", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", fmt.Sprintf("conc-fr05-%d-%s", i, uuid.NewString()))
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Errorf("worker %d: %v", i, err)
				return
			}
			raw, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusCreated {
				created.Add(1)
			} else {
				t.Errorf("worker %d status=%d body=%s", i, resp.StatusCode, string(raw))
			}
		}(i)
	}
	close(start)
	wg.Wait()
	if created.Load() != workers {
		t.Fatalf("created=%d want %d", created.Load(), workers)
	}
	var total, dups, outbox int
	_ = db.QueryRow(`SELECT COUNT(*) FROM exceptions`).Scan(&total)
	_ = db.QueryRow(`SELECT COUNT(*) FROM (SELECT reference_id, discrepancy_type FROM exceptions GROUP BY 1,2 HAVING COUNT(*)>1) d`).Scan(&dups)
	_ = db.QueryRow(`SELECT COUNT(*) FROM outbox WHERE routing_key = $1`, store.RoutingKeyExceptionOpened).Scan(&outbox)
	if total != 10 || dups != 0 || outbox != 10 {
		t.Fatalf("invariant violated: total=%d dups=%d outbox=%d (want 10, 0, 10)", total, dups, outbox)
	}
}

func TestConcurrentResolveException_OnlyOneWins(t *testing.T) {
	db := isolatedDB(t)
	db.SetMaxOpenConns(30)
	srv := newBaseServer(db)
	excID := uuid.NewString()
	if _, err := db.Exec(`
		INSERT INTO exceptions (id, account_id, reference_id, discrepancy_type, expected_amount, actual_amount, difference_amount, currency, status, version)
		VALUES ($1, NULL, $2, 'AMOUNT_MISMATCH', 25000000, 24500000, 500000, 'IRR', 'OPEN', 1)
	`, excID, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	httpSrv := httptest.NewServer(testAuth(srv, srv.Routes()))
	defer httpSrv.Close()

	const workers = 10
	var okCount, conflictCount atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 1; i <= workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			payload, _ := json.Marshal(map[string]any{
				"action": "RESOLVED", "notes": fmt.Sprintf("auditor #%d", i),
				"operator_username": fmt.Sprintf("auditor_%02d", i), "version": 1,
			})
			<-start
			req, _ := http.NewRequest(http.MethodPatch, httpSrv.URL+"/api/v1/exceptions/"+excID+"/resolve", bytes.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Errorf("worker %d: %v", i, err)
				return
			}
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				okCount.Add(1)
			} else if resp.StatusCode == http.StatusConflict {
				conflictCount.Add(1)
			} else {
				t.Errorf("worker %d status=%d", i, resp.StatusCode)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	if okCount.Load() != 1 || conflictCount.Load() != workers-1 {
		t.Fatalf("ok=%d conflict=%d (want 1, %d)", okCount.Load(), conflictCount.Load(), workers-1)
	}
}

func TestConcurrentIdempotencyKey_TenRequestsOneEffect(t *testing.T) {
	db := isolatedDB(t)
	db.SetMaxOpenConns(30)
	s2, s3, s5 := newStubNeighborsWithDiscrepancies(t, 2)
	srv := newBaseServer(db)
	srv.S2Client, srv.S3Client, srv.S5Client = makeClients(s2.URL, s3.URL, s5.URL)
	httpSrv := httptest.NewServer(testAuth(srv, srv.Routes()))
	defer httpSrv.Close()

	before := countRows(t, db, "reconciliation_jobs")
	const workers = 10
	sharedKey := "conc-idem-" + uuid.NewString()
	body := []byte(`{"from_time":"2026-12-12T00:00:00Z","to_time":"2026-12-13T00:00:00Z","scope":"ALL"}`)
	var created, conflict atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			req, _ := http.NewRequest(http.MethodPost, httpSrv.URL+"/api/v1/reconciliation-runs", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", sharedKey)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return
			}
			resp.Body.Close()
			if resp.StatusCode == http.StatusCreated {
				created.Add(1)
			} else if resp.StatusCode == http.StatusConflict {
				conflict.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if created.Load() < 1 || created.Load()+conflict.Load() != workers {
		t.Fatalf("created=%d conflict=%d", created.Load(), conflict.Load())
	}
	if after := countRows(t, db, "reconciliation_jobs"); after != before+1 {
		t.Fatalf("jobs=%d want %d", after, before+1)
	}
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
	_ = srv.DB.QueryRow(`SELECT status FROM correction_proposals WHERE id = $1`, p.ID).Scan(&status)
	_ = srv.DB.QueryRow(`SELECT count(*) FROM outbox WHERE routing_key = $1`, store.RoutingKeyCorrectionApproved).Scan(&events)
	if (status == "APPROVED") != (events == 1) {
		t.Fatalf("status=%s events=%d", status, events)
	}
}

func TestConcurrentConsumeApproval_ExactlyOneWins(t *testing.T) {
	srv, h := approvalsServer(t, newS2Fake(t, reversalAmt))
	id, caseID := issueApproval(t, h)
	path, body := "/api/v1/approvals/"+id+"/consume", consumeBody(caseID, reversalEntry, reversalAmt)
	var wg sync.WaitGroup
	start := make(chan struct{})
	codes := make(chan int, 12)
	for i := 0; i < 12; i++ {
		key := "race-" + string(rune('a'+i))
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			codes <- s2Authed(h, "POST", path, key, body).Code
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
	_ = srv.DB.QueryRow(`SELECT count(*) FROM reversal_approvals WHERE status = 'CONSUMED'`).Scan(&n)
	if n != 1 {
		t.Fatalf("consumed=%d", n)
	}
}

func TestConcurrentTwoInstances_ReconciliationRuns_NoDuplicateExceptions(t *testing.T) {
	db1, db2 := isolatedDBPair(t)
	s2, s3, s5 := newStubNeighborsWithDiscrepancies(t, 10)
	newInst := func(db *sql.DB) *httptest.Server {
		srv := newBaseServer(db)
		srv.S2Client, srv.S3Client, srv.S5Client = makeClients(s2.URL, s3.URL, s5.URL)
		hs := httptest.NewServer(testAuth(srv, srv.Routes()))
		t.Cleanup(hs.Close)
		return hs
	}
	inst1, inst2 := newInst(db1), newInst(db2)
	instances := []string{inst1.URL, inst2.URL}
	const workers = 10
	body := []byte(`{"from_time":"2026-12-12T00:00:00Z","to_time":"2026-12-13T00:00:00Z","scope":"ALL"}`)
	var created atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			req, _ := http.NewRequest(http.MethodPost, instances[i%2]+"/api/v1/reconciliation-runs", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", fmt.Sprintf("two-inst-fr05-%d-%s", i, uuid.NewString()))
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Errorf("worker %d: %v", i, err)
				return
			}
			raw, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusCreated {
				created.Add(1)
			} else {
				t.Errorf("worker %d status=%d body=%s", i, resp.StatusCode, string(raw))
			}
		}(i)
	}
	close(start)
	wg.Wait()
	if created.Load() != workers {
		t.Fatalf("created=%d want %d", created.Load(), workers)
	}
	var total, dups, outbox int
	_ = db1.QueryRow(`SELECT COUNT(*) FROM exceptions`).Scan(&total)
	_ = db1.QueryRow(`SELECT COUNT(*) FROM (SELECT reference_id, discrepancy_type FROM exceptions GROUP BY 1,2 HAVING COUNT(*)>1) d`).Scan(&dups)
	_ = db1.QueryRow(`SELECT COUNT(*) FROM outbox WHERE routing_key = $1`, store.RoutingKeyExceptionOpened).Scan(&outbox)
	if total != 10 || dups != 0 || outbox != 10 {
		t.Fatalf("two-instance invariant violated: total=%d dups=%d outbox=%d", total, dups, outbox)
	}
}

func TestConcurrentTwoInstances_ResolveException_OnlyOneWins(t *testing.T) {
	db1, db2 := isolatedDBPair(t)
	srv1, srv2 := newBaseServer(db1), newBaseServer(db2)
	inst1 := httptest.NewServer(testAuth(srv1, srv1.Routes()))
	defer inst1.Close()
	inst2 := httptest.NewServer(testAuth(srv2, srv2.Routes()))
	defer inst2.Close()

	excID := uuid.NewString()
	if _, err := db1.Exec(`
		INSERT INTO exceptions (id, account_id, reference_id, discrepancy_type, expected_amount, actual_amount, difference_amount, currency, status, version)
		VALUES ($1, NULL, $2, 'AMOUNT_MISMATCH', 25000000, 24500000, 500000, 'IRR', 'OPEN', 1)
	`, excID, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	instances := []string{inst1.URL, inst2.URL}
	const workers = 10
	var okCount, conflictCount atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			payload, _ := json.Marshal(map[string]any{
				"action": "RESOLVED", "notes": fmt.Sprintf("inst note #%d", i),
				"operator_username": fmt.Sprintf("auditor_inst_%02d", i), "version": 1,
			})
			<-start
			req, _ := http.NewRequest(http.MethodPatch, instances[i%2]+"/api/v1/exceptions/"+excID+"/resolve", bytes.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Errorf("worker %d: %v", i, err)
				return
			}
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				okCount.Add(1)
			} else if resp.StatusCode == http.StatusConflict {
				conflictCount.Add(1)
			} else {
				t.Errorf("worker %d status=%d", i, resp.StatusCode)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	if okCount.Load() != 1 || conflictCount.Load() != workers-1 {
		t.Fatalf("ok=%d conflict=%d", okCount.Load(), conflictCount.Load())
	}
}

func TestConcurrentTwoInstances_IdempotencyKey_OneEffect(t *testing.T) {
	db1, db2 := isolatedDBPair(t)
	s2, s3, s5 := newStubNeighborsWithDiscrepancies(t, 2)
	newInst := func(db *sql.DB) *httptest.Server {
		srv := newBaseServer(db)
		srv.S2Client, srv.S3Client, srv.S5Client = makeClients(s2.URL, s3.URL, s5.URL)
		hs := httptest.NewServer(testAuth(srv, srv.Routes()))
		t.Cleanup(hs.Close)
		return hs
	}
	inst1, inst2 := newInst(db1), newInst(db2)
	before := countRows(t, db1, "reconciliation_jobs")
	instances := []string{inst1.URL, inst2.URL}
	const workers = 10
	sharedKey := "two-inst-idem-" + uuid.NewString()
	body := []byte(`{"from_time":"2026-12-12T00:00:00Z","to_time":"2026-12-13T00:00:00Z","scope":"ALL"}`)
	var created, conflict atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			req, _ := http.NewRequest(http.MethodPost, instances[i%2]+"/api/v1/reconciliation-runs", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", sharedKey)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return
			}
			resp.Body.Close()
			if resp.StatusCode == http.StatusCreated {
				created.Add(1)
			} else if resp.StatusCode == http.StatusConflict {
				conflict.Add(1)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	if created.Load() < 1 || created.Load()+conflict.Load() != workers {
		t.Fatalf("created=%d conflict=%d", created.Load(), conflict.Load())
	}
	if after := countRows(t, db2, "reconciliation_jobs"); after != before+1 {
		t.Fatalf("two-instance jobs=%d want %d", after, before+1)
	}
}
