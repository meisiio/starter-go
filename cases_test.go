package main

import (
	"testing"
)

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
