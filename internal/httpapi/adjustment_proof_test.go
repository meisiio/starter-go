package httpapi

import (
	"net/http"
	"testing"
)

// An approved LEDGER_ADJUSTMENT may only be closed with an S2 entry that really made the correction:
// same amount as approved, and not reversed afterwards.
func TestResolveRejectsWrongAdjustmentProof(t *testing.T) {
	const resolveBody = `{"action":"RESOLVED","notes":"posted manually","operator_username":"ali","posting_reference":"0192a7e4-6b1d-7c3e-9a41-2f5d8e0b7c99"}`

	for _, tc := range []struct {
		name     string
		debit    int64
		reversed bool
	}{
		{name: "entry amount differs from approved amount", debit: adjustmentAmt - 1},
		{name: "entry is reversed", debit: adjustmentAmt, reversed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s2 := newS2Fake(t, tc.debit)
			s2.reversed = tc.reversed
			_, h := approvalsServer(t, s2)
			p := propose(t, h, openSeedID, "ali")
			wantStatus(t, call(h, "POST", "/api/v1/correction-proposals/"+p.ID+"/approve", "", decision("sara")), http.StatusOK)

			assertProblem(t, call(h, "PATCH", "/api/v1/exceptions/"+openSeedID+"/resolve", "", resolveBody),
				http.StatusConflict, "CONFLICT")
		})
	}
}

// Without an S2 client the proof cannot be checked, so the case must stay open.
func TestResolveAdjustmentFailsClosedWithoutS2(t *testing.T) {
	srv, h := approvalsServer(t, newS2Fake(t, adjustmentAmt))
	p := propose(t, h, openSeedID, "ali")
	wantStatus(t, call(h, "POST", "/api/v1/correction-proposals/"+p.ID+"/approve", "", decision("sara")), http.StatusOK)
	srv.S2Client = nil

	assertProblem(t, call(h, "PATCH", "/api/v1/exceptions/"+openSeedID+"/resolve", "",
		`{"action":"RESOLVED","notes":"posted manually","operator_username":"ali","posting_reference":"0192a7e4-6b1d-7c3e-9a41-2f5d8e0b7c99"}`),
		http.StatusConflict, "CONFLICT")
}
