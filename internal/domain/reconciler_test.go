package domain

import (
	"reflect"
	"testing"
	"time"

	"example.com/softwarelab/starter/internal/clients"
)

func strPtr(s string) *string { return &s }

func TestTehranBusinessDates(t *testing.T) {
	at := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	for _, c := range []struct {
		from, to string
		want     []string
	}{
		{"2026-12-15T20:30:00Z", "2026-12-16T20:30:00Z", []string{"2026-12-16"}},
		{"2026-12-16T20:29:59Z", "2026-12-16T20:30:01Z", []string{"2026-12-16", "2026-12-17"}},
		{"2026-12-16T00:00:00Z", "2026-12-17T00:00:00Z", []string{"2026-12-16", "2026-12-17"}},
	} {
		if got := TehranBusinessDates(at(c.from), at(c.to)); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s..%s = %v, want %v", c.from, c.to, got, c.want)
		}
	}
}

// TestReconcileMentorSixDiscrepancies verifies all 6 planted bugs from the mentor's PR #23 review.
func TestReconcileMentorSixDiscrepancies(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	refMatch := "00000000-0000-4000-8000-000000000001"
	refS5Amt := "00000000-0000-4000-8000-000000000002"
	refS5Fail := "00000000-0000-4000-8000-000000000003"
	refS3Amt := "00000000-0000-4000-8000-000000000004"
	refS2Only := "00000000-0000-4000-8000-000000000005"
	refS3Only := "00000000-0000-4000-8000-000000000006"
	refS5Only := "00000000-0000-4000-8000-000000000007"

	entries := []clients.JournalEntryDto{
		{ID: "e1", ReferenceID: strPtr(refMatch), EntryType: "TRANSFER_EXTERNAL", TotalAmount: 1000, PostedAt: t0},
		{ID: "e2", ReferenceID: strPtr(refS5Amt), EntryType: "TRANSFER_EXTERNAL", TotalAmount: 2000, PostedAt: t0},
		{ID: "e3", ReferenceID: strPtr(refS5Fail), EntryType: "TRANSFER_EXTERNAL", TotalAmount: 3000, PostedAt: t0},
		{ID: "e4", ReferenceID: strPtr(refS3Amt), EntryType: "TRANSFER_INTERNAL", TotalAmount: 2000, PostedAt: t0},
		{ID: "e5", ReferenceID: strPtr(refS2Only), EntryType: "TRANSFER_INTERNAL", TotalAmount: 4000, PostedAt: t0},
	}
	transfers := []clients.TransferDto{
		{ID: refMatch, Status: "SETTLED", IsInternal: false, Amount: clients.Money{Amount: 1000, Currency: "IRR"}, CreatedAt: t0},
		{ID: refS5Amt, Status: "SETTLED", IsInternal: false, Amount: clients.Money{Amount: 2000, Currency: "IRR"}, CreatedAt: t0},
		{ID: refS5Fail, Status: "SETTLED", IsInternal: false, Amount: clients.Money{Amount: 3000, Currency: "IRR"}, CreatedAt: t0},
		{ID: refS3Amt, Status: "SETTLED", IsInternal: true, Amount: clients.Money{Amount: 2500, Currency: "IRR"}, CreatedAt: t0},
		{ID: refS3Only, Status: "SETTLED", IsInternal: true, Amount: clients.Money{Amount: 5000, Currency: "IRR"}, CreatedAt: t0},
	}
	stl := &clients.SettlementReportResponse{
		Transactions: []clients.SettlementTransactionItem{
			{TransferID: refMatch, Status: "SETTLED_CONFIRMED", Channel: "PAYA", Amount: clients.Money{Amount: 1000, Currency: "IRR"}, SettledAt: t0},
			{TransferID: refS5Amt, Status: "SETTLED_CONFIRMED", Channel: "PAYA", Amount: clients.Money{Amount: 1500, Currency: "IRR"}, SettledAt: t0},
			{TransferID: refS5Fail, Status: "FAILED", Channel: "PAYA", Amount: clients.Money{Amount: 3000, Currency: "IRR"}, SettledAt: t0},
			{TransferID: refS5Only, Status: "SETTLED_CONFIRMED", Channel: "SATNA", Amount: clients.Money{Amount: 6000, Currency: "IRR"}, SettledAt: t0},
		},
	}

	out := ReconcileRecords(entries, true, transfers, true, stl, true, ReconcileOptions{
		Scope: ScopeAll, FromTime: t0.Add(-time.Hour), ToTime: t0.Add(time.Hour), Now: t0.Add(2 * time.Hour),
	})

	if out.MatchedCount != 1 {
		t.Fatalf("MatchedCount = %d, want 1 (discrepancies: %+v)", out.MatchedCount, out.Discrepancies)
	}
	if out.DiscrepancyCount != 6 {
		t.Fatalf("DiscrepancyCount = %d, want 6 (got: %+v)", out.DiscrepancyCount, out.Discrepancies)
	}

	got := map[string]string{}
	for _, d := range out.Discrepancies {
		got[d.ReferenceID] = d.DiscrepancyType
		if d.AccountID != nil {
			t.Errorf("expected nil AccountID when unknown for %s, got %q", d.ReferenceID, *d.AccountID)
		}
	}
	want := map[string]string{
		refS5Amt:  DiscAmountMismatch,
		refS5Fail: DiscStatusConflict,
		refS3Amt:  DiscAmountMismatch,
		refS2Only: DiscMissingInPayment,
		refS3Only: DiscMissingInLedger,
		refS5Only: DiscMissingInLedger,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("discrepancies = %v, want %v", got, want)
	}
}

