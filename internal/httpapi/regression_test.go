package httpapi

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"example.com/softwarelab/starter/internal/clients"
	"example.com/softwarelab/starter/internal/domain"
)

// A transfer created hours before the window but posted inside it is not MISSING_IN_PAYMENT.
func TestRunReadsOldTransfersAndKeepsDescriptionOutOfNotes(t *testing.T) {
	now := time.Now().UTC()
	created := now.Add(-30 * time.Hour)
	const ref = "22222222-2222-2222-2222-222222222222"
	const orphan = "66666666-6666-6666-6666-666666666666"
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "journal-entries") {
			row := `{"entry_id":%q,"entry_type":"TRANSFER_INTERNAL","reference_id":%q,"total":{"amount":100,"currency":"IRR"},"posted_at":%q,"lines":[{"direction":"DEBIT","amount":100}]}`
			at := now.Add(-time.Hour).Format(time.RFC3339)
			fmt.Fprintf(w, `{"items":[`+row+`,`+row+`]}`, "33333333-3333-3333-3333-333333333333", ref, at,
				"77777777-7777-7777-7777-777777777777", orphan, at)
			return
		}
		if from, _ := time.Parse(time.RFC3339, r.URL.Query().Get("from")); created.Before(from) {
			_, _ = io.WriteString(w, `{"data":[]}`)
			return
		}
		fmt.Fprintf(w, `{"data":[{"id":%q,"amount":100,"currency":"IRR","status":"SETTLED","is_internal":true,"created_at":%q}]}`,
			ref, created.Format(time.RFC3339))
	}))
	defer stub.Close()

	srv, h := seededServer(t)
	srv.Cfg.LookbackHours = 72
	srv.S2Client = clients.NewS2Client(clients.S2ClientConfig{BaseURL: stub.URL})
	srv.S3Client = clients.NewS3Client(clients.S3ClientConfig{BaseURL: stub.URL})
	srv.S5Client = nil

	body := fmt.Sprintf(`{"scope":"INTERNAL","from_time":%q,"to_time":%q}`,
		now.Add(-2*time.Hour).Format(time.RFC3339), now.Format(time.RFC3339))
	rec := doJSONPost(h, "/api/v1/reconciliation-runs", body, nil)
	wantStatus(t, rec, http.StatusCreated)
	if !strings.Contains(rec.Body.String(), `"matched_count":1,"discrepancy_count":1`) {
		t.Fatalf("unexpected run: %s", rec.Body)
	}
	var notes, description *string
	if err := srv.DB.QueryRow(`SELECT resolution_notes, description FROM exceptions WHERE reference_id = $1`, orphan).
		Scan(&notes, &description); err != nil {
		t.Fatal(err)
	}
	if notes != nil || description == nil {
		t.Fatalf("notes=%v description=%v", notes, description)
	}
}

func TestReversalAndAdjustmentGuards(t *testing.T) {
	srv, h := seededServer(t)
	s2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"entry_id":"88888888-8888-8888-8888-888888888888","reference_id":"99999999-9999-9999-9999-999999999999","lines":[{"direction":"DEBIT","amount":25000000}]}`)
	}))
	defer s2.Close()
	srv.S2Client = clients.NewS2Client(clients.S2ClientConfig{BaseURL: s2.URL})
	path := "/api/v1/exceptions/" + openSeedID + "/correction-proposals"
	propose := func(action string, amount int64, reason, extra string) *httptest.ResponseRecorder {
		return call(h, "POST", path, "", fmt.Sprintf(
			`{"action_type":%q,"amount":{"amount":%d,"currency":"IRR"},"reason":%q,"operator_username":"ali"%s}`,
			action, amount, reason, extra))
	}
	approve := func(rec *httptest.ResponseRecorder) *httptest.ResponseRecorder {
		wantStatus(t, rec, http.StatusCreated)
		return call(h, "POST", "/api/v1/correction-proposals/"+jsonField(t, rec, "id")+"/approve", "",
			`{"operator_username":"sara","notes":"ok"}`)
	}

	wantStatus(t, propose("LEDGER_REVERSAL", 25000000, strings.Repeat("x", 301), ""), http.StatusBadRequest)

	unrelated := propose("LEDGER_REVERSAL", 25000000, "wrong entry", `,"entry_id":"88888888-8888-8888-8888-888888888888"`)
	id := jsonField(t, unrelated, "id")
	wantStatus(t, approve(unrelated), http.StatusConflict)
	wantStatus(t, call(h, "POST", "/api/v1/correction-proposals/"+id+"/reject", "",
		`{"operator_username":"sara","notes":"no"}`), http.StatusOK)

	wantStatus(t, approve(propose("LEDGER_ADJUSTMENT", 500000, "fee", "")), http.StatusOK)
	wantStatus(t, call(h, "PATCH", "/api/v1/exceptions/"+openSeedID+"/resolve", "",
		`{"action":"RESOLVED","notes":"done","operator_username":"ali","posting_reference":"abc"}`), http.StatusConflict)
}

// S5 has no report for old days: only a 404 on a window date may degrade the run.
func TestRunToleratesMissingLookbackReports(t *testing.T) {
	srv, h := seededServer(t)
	srv.Cfg.LookbackHours = 72
	to := time.Now().UTC()
	from := to.Add(-2 * time.Hour)
	var oldest string
	s5 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("date") < oldest {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, `{"transactions":[]}`)
	}))
	defer s5.Close()
	srv.S5Client = clients.NewS5Client(clients.S5ClientConfig{BaseURL: s5.URL})

	run := func(cutoff time.Time, want string) {
		oldest = domain.TehranBusinessDates(cutoff, cutoff)[0]
		body := fmt.Sprintf(`{"scope":"ALL","from_time":%q,"to_time":%q}`, from.Format(time.RFC3339), to.Format(time.RFC3339))
		rec := doJSONPost(h, "/api/v1/reconciliation-runs", body, nil)
		wantStatus(t, rec, http.StatusCreated)
		if got := jsonField(t, rec, "status"); got != want {
			t.Fatalf("status = %s, want %s", got, want)
		}
	}
	run(from.Add(-15*time.Minute), "COMPLETED")
	run(to.Add(48*time.Hour), "PARTIAL")
}
