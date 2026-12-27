package httpapi

import (
	"fmt"
	"net/http"
	"sync"
	"testing"

	"example.com/softwarelab/starter/internal/clients"
	"example.com/softwarelab/starter/internal/config"
)

func TestConcurrentApproveAndReject_OnlyOneWins(t *testing.T) {
	db := isolatedDB(t)
	seedTestFixtures(t, db)
	srv := newBaseServer(db)
	h := testAuth(srv, srv.Routes())

	rec := call(h, "POST", "/api/v1/exceptions/"+openSeedID+"/correction-proposals", "",
		`{"action_type":"LEDGER_ADJUSTMENT","amount":{"amount":500000,"currency":"IRR"},"reason":"fee","operator_username":"ali"}`)
	wantStatus(t, rec, 201)
	pid := jsonField(t, rec, "id")

	var wg sync.WaitGroup
	start := make(chan struct{})
	codes := make(chan int, 10)
	for i := 0; i < 10; i++ {
		verb := []string{"approve", "reject"}[i%2]
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			codes <- call(h, "POST", "/api/v1/correction-proposals/"+pid+"/"+verb, "", decision("sara")).Code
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
		t.Fatalf("status codes = %v, want {200:1 409:9}", got)
	}
}

func TestConcurrentTwoInstancesResolveSameException(t *testing.T) {
	db := isolatedDB(t)
	seedTestFixtures(t, db)
	srv1 := newBaseServer(db)
	srv2 := newBaseServer(db)
	h1 := testAuth(srv1, srv1.Routes())
	h2 := testAuth(srv2, srv2.Routes())

	var wg sync.WaitGroup
	start := make(chan struct{})
	codes := make(chan int, 10)
	for i := 0; i < 10; i++ {
		h := h1
		if i%2 == 1 {
			h = h2
		}
		op := fmt.Sprintf("auditor_inst_%02d", i)
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			body := `{"action":"RESOLVED","notes":"concurrent","operator_username":"` + op + `","version":1}`
			codes <- call(h, "PATCH", "/api/v1/exceptions/"+openSeedID+"/resolve", "", body).Code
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
		t.Fatalf("two-instance resolve codes = %v, want {200:1 409:9}", got)
	}
}

func TestConcurrentConsumeApproval_ExactlyOneWins(t *testing.T) {
	s2 := newS2Fake(t, reversalAmt)
	srv, h := approvalsServer(t, s2)
	id, caseID := issueApproval(t, h)
	path, body := "/api/v1/approvals/"+id+"/consume", consumeBody(caseID, reversalEntry, reversalAmt)

	var wg sync.WaitGroup
	start := make(chan struct{})
	codes := make(chan int, 10)
	for i := 0; i < 10; i++ {
		key := fmt.Sprintf("race-%d", i)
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
	if got[200] != 1 || got[409] != 9 {
		t.Fatalf("consume race codes = %v, want {200:1 409:9}", got)
	}
	var consumed int
	_ = srv.DB.QueryRow(`SELECT COUNT(*) FROM reversal_approvals WHERE status = 'CONSUMED'`).Scan(&consumed)
	if consumed != 1 {
		t.Fatalf("consumed rows = %d, want 1", consumed)
	}
}

// Keep unused imports clean if config/clients are referenced only by helper tests.
var _ = config.Config{}
var _ = clients.Money{}
var _ = http.MethodGet