func TestReconcileUnknownStatusesAreDiscrepancies(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	ref1 := "11111111-1111-4111-8111-111111111101"
	ref2 := "11111111-1111-4111-8111-111111111102"
	entries := []clients.JournalEntryDto{
		{ID: "e1", ReferenceID: strPtr(ref1), EntryType: "TRANSFER_INTERNAL", TotalAmount: 100, PostedAt: t0},
		{ID: "e2", ReferenceID: strPtr(ref2), EntryType: "TRANSFER_EXTERNAL", TotalAmount: 200, PostedAt: t0},
	}
	transfers := []clients.TransferDto{
		{ID: ref1, Status: "MYSTERY_S3_STATE", IsInternal: true, Amount: clients.Money{Amount: 100, Currency: "IRR"}},
		{ID: ref2, Status: "SETTLED", IsInternal: false, Amount: clients.Money{Amount: 200, Currency: "IRR"}},
	}
	stl := &clients.SettlementReportResponse{
		Transactions: []clients.SettlementTransactionItem{
			{TransferID: ref2, Status: "MYSTERY_S5_STATE", Amount: clients.Money{Amount: 200, Currency: "IRR"}},
		},
	}
	out := ReconcileRecords(entries, true, transfers, true, stl, true, ReconcileOptions{Scope: ScopeAll})
	if out.MatchedCount != 0 || out.DiscrepancyCount != 2 {
		t.Fatalf("unknown statuses must never match: matched=%d disc=%d (%+v)", out.MatchedCount, out.DiscrepancyCount, out.Discrepancies)
	}
	for _, d := range out.Discrepancies {
		if d.DiscrepancyType != DiscStatusConflict {
			t.Errorf("expected STATUS_CONFLICT, got %s", d.DiscrepancyType)
		}
	}
}

