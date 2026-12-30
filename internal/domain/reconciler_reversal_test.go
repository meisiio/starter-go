package domain

import (
	"testing"
	"time"

	"example.com/softwarelab/starter/internal/clients"
)

func TestReconcileReversalsAndMissingS3(t *testing.T) {
	now := time.Now().UTC()
	at := now.Add(-2 * time.Hour)
	ref := "11111111-1111-1111-1111-111111111111"
	entry := func(id string, reversed bool) clients.JournalEntryDto {
		return clients.JournalEntryDto{ID: id, EntryType: "TRANSFER_INTERNAL", ReferenceID: &ref,
			TotalAmount: 100, PostedAt: at, IsReversed: reversed}
	}
	transfers := []clients.TransferDto{{ID: ref, Amount: clients.Money{Amount: 100}, Status: "SETTLED",
		IsInternal: true, CreatedAt: at}}
	opts := ReconcileOptions{FromTime: now.Add(-24 * time.Hour), ToTime: now, Now: now}

	run := func(entries []clients.JournalEntryDto, s3OK bool) ReconciliationOutcome {
		return ReconcileRecords(entries, true, transfers, s3OK, nil, true, opts)
	}

	if got := run([]clients.JournalEntryDto{entry("a", false)}, false); got.MatchedCount != 0 || got.TotalAmountReconciled != 0 {
		t.Errorf("S3 down: nothing is verified, got %+v", got)
	}
	// The reversed duplicate comes first: the live posting must still be the one checked.
	if got := run([]clients.JournalEntryDto{entry("b", true), entry("a", false)}, true); got.MatchedCount != 1 || got.DiscrepancyCount != 0 {
		t.Errorf("corrected duplicate must match, got %+v", got)
	}
	got := run([]clients.JournalEntryDto{entry("a", true)}, true)
	if got.DiscrepancyCount != 1 || got.Discrepancies[0].DiscrepancyType != DiscStatusConflict {
		t.Errorf("settled in S3 but reversed in S2 must conflict, got %+v", got)
	}
}

func TestReconcileReversedPostingIsNeverReconciled(t *testing.T) {
	now := time.Now().UTC()
	at := now.Add(-2 * time.Hour)
	ref := "11111111-1111-1111-1111-111111111111"
	opts := ReconcileOptions{FromTime: now.Add(-24 * time.Hour), ToTime: now, Now: now}
	post := clients.JournalEntryDto{ID: "a", EntryType: "TRANSFER_INTERNAL", ReferenceID: &ref, TotalAmount: 100, PostedAt: at}
	flagged := post
	flagged.IsReversed = true
	unlinked := clients.JournalEntryDto{ID: "r", EntryType: "REVERSAL", ReferenceID: &ref, TotalAmount: 100, PostedAt: at}

	for name, entries := range map[string][]clients.JournalEntryDto{
		"flagged": {flagged}, "unlinked reversal": {post, unlinked},
	} {
		for status, conflicts := range map[string]int{"SETTLED": 1, "PENDING": 0, "COMPENSATING": 0, "FAILED": 0} {
			transfers := []clients.TransferDto{{ID: ref, Status: status, IsInternal: true,
				Amount: clients.Money{Amount: 100}, CreatedAt: at}}
			got := ReconcileRecords(entries, true, transfers, true, nil, true, opts)
			if got.DiscrepancyCount != conflicts || got.MatchedCount != 0 ||
				got.TotalAmountReconciled != 0 || len(got.MatchedReferences) != 0 {
				t.Errorf("%s / %s: %+v", name, status, got)
			}
		}
	}
}
