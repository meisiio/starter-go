package main

import (
	"reflect"
	"testing"
	"time"
)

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
		// a full Tehran day is 20:30Z -> 20:30Z
		{"2026-12-15T20:30:00Z", "2026-12-16T20:30:00Z", []string{"2026-12-16"}},
		{"2026-12-16T20:29:59Z", "2026-12-16T20:30:01Z", []string{"2026-12-16", "2026-12-17"}},
		{"2026-12-16T00:00:00Z", "2026-12-17T00:00:00Z", []string{"2026-12-16", "2026-12-17"}},
	} {
		if got := tehranBusinessDates(at(c.from), at(c.to)); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s..%s = %v, want %v", c.from, c.to, got, c.want)
		}
	}
}

func TestReconcileDuplicatePosting(t *testing.T) {
	ref := "11111111-1111-4111-8111-111111111111"
	e := []JournalEntryDto{
		{ID: "a", ReferenceID: &ref, EntryType: "TRANSFER_INTERNAL", TotalAmount: 100},
		{ID: "b", ReferenceID: &ref, EntryType: "TRANSFER_INTERNAL", TotalAmount: 100},
	}
	o := reconcileRecords(e, true, nil, true, &SettlementReportResponse{}, true)
	if o.MatchedCount != 0 || o.DiscrepancyCount != 1 || o.Discrepancies[0].DiscrepancyType != "DUPLICATE_ENTRY" {
		t.Fatalf("unexpected outcome: %+v", o)
	}
}

func TestReconcileReversalAndRepeatedRowAreNotDuplicates(t *testing.T) {
	ref := "11111111-1111-4111-8111-111111111111"
	first := JournalEntryDto{ID: "a", ReferenceID: &ref, EntryType: "TRANSFER_INTERNAL", TotalAmount: 100}
	e := []JournalEntryDto{first, first, {ID: "b", ReferenceID: &ref, EntryType: "REVERSAL", TotalAmount: 100}}
	o := reconcileRecords(e, true, nil, true, &SettlementReportResponse{}, true)
	if o.DiscrepancyCount != 0 {
		t.Fatalf("unexpected outcome: %+v", o)
	}
}

func TestReconcilePaymentVsLedgerAmount(t *testing.T) {
	ref := "11111111-1111-4111-8111-111111111111"
	e := []JournalEntryDto{{ID: "a", ReferenceID: &ref, EntryType: "TRANSFER_INTERNAL", TotalAmount: 9000}}
	tr := []TransferDto{{ID: ref, Status: "COMPLETED", Amount: Money{100, "IRR"}}}
	o := reconcileRecords(e, true, tr, true, &SettlementReportResponse{}, true)
	if o.MatchedCount != 0 || o.DiscrepancyCount != 1 || o.Discrepancies[0].DiscrepancyType != "AMOUNT_MISMATCH" {
		t.Fatalf("unexpected outcome: %+v", o)
	}
}

func TestReconcileFailedTransferThatWasPostedIsNotMatched(t *testing.T) {
	ref := "11111111-1111-4111-8111-111111111111"
	e := []JournalEntryDto{{ID: "a", ReferenceID: &ref, EntryType: "TRANSFER_INTERNAL", TotalAmount: 100}}
	o := reconcileRecords(e, true, []TransferDto{{ID: ref, Status: "FAILED"}}, true, &SettlementReportResponse{}, true)
	if o.MatchedCount != 0 || o.DiscrepancyCount != 1 || o.Discrepancies[0].DiscrepancyType != "STATUS_CONFLICT" {
		t.Fatalf("unexpected outcome: %+v", o)
	}
}

func TestReconcileUnverifiedExternalIsNotMatchedWhenS5Down(t *testing.T) {
	e := []JournalEntryDto{
		{ID: "a", EntryType: "TRANSFER_EXTERNAL", TotalAmount: 100},
		{ID: "b", EntryType: "TRANSFER_INTERNAL", TotalAmount: 7},
	}
	o := reconcileRecords(e, true, nil, true, nil, false)
	if o.Status != "PARTIAL" || o.MatchedCount != 1 || o.TotalAmountReconciled != 7 {
		t.Fatalf("unexpected outcome: %+v", o)
	}
}