func TestReconcileScopeFiltering(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	refInt := "22222222-2222-4222-8222-222222222201"
	refSatna := "22222222-2222-4222-8222-222222222202"
	refPaya := "22222222-2222-4222-8222-222222222203"

	entries := []clients.JournalEntryDto{
		{ID: "e1", ReferenceID: strPtr(refInt), EntryType: "TRANSFER_INTERNAL", TotalAmount: 100, PostedAt: t0},
		{ID: "e2", ReferenceID: strPtr(refSatna), EntryType: "TRANSFER_EXTERNAL", TotalAmount: 200, PostedAt: t0},
		{ID: "e3", ReferenceID: strPtr(refPaya), EntryType: "TRANSFER_EXTERNAL", TotalAmount: 300, PostedAt: t0},
	}
	transfers := []clients.TransferDto{
		{ID: refInt, Status: "SETTLED", IsInternal: true, Amount: clients.Money{Amount: 100, Currency: "IRR"}},
		{ID: refSatna, Status: "SETTLED", IsInternal: false, Channel: "RTGS", Amount: clients.Money{Amount: 200, Currency: "IRR"}},
		{ID: refPaya, Status: "SETTLED", IsInternal: false, Channel: "ACH", Amount: clients.Money{Amount: 300, Currency: "IRR"}},
	}
	stl := &clients.SettlementReportResponse{
		Transactions: []clients.SettlementTransactionItem{
			{TransferID: refSatna, Status: "SETTLED", Channel: "SATNA", Amount: clients.Money{Amount: 199, Currency: "IRR"}},
			{TransferID: refPaya, Status: "SETTLED", Channel: "PAYA", Amount: clients.Money{Amount: 300, Currency: "IRR"}},
		},
	}

	intOut := ReconcileRecords(entries, true, transfers, true, nil, false, ReconcileOptions{Scope: ScopeInternal})
	if intOut.Status != "COMPLETED" || intOut.MatchedCount != 1 || intOut.DiscrepancyCount != 0 {
		t.Fatalf("INTERNAL scope = %+v", intOut)
	}
	satnaOut := ReconcileRecords(entries, true, transfers, true, stl, true, ReconcileOptions{Scope: ScopeSatna})
	if satnaOut.MatchedCount != 0 || satnaOut.DiscrepancyCount != 1 || satnaOut.Discrepancies[0].ReferenceID != refSatna {
		t.Fatalf("SATNA scope = %+v", satnaOut)
	}
	payaOut := ReconcileRecords(entries, true, transfers, true, stl, true, ReconcileOptions{Scope: ScopePaya})
	if payaOut.MatchedCount != 1 || payaOut.DiscrepancyCount != 0 {
		t.Fatalf("PAYA scope = %+v", payaOut)
	}
}

func TestReconcileBoundaryGraceAndStaleTransfer(t *testing.T) {
	to := time.Date(2026, 12, 1, 20, 30, 0, 0, time.UTC)
	refRecent := "33333333-3333-4333-8333-333333333301"
	refOld := "33333333-3333-4333-8333-333333333302"
	refStale := "33333333-3333-4333-8333-333333333303"

	entries := []clients.JournalEntryDto{
		{ID: "e1", ReferenceID: strPtr(refRecent), EntryType: "TRANSFER_EXTERNAL", TotalAmount: 100, PostedAt: to.Add(-5 * time.Minute)},
		{ID: "e2", ReferenceID: strPtr(refOld), EntryType: "TRANSFER_EXTERNAL", TotalAmount: 200, PostedAt: to.Add(-2 * time.Hour)},
	}
	transfers := []clients.TransferDto{
		{ID: refRecent, Status: "SETTLED", IsInternal: false, Amount: clients.Money{Amount: 100, Currency: "IRR"}},
		{ID: refOld, Status: "SETTLED", IsInternal: false, Amount: clients.Money{Amount: 200, Currency: "IRR"}},
		{ID: refStale, Status: "CLEARING", IsInternal: false, Amount: clients.Money{Amount: 500, Currency: "IRR"}, CreatedAt: to.Add(-5 * time.Hour)},
	}

	out := ReconcileRecords(entries, true, transfers, true, &clients.SettlementReportResponse{}, true, ReconcileOptions{
		Scope: ScopeAll, FromTime: to.Add(-24 * time.Hour), ToTime: to,
		Now: to.Add(2 * time.Minute), GracePeriod: 15 * time.Minute, StaleThreshold: 2 * time.Hour,
	})

	if out.DeferredCount != 1 {
		t.Fatalf("DeferredCount = %d, want 1", out.DeferredCount)
	}
	got := map[string]string{}
	for _, d := range out.Discrepancies {
		got[d.ReferenceID] = d.DiscrepancyType
	}
	want := map[string]string{
		refOld:   DiscMissingInSettlement,
		refStale: DiscStaleTransfer,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("discrepancies = %v, want %v", got, want)
	}
}

func TestReconcileDuplicateEntryAndReversal(t *testing.T) {
	ref := "44444444-4444-4444-8444-444444444401"
	orig, dup := "aaaaaaaa-0000-4000-8000-000000000001", "aaaaaaaa-0000-4000-8000-000000000002"
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	e := []clients.JournalEntryDto{
		{ID: dup, EntryNumber: 2, ReferenceID: strPtr(ref), EntryType: "TRANSFER_INTERNAL", TotalAmount: 100, PostedAt: t0.Add(time.Second)},
		{ID: orig, EntryNumber: 1, ReferenceID: strPtr(ref), EntryType: "TRANSFER_INTERNAL", TotalAmount: 100, PostedAt: t0},
	}
	tr := []clients.TransferDto{{ID: ref, Status: "SETTLED", IsInternal: true, Amount: clients.Money{Amount: 100, Currency: "IRR"}}}
	out := ReconcileRecords(e, true, tr, true, &clients.SettlementReportResponse{}, true, ReconcileOptions{Scope: ScopeAll})
	if out.DiscrepancyCount != 1 || out.Discrepancies[0].DiscrepancyType != DiscDuplicateEntry || *out.Discrepancies[0].EntryID != dup {
		t.Fatalf("expected DUPLICATE_ENTRY pointing to %s, got %+v", dup, out.Discrepancies)
	}

	first := clients.JournalEntryDto{ID: orig, ReferenceID: strPtr(ref), EntryType: "TRANSFER_INTERNAL", TotalAmount: 100}
	rev := clients.JournalEntryDto{ID: "rev1", ReferenceID: strPtr(ref), EntryType: "REVERSAL", TotalAmount: 100}
	out2 := ReconcileRecords([]clients.JournalEntryDto{first, first, rev}, true, tr, true, &clients.SettlementReportResponse{}, true, ReconcileOptions{Scope: ScopeAll})
	if out2.DiscrepancyCount != 1 || out2.Discrepancies[0].DiscrepancyType != DiscStatusConflict {
		t.Fatalf("repeated row + reversal: want only STATUS_CONFLICT (S3 still SETTLED), got %+v", out2.Discrepancies)
	}
}

func TestReconcileDuplicatePosting(t *testing.T) {
	ref := "11111111-1111-4111-8111-111111111111"
	e := []clients.JournalEntryDto{
		{ID: "a", ReferenceID: strPtr(ref), EntryType: "TRANSFER_INTERNAL", TotalAmount: 100},
		{ID: "b", ReferenceID: strPtr(ref), EntryType: "TRANSFER_INTERNAL", TotalAmount: 100},
	}
	tr := []clients.TransferDto{{ID: ref, Status: "SETTLED", IsInternal: true, Amount: clients.Money{Amount: 100, Currency: "IRR"}}}
	o := ReconcileRecords(e, true, tr, true, &clients.SettlementReportResponse{}, true, ReconcileOptions{Scope: ScopeAll})
	if o.MatchedCount != 0 || o.DiscrepancyCount != 1 || o.Discrepancies[0].DiscrepancyType != DiscDuplicateEntry {
		t.Fatalf("unexpected outcome: %+v", o)
	}
}

func TestReconcileReversalAndRepeatedRowAreNotDuplicates(t *testing.T) {
	ref := "11111111-1111-4111-8111-111111111111"
	first := clients.JournalEntryDto{ID: "a", ReferenceID: strPtr(ref), EntryType: "TRANSFER_INTERNAL", TotalAmount: 100}
	e := []clients.JournalEntryDto{first, first, {ID: "b", ReferenceID: strPtr(ref), EntryType: "REVERSAL", TotalAmount: 100}}
	o := ReconcileRecords(e, true, nil, true, &clients.SettlementReportResponse{}, true, ReconcileOptions{Scope: ScopeAll})
	if o.DiscrepancyCount != 0 {
		t.Fatalf("unexpected outcome: %+v", o)
	}
}

func TestReconcilePaymentVsLedgerAmount(t *testing.T) {
	ref := "11111111-1111-4111-8111-111111111111"
	e := []clients.JournalEntryDto{{ID: "a", ReferenceID: strPtr(ref), EntryType: "TRANSFER_INTERNAL", TotalAmount: 9000}}
	tr := []clients.TransferDto{{ID: ref, Status: "COMPLETED", IsInternal: true, Amount: clients.Money{Amount: 100, Currency: "IRR"}}}
	o := ReconcileRecords(e, true, tr, true, &clients.SettlementReportResponse{}, true, ReconcileOptions{Scope: ScopeAll})
	if o.MatchedCount != 0 || o.DiscrepancyCount != 1 || o.Discrepancies[0].DiscrepancyType != DiscAmountMismatch {
		t.Fatalf("unexpected outcome: %+v", o)
	}
}

func TestReconcileFailedTransferThatWasPostedIsNotMatched(t *testing.T) {
	ref := "11111111-1111-4111-8111-111111111111"
	e := []clients.JournalEntryDto{{ID: "a", ReferenceID: strPtr(ref), EntryType: "TRANSFER_INTERNAL", TotalAmount: 100}}
	o := ReconcileRecords(e, true, []clients.TransferDto{{ID: ref, Status: "FAILED", IsInternal: true}}, true, &clients.SettlementReportResponse{}, true, ReconcileOptions{Scope: ScopeAll})
	if o.MatchedCount != 0 || o.DiscrepancyCount != 1 || o.Discrepancies[0].DiscrepancyType != DiscStatusConflict {
		t.Fatalf("unexpected outcome: %+v", o)
	}
}

func TestReconcileUnverifiedExternalIsNotMatchedWhenS5Down(t *testing.T) {
	e := []clients.JournalEntryDto{
		{ID: "a", EntryType: "TRANSFER_EXTERNAL", TotalAmount: 100},
		{ID: "b", EntryType: "TRANSFER_INTERNAL", TotalAmount: 7},
	}
	tr := []clients.TransferDto{
		{ID: "a", Status: "SETTLED", IsInternal: false, Amount: clients.Money{Amount: 100, Currency: "IRR"}},
		{ID: "b", Status: "SETTLED", IsInternal: true, Amount: clients.Money{Amount: 7, Currency: "IRR"}},
	}
	o := ReconcileRecords(e, true, tr, true, nil, false, ReconcileOptions{Scope: ScopeAll})
	if o.Status != "PARTIAL" || o.MatchedCount != 1 || o.TotalAmountReconciled != 7 {
		t.Fatalf("unexpected outcome: %+v", o)
	}
}

func TestReconcileDuplicateEntryPointsAtTheLaterPosting(t *testing.T) {
	ref := "11111111-1111-4111-8111-111111111111"
	orig, dup := "aaaaaaaa-0000-4000-8000-000000000001", "aaaaaaaa-0000-4000-8000-000000000002"
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	e := []clients.JournalEntryDto{
		{ID: dup, EntryNumber: 2, ReferenceID: strPtr(ref), EntryType: "TRANSFER_INTERNAL", TotalAmount: 100, PostedAt: t0.Add(time.Second)},
		{ID: orig, EntryNumber: 1, ReferenceID: strPtr(ref), EntryType: "TRANSFER_INTERNAL", TotalAmount: 100, PostedAt: t0},
	}
	tr := []clients.TransferDto{{ID: ref, Status: "SETTLED", IsInternal: true, Amount: clients.Money{Amount: 100, Currency: "IRR"}}}
	o := ReconcileRecords(e, true, tr, true, &clients.SettlementReportResponse{}, true, ReconcileOptions{Scope: ScopeAll})
	if o.DiscrepancyCount != 1 || o.Discrepancies[0].EntryID == nil || *o.Discrepancies[0].EntryID != dup {
		t.Fatalf("entry_id must be the duplicate posting %s, got %+v", dup, o.Discrepancies)
	}
}

// Must-Fix #2a: SETTLED S3 transfer at toTime-1m whose S2 entry posts at toTime+1m must NOT flag MISSING_IN_LEDGER.
func TestReconcileBoundarySettledS3PostedAfterToTime(t *testing.T) {
	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	to := from.Add(24 * time.Hour)
	ref := "55555555-5555-4555-8555-555555555501"
	entries := []clients.JournalEntryDto{
		{ID: "e-after", ReferenceID: strPtr(ref), EntryType: "TRANSFER_INTERNAL", TotalAmount: 1000, PostedAt: to.Add(time.Minute)},
	}
	transfers := []clients.TransferDto{
		{ID: ref, Status: "SETTLED", IsInternal: true, Amount: clients.Money{Amount: 1000, Currency: "IRR"}, CreatedAt: to.Add(-time.Minute)},
	}
	out := ReconcileRecords(entries, true, transfers, true, &clients.SettlementReportResponse{}, true, ReconcileOptions{
		Scope: ScopeAll, FromTime: from, ToTime: to, Now: to.Add(2 * time.Hour), GracePeriod: 15 * time.Minute,
	})
	if out.DiscrepancyCount != 0 {
		t.Fatalf("expected 0 discrepancies across boundary, got %+v", out.Discrepancies)
	}
	// The S2 entry posted at to+1m belongs to the next primary window, so it must NOT be double-counted here.
	if out.MatchedCount != 0 {
		t.Fatalf("expected out-of-window entry not counted in this window, got matched=%d", out.MatchedCount)
	}
}

// Must-Fix #2b: S2 entry inside window for an S3 transfer created 1m before fromTime must NOT flag MISSING_IN_PAYMENT.
func TestReconcileBoundaryS2PostedForPriorS3Transfer(t *testing.T) {
	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	to := from.Add(24 * time.Hour)
	ref := "55555555-5555-4555-8555-555555555502"
	entries := []clients.JournalEntryDto{
		{ID: "e-in", ReferenceID: strPtr(ref), EntryType: "TRANSFER_INTERNAL", TotalAmount: 2000, PostedAt: from.Add(time.Minute)},
	}
	transfers := []clients.TransferDto{
		{ID: ref, Status: "SETTLED", IsInternal: true, Amount: clients.Money{Amount: 2000, Currency: "IRR"}, CreatedAt: from.Add(-time.Minute)},
	}
	out := ReconcileRecords(entries, true, transfers, true, &clients.SettlementReportResponse{}, true, ReconcileOptions{
		Scope: ScopeAll, FromTime: from, ToTime: to, Now: to.Add(2 * time.Hour), GracePeriod: 15 * time.Minute,
	})
	if out.DiscrepancyCount != 0 || out.MatchedCount != 1 {
		t.Fatalf("expected 0 discrepancies and 1 matched, got disc=%d matched=%d (%+v)", out.DiscrepancyCount, out.MatchedCount, out.Discrepancies)
	}
}

// Must-Fix #2c: Live run inside grace window defers missing counterpart instead of emitting false discrepancy.
func TestReconcileBoundaryLiveDeferredWithinGrace(t *testing.T) {
	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	to := from.Add(24 * time.Hour)
	refS2 := "55555555-5555-4555-8555-555555555503"
	refS3 := "55555555-5555-4555-8555-555555555504"
	entries := []clients.JournalEntryDto{
		{ID: "e1", ReferenceID: strPtr(refS2), EntryType: "TRANSFER_INTERNAL", TotalAmount: 100, PostedAt: to.Add(-2 * time.Minute)},
	}
	transfers := []clients.TransferDto{
		{ID: refS3, Status: "SETTLED", IsInternal: true, Amount: clients.Money{Amount: 200, Currency: "IRR"}, CreatedAt: to.Add(-2 * time.Minute)},
	}
	out := ReconcileRecords(entries, true, transfers, true, &clients.SettlementReportResponse{}, true, ReconcileOptions{
		Scope: ScopeAll, FromTime: from, ToTime: to, Now: to.Add(3 * time.Minute), GracePeriod: 15 * time.Minute,
	})
	if out.DiscrepancyCount != 0 || out.DeferredCount != 2 {
		t.Fatalf("expected 0 discrepancies and 2 deferred, got disc=%d deferred=%d (%+v)", out.DiscrepancyCount, out.DeferredCount, out.Discrepancies)
	}
}

// Nice-to-Fix #1: S3 transfer created before fromTime that has since become stale is caught across lookback.
func TestReconcileStaleTransferFromPriorWindow(t *testing.T) {
	from := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	to := from.Add(24 * time.Hour)
	refStale := "55555555-5555-4555-8555-555555555505"
	transfers := []clients.TransferDto{
		{ID: refStale, Status: "CLEARING", IsInternal: false, Amount: clients.Money{Amount: 750, Currency: "IRR"}, CreatedAt: from.Add(-30 * time.Minute)},
	}
	out := ReconcileRecords(nil, true, transfers, true, &clients.SettlementReportResponse{}, true, ReconcileOptions{
		Scope: ScopeAll, FromTime: from, ToTime: to, Now: to.Add(15 * time.Minute), GracePeriod: 15 * time.Minute, StaleThreshold: 2 * time.Hour,
	})
	if out.DiscrepancyCount != 1 || out.Discrepancies[0].DiscrepancyType != DiscStaleTransfer || out.Discrepancies[0].ReferenceID != refStale {
		t.Fatalf("expected STALE_TRANSFER from prior window lookback, got %+v", out.Discrepancies)
	}
}
