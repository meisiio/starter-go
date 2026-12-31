package domain

import (
	"fmt"
	"strings"
	"time"

	"example.com/softwarelab/starter/internal/clients"
	"github.com/google/uuid"
)

// TehranBusinessDates returns every Asia/Tehran calendar date touched by [from, to) (GEN-05).
func TehranBusinessDates(from, to time.Time) []string {
	loc, err := time.LoadLocation("Asia/Tehran")
	if err != nil {
		loc = time.FixedZone("Asia/Tehran", 3*3600+1800)
	}
	f, l := from.In(loc), to.Add(-time.Nanosecond).In(loc)
	day := time.Date(f.Year(), f.Month(), f.Day(), 0, 0, 0, 0, time.UTC)
	last := time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, time.UTC)
	var dates []string
	for !day.After(last) && len(dates) <= MaxReconciliationDays+2 {
		dates = append(dates, day.Format("2006-01-02"))
		day = day.AddDate(0, 0, 1)
	}
	return dates
}

// DeterministicUUID returns a valid UUID string, deriving UUIDv5 when raw is not already a UUID.
func DeterministicUUID(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if u, err := uuid.Parse(trimmed); err == nil {
		return u.String()
	}
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("labbank-s6:"+trimmed)).String()
}

// OptionalUUID returns a pointer to a deterministic UUID, or nil when raw is blank.
func OptionalUUID(raw string) *string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	id := DeterministicUUID(trimmed)
	return &id
}

// NormalizeScope normalizes a reconciliation scope, defaulting empty to ALL.
func NormalizeScope(scope string) string {
	switch strings.ToUpper(strings.TrimSpace(scope)) {
	case "", ScopeAll:
		return ScopeAll
	case ScopeInternal:
		return ScopeInternal
	case ScopeSatna:
		return ScopeSatna
	case ScopePaya:
		return ScopePaya
	default:
		return strings.ToUpper(strings.TrimSpace(scope))
	}
}

// normalizeChannel maps provider channel aliases onto S6 scopes (RTGS -> SATNA, ACH -> PAYA).
func normalizeChannel(ch string) string {
	switch strings.ToUpper(strings.TrimSpace(ch)) {
	case "SATNA", "RTGS":
		return ScopeSatna
	case "PAYA", "ACH":
		return ScopePaya
	default:
		return strings.ToUpper(strings.TrimSpace(ch))
	}
}

type statusKind int

const (
	statusUnknown statusKind = iota
	statusSettled
	statusFailed
	statusPending
)

func classifyS3Status(status string) statusKind {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "SETTLED", "COMPLETED":
		return statusSettled
	case "FAILED", "REJECTED", "HOLD_FAILED", "RISK_REJECTED", "REVERSED":
		return statusFailed
	case "PENDING", "RISK_CHECKING", "RISK_APPROVED", "RISK_MANUAL_REVIEW",
		"HOLDING", "FUNDS_RESERVED", "CLEARING", "EXECUTING", "COMPENSATING":
		return statusPending
	default:
		return statusUnknown
	}
}

func classifyS5Status(status string) statusKind {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "SETTLED", "SETTLED_CONFIRMED", "SUCCESS":
		return statusSettled
	case "FAILED", "REJECTED", "RETURNED":
		return statusFailed
	case "PENDING", "ACCEPTED", "PROCESSING":
		return statusPending
	default:
		return statusUnknown
	}
}

func accountFromEntry(e clients.JournalEntryDto) *string {
	for _, line := range e.Lines {
		if strings.TrimSpace(line.AccountID) != "" {
			return OptionalUUID(line.AccountID)
		}
	}
	return nil
}

func isWithinGrace(eventTime time.Time, opts ReconcileOptions) bool {
	if opts.GracePeriod <= 0 || opts.ToTime.IsZero() || eventTime.IsZero() {
		return false
	}
	if opts.ToTime.Sub(eventTime) >= opts.GracePeriod {
		return false
	}
	return opts.Now.IsZero() || opts.Now.Before(opts.ToTime.Add(opts.GracePeriod))
}

func isStale(createdAt time.Time, opts ReconcileOptions) bool {
	if opts.StaleThreshold <= 0 || createdAt.IsZero() || opts.Now.IsZero() {
		return false
	}
	return opts.Now.Sub(createdAt) > opts.StaleThreshold
}

func isTransferEntry(entryType string) bool {
	return entryType == "TRANSFER_INTERNAL" || entryType == "TRANSFER_EXTERNAL"
}

func inPrimaryWindow(eventTime, from, to time.Time) bool {
	if from.IsZero() && to.IsZero() {
		return true
	}
	if eventTime.IsZero() {
		return true
	}
	if !from.IsZero() && eventTime.Before(from) {
		return false
	}
	if !to.IsZero() && !eventTime.Before(to) {
		return false
	}
	return true
}

func currencyOrIRR(cur string) string {
	if trimmed := strings.TrimSpace(cur); trimmed != "" {
		return trimmed
	}
	return "IRR"
}

// ReconcileRecords compares S2 ledger entries, S3 transfers, and S5 settlement report items.
// Unknown statuses are always reported as STATUS_CONFLICT (never silently counted as matched).
// Unknown account IDs are left nil (never replaced with a placeholder account UUID).
func ReconcileRecords(
	entries []clients.JournalEntryDto,
	s2OK bool,
	transfers []clients.TransferDto,
	s3OK bool,
	settlement *clients.SettlementReportResponse,
	s5OK bool,
	opts ReconcileOptions,
) ReconciliationOutcome {
	scope := NormalizeScope(opts.Scope)
	outcome := ReconciliationOutcome{
		Status: "COMPLETED",
		Scope:  scope,
	}

	if !s2OK {
		outcome.MissingSources = append(outcome.MissingSources, "S2-LDG")
	}
	if !s3OK {
		outcome.MissingSources = append(outcome.MissingSources, "S3-PAY")
	}
	if scope != ScopeInternal && !s5OK {
		outcome.MissingSources = append(outcome.MissingSources, "S5-STL")
	}
	if len(outcome.MissingSources) > 0 {
		outcome.Status = "PARTIAL"
		outcome.ErrorMessage = fmt.Sprintf("Partial reconciliation: unavailable upstream(s): %s",
			strings.Join(outcome.MissingSources, ", "))
	}

	// Build channel map from S3 and S5 to honor SATNA/PAYA scopes consistently.
	knownChannel := make(map[string]string)
	transferByRef := make(map[string]clients.TransferDto, len(transfers))
	for _, tr := range transfers {
		if ch := normalizeChannel(tr.Channel); ch != "" {
			knownChannel[tr.ID] = ch
		}
		transferByRef[tr.ID] = tr
	}

	stlByRef := make(map[string]clients.SettlementTransactionItem)
	if settlement != nil {
		for _, tx := range settlement.Transactions {
			ref := tx.TransferID
			if ref == "" {
				ref = tx.TransactionReference
			}
			if ch := normalizeChannel(tx.Channel); ch != "" {
				knownChannel[ref] = ch
			}
			if scope == ScopeInternal {
				continue
			}
			if (scope == ScopeSatna || scope == ScopePaya) && normalizeChannel(tx.Channel) != scope {
				continue
			}
			stlByRef[ref] = tx
		}
	}

	// Filter S3 transfers by scope.
	scopedTransfers := make(map[string]clients.TransferDto, len(transfers))
	for _, tr := range transfers {
		isInternal := tr.IsInternal || tr.Type == "INTERNAL"
		if scope == ScopeInternal && !isInternal {
			continue
		}
		if scope == ScopeSatna || scope == ScopePaya {
			if isInternal {
				continue
			}
			if ch := knownChannel[tr.ID]; ch != "" && ch != scope {
				continue
			}
		}
		scopedTransfers[tr.ID] = tr
	}

	// Index S2 entries by reference_id (fallback to entry ID) and detect duplicate postings.
	ledgerByRef := make(map[string]clients.JournalEntryDto, len(entries))
	// An entry is reversed when S2 flags it or a fetched REVERSAL points at it.
	reversedIDs := make(map[string]bool)
	for _, e := range entries {
		if e.ReversesEntryID != nil {
			reversedIDs[*e.ReversesEntryID] = true
		}
	}
	isReversed := func(e clients.JournalEntryDto) bool { return e.IsReversed || reversedIDs[e.ID] }
	// REVERSAL entries that do not name their original reverse the whole reference.
	unlinkedReversal := make(map[string]map[string]bool) // ref -> reversal entry ids
	type postingKey struct{ ref, entryType string }
	postings := make(map[postingKey][]clients.JournalEntryDto)
	seenEntryIDs := make(map[string]bool, len(entries))

	for _, e := range entries {
		if seenEntryIDs[e.ID] {
			continue
		}
		seenEntryIDs[e.ID] = true
		ref := e.ID
		if e.ReferenceID != nil && *e.ReferenceID != "" {
			ref = *e.ReferenceID
		}
		if e.EntryType == "REVERSAL" && e.ReversesEntryID == nil {
			if unlinkedReversal[ref] == nil {
				unlinkedReversal[ref] = make(map[string]bool)
			}
			unlinkedReversal[ref][e.ID] = true
		}
		if !isTransferEntry(e.EntryType) {
			continue
		}
		if scope == ScopeInternal && e.EntryType != "TRANSFER_INTERNAL" {
			continue
		}
		if scope == ScopeSatna || scope == ScopePaya {
			if e.EntryType != "TRANSFER_EXTERNAL" {
				continue
			}
			if ch := knownChannel[ref]; ch != "" && ch != scope {
				continue
			}
		}
		k := postingKey{ref, e.EntryType}
		if !isReversed(e) {
			postings[k] = append(postings[k], e)
		}
		// Prefer a live posting over a reversed one.
		if cur, ok := ledgerByRef[ref]; !ok || (isReversed(cur) && !isReversed(e)) {
			ledgerByRef[ref] = e
		}
	}

	// True when no live posting is left for the reference: every posting is reversed by
	// link or flag, or there are at least as many unlinked reversals as live postings.
	fullyReversed := func(ref string) bool {
		e, ok := ledgerByRef[ref]
		if ok && isReversed(e) {
			return true
		}
		n := len(unlinkedReversal[ref])
		if n == 0 {
			return false
		}
		live := make(map[string]bool)
		for k, list := range postings {
			if k.ref != ref {
				continue
			}
			for _, p := range list {
				live[p.ID] = true
			}
		}
		return n >= len(live)
	}

	suspect := make(map[string]bool)
	deferred := make(map[string]bool)
	countedExtra := make(map[string]bool)
	seenDiscrepancies := make(map[string]bool)
	markDeferred := func(ref string) {
		if !deferred[ref] {
			deferred[ref] = true
			outcome.DeferredCount++
		}
	}
	countExtra := func(ref string) {
		if !countedExtra[ref] {
			countedExtra[ref] = true
			outcome.TotalChecked++
		}
	}
	addDiscrepancy := func(d DetectedDiscrepancy) {
		dedupKey := d.ReferenceID + "|" + d.DiscrepancyType
		if seenDiscrepancies[dedupKey] {
			return
		}
		seenDiscrepancies[dedupKey] = true
		d.Currency = currencyOrIRR(d.Currency)
		outcome.Discrepancies = append(outcome.Discrepancies, d)
	}

	// 1. Duplicate postings in S2 (report if any posting in the group is inside the primary window).
	if s2OK {
		for k, group := range postings {
			if len(group) < 2 {
				continue
			}
			inWin := false
			for _, e := range group {
				if inPrimaryWindow(e.PostedAt, opts.FromTime, opts.ToTime) {
					inWin = true
					break
				}
			}
			if !inWin {
				continue
			}
			suspect[k.ref] = true
			first := ledgerByRef[k.ref]
			dup := group[0]
			var sum int64
			for _, e := range group {
				sum += e.TotalAmount
				if e.PostedAt.After(dup.PostedAt) || (e.PostedAt.Equal(dup.PostedAt) && e.EntryNumber > dup.EntryNumber) {
					dup = e
				}
			}
			entryID := DeterministicUUID(dup.ID)
			addDiscrepancy(DetectedDiscrepancy{
				AccountID:        accountFromEntry(first),
				ReferenceID:      DeterministicUUID(k.ref),
				EntryID:          &entryID,
				DiscrepancyType:  DiscDuplicateEntry,
				ExpectedAmount:   first.TotalAmount,
				ActualAmount:     sum,
				DifferenceAmount: first.TotalAmount - sum,
				Currency:         "IRR",
				Description:      fmt.Sprintf("Reference %s is posted %d times in S2 ledger as %s (total %d IRR)", k.ref, len(group), k.entryType, sum),
			})
		}
	}

	// 2. S2 vs S3 cross-checks.
	// Lookup maps hold all padded rows; only records inside the primary window are evaluated/counted.
	if s2OK && s3OK {
		for ref, entry := range ledgerByRef {
			if !inPrimaryWindow(entry.PostedAt, opts.FromTime, opts.ToTime) {
				continue
			}
			tr, inS3 := scopedTransfers[ref]
			if !inS3 {
				if _, existsUnscoped := transferByRef[ref]; existsUnscoped {
					continue
				}
				if fullyReversed(ref) {
					continue
				}
				if isWithinGrace(entry.PostedAt, opts) {
					markDeferred(ref)
					continue
				}
				suspect[ref] = true
				entryID := DeterministicUUID(entry.ID)
				addDiscrepancy(DetectedDiscrepancy{
					AccountID:        accountFromEntry(entry),
					ReferenceID:      DeterministicUUID(ref),
					EntryID:          &entryID,
					DiscrepancyType:  DiscMissingInPayment,
					ExpectedAmount:   entry.TotalAmount,
					ActualAmount:     0,
					DifferenceAmount: entry.TotalAmount,
					Currency:         "IRR",
					Description:      fmt.Sprintf("Ledger entry %s (%d IRR) is missing from S3 payment records", ref, entry.TotalAmount),
				})
				continue
			}

			entryID := DeterministicUUID(entry.ID)
			acct := accountFromEntry(entry)
			if acct == nil {
				acct = OptionalUUID(tr.SourceAccountID)
			}
			if fullyReversed(ref) {
				// The money is back: only a transfer S3 still calls settled conflicts.
				if classifyS3Status(tr.Status) == statusSettled {
					suspect[ref] = true
					addDiscrepancy(DetectedDiscrepancy{
						AccountID:        acct,
						ReferenceID:      DeterministicUUID(ref),
						DiscrepancyType:  DiscStatusConflict,
						ExpectedAmount:   tr.Amount.Amount,
						ActualAmount:     0,
						DifferenceAmount: tr.Amount.Amount,
						Currency:         currencyOrIRR(tr.Amount.Currency),
						Description:      fmt.Sprintf("Transfer %s is %s in S3 payment but its S2 ledger posting was reversed", ref, tr.Status),
					})
				}
				continue
			}
			switch classifyS3Status(tr.Status) {
			case statusSettled:
				if entry.TotalAmount != tr.Amount.Amount {
					suspect[ref] = true
					addDiscrepancy(DetectedDiscrepancy{
						AccountID:        acct,
						ReferenceID:      DeterministicUUID(ref),
						EntryID:          &entryID,
						DiscrepancyType:  DiscAmountMismatch,
						ExpectedAmount:   entry.TotalAmount,
						ActualAmount:     tr.Amount.Amount,
						DifferenceAmount: entry.TotalAmount - tr.Amount.Amount,
						Currency:         currencyOrIRR(tr.Amount.Currency),
						Description:      fmt.Sprintf("Amount mismatch for %s: S2 ledger=%d IRR vs S3 payment=%d IRR", ref, entry.TotalAmount, tr.Amount.Amount),
					})
				}
			case statusFailed:
				suspect[ref] = true
				addDiscrepancy(DetectedDiscrepancy{
					AccountID:        acct,
					ReferenceID:      DeterministicUUID(ref),
					EntryID:          &entryID,
					DiscrepancyType:  DiscStatusConflict,
					ExpectedAmount:   0,
					ActualAmount:     entry.TotalAmount,
					DifferenceAmount: -entry.TotalAmount,
					Currency:         "IRR",
					Description:      fmt.Sprintf("Transfer %s is %s in S3 payment but posted in S2 ledger (%d IRR)", ref, tr.Status, entry.TotalAmount),
				})
			case statusPending:
				if isWithinGrace(entry.PostedAt, opts) {
					markDeferred(ref)
				} else {
					suspect[ref] = true
					addDiscrepancy(DetectedDiscrepancy{
						AccountID:        acct,
						ReferenceID:      DeterministicUUID(ref),
						EntryID:          &entryID,
						DiscrepancyType:  DiscStatusConflict,
						ExpectedAmount:   entry.TotalAmount,
						ActualAmount:     tr.Amount.Amount,
						DifferenceAmount: entry.TotalAmount - tr.Amount.Amount,
						Currency:         currencyOrIRR(tr.Amount.Currency),
						Description:      fmt.Sprintf("Transfer %s is still %s in S3 payment but posted in S2 ledger", ref, tr.Status),
					})
				}
			default: // statusUnknown
				suspect[ref] = true
				addDiscrepancy(DetectedDiscrepancy{
					AccountID:        acct,
					ReferenceID:      DeterministicUUID(ref),
					EntryID:          &entryID,
					DiscrepancyType:  DiscStatusConflict,
					ExpectedAmount:   entry.TotalAmount,
					ActualAmount:     tr.Amount.Amount,
					DifferenceAmount: entry.TotalAmount - tr.Amount.Amount,
					Currency:         currencyOrIRR(tr.Amount.Currency),
					Description:      fmt.Sprintf("Transfer %s has unknown status %q in S3 payment", ref, tr.Status),
				})
			}
		}

		// S3 transfers missing from S2.
		for ref, tr := range scopedTransfers {
			if _, inS2 := ledgerByRef[ref]; inS2 {
				continue
			}
			switch classifyS3Status(tr.Status) {
			case statusSettled:
				if !inPrimaryWindow(tr.CreatedAt, opts.FromTime, opts.ToTime) {
					continue
				}
				if isWithinGrace(tr.CreatedAt, opts) {
					markDeferred(ref)
					countExtra(ref)
					continue
				}
				countExtra(ref)
				suspect[ref] = true
				addDiscrepancy(DetectedDiscrepancy{
					AccountID:        OptionalUUID(tr.SourceAccountID),
					ReferenceID:      DeterministicUUID(ref),
					DiscrepancyType:  DiscMissingInLedger,
					ExpectedAmount:   tr.Amount.Amount,
					ActualAmount:     0,
					DifferenceAmount: tr.Amount.Amount,
					Currency:         currencyOrIRR(tr.Amount.Currency),
					Description:      fmt.Sprintf("Transfer %s is %s in S3 payment (%d IRR) but missing in S2 ledger", ref, tr.Status, tr.Amount.Amount),
				})
			case statusUnknown:
				if !inPrimaryWindow(tr.CreatedAt, opts.FromTime, opts.ToTime) {
					continue
				}
				countExtra(ref)
				suspect[ref] = true
				addDiscrepancy(DetectedDiscrepancy{
					AccountID:        OptionalUUID(tr.SourceAccountID),
					ReferenceID:      DeterministicUUID(ref),
					DiscrepancyType:  DiscStatusConflict,
					ExpectedAmount:   tr.Amount.Amount,
					ActualAmount:     0,
					DifferenceAmount: tr.Amount.Amount,
					Currency:         currencyOrIRR(tr.Amount.Currency),
					Description:      fmt.Sprintf("Transfer %s has unknown status %q in S3 payment and is missing in S2 ledger", ref, tr.Status),
				})
			case statusPending:
				// Evaluated across the full lookback so transfers created before fromTime that later go stale are caught.
				if isStale(tr.CreatedAt, opts) {
					countExtra(ref)
					suspect[ref] = true
					addDiscrepancy(DetectedDiscrepancy{
						AccountID:        OptionalUUID(tr.SourceAccountID),
						ReferenceID:      DeterministicUUID(ref),
						DiscrepancyType:  DiscStaleTransfer,
						ExpectedAmount:   tr.Amount.Amount,
						ActualAmount:     0,
						DifferenceAmount: tr.Amount.Amount,
						Currency:         currencyOrIRR(tr.Amount.Currency),
						Description:      fmt.Sprintf("Transfer %s has been stuck in S3 status %s since %s", ref, tr.Status, tr.CreatedAt.UTC().Format(time.RFC3339)),
					})
				}
			}
		}
	}

	// 3. S2 vs S5 cross-checks (skipped when scope is INTERNAL).
	if s2OK && s5OK && settlement != nil && scope != ScopeInternal {
		for ref, entry := range ledgerByRef {
			if !inPrimaryWindow(entry.PostedAt, opts.FromTime, opts.ToTime) {
				continue
			}
			stlTx, inS5 := stlByRef[ref]
			if !inS5 {
				if entry.EntryType == "TRANSFER_EXTERNAL" && !fullyReversed(ref) {
					if isWithinGrace(entry.PostedAt, opts) {
						markDeferred(ref)
						continue
					}
					suspect[ref] = true
					entryID := DeterministicUUID(entry.ID)
					addDiscrepancy(DetectedDiscrepancy{
						AccountID:        accountFromEntry(entry),
						ReferenceID:      DeterministicUUID(ref),
						EntryID:          &entryID,
						DiscrepancyType:  DiscMissingInSettlement,
						ExpectedAmount:   entry.TotalAmount,
						ActualAmount:     0,
						DifferenceAmount: entry.TotalAmount,
						Currency:         "IRR",
						Description:      fmt.Sprintf("External transfer %s present in S2 ledger (%d IRR) but missing in S5 settlement report", ref, entry.TotalAmount),
					})
				}
				continue
			}

			entryID := DeterministicUUID(entry.ID)
			acct := accountFromEntry(entry)
			if acct == nil {
				acct = OptionalUUID(stlTx.AccountID)
			}
			if fullyReversed(ref) {
				if classifyS5Status(stlTx.Status) == statusSettled {
					suspect[ref] = true
					addDiscrepancy(DetectedDiscrepancy{
						AccountID:        acct,
						ReferenceID:      DeterministicUUID(ref),
						DiscrepancyType:  DiscStatusConflict,
						ExpectedAmount:   stlTx.Amount.Amount,
						ActualAmount:     0,
						DifferenceAmount: stlTx.Amount.Amount,
						Currency:         currencyOrIRR(stlTx.Amount.Currency),
						Description:      fmt.Sprintf("Transfer %s is settled in S5 but its S2 ledger posting was reversed", ref),
					})
				}
				continue
			}
			switch classifyS5Status(stlTx.Status) {
			case statusSettled:
				if entry.TotalAmount != stlTx.Amount.Amount {
					suspect[ref] = true
					addDiscrepancy(DetectedDiscrepancy{
						AccountID:        acct,
						ReferenceID:      DeterministicUUID(ref),
						EntryID:          &entryID,
						DiscrepancyType:  DiscAmountMismatch,
						ExpectedAmount:   entry.TotalAmount,
						ActualAmount:     stlTx.Amount.Amount,
						DifferenceAmount: entry.TotalAmount - stlTx.Amount.Amount,
						Currency:         currencyOrIRR(stlTx.Amount.Currency),
						Description:      fmt.Sprintf("Amount mismatch for %s: S2 ledger=%d IRR vs S5 settlement=%d IRR", ref, entry.TotalAmount, stlTx.Amount.Amount),
					})
				}
			case statusFailed:
				if !fullyReversed(ref) {
					suspect[ref] = true
					addDiscrepancy(DetectedDiscrepancy{
						AccountID:        acct,
						ReferenceID:      DeterministicUUID(ref),
						EntryID:          &entryID,
						DiscrepancyType:  DiscStatusConflict,
						ExpectedAmount:   entry.TotalAmount,
						ActualAmount:     0,
						DifferenceAmount: entry.TotalAmount,
						Currency:         "IRR",
						Description:      fmt.Sprintf("Status conflict for %s: posted in S2 ledger but %s in S5 settlement", ref, stlTx.Status),
					})
				}
			case statusPending:
				if isWithinGrace(entry.PostedAt, opts) {
					markDeferred(ref)
				} else {
					suspect[ref] = true
					addDiscrepancy(DetectedDiscrepancy{
						AccountID:        acct,
						ReferenceID:      DeterministicUUID(ref),
						EntryID:          &entryID,
						DiscrepancyType:  DiscStatusConflict,
						ExpectedAmount:   entry.TotalAmount,
						ActualAmount:     stlTx.Amount.Amount,
						DifferenceAmount: entry.TotalAmount - stlTx.Amount.Amount,
						Currency:         currencyOrIRR(stlTx.Amount.Currency),
						Description:      fmt.Sprintf("Status conflict for %s: posted in S2 ledger but still %s in S5 settlement", ref, stlTx.Status),
					})
				}
			default: // statusUnknown
				suspect[ref] = true
				addDiscrepancy(DetectedDiscrepancy{
					AccountID:        acct,
					ReferenceID:      DeterministicUUID(ref),
					EntryID:          &entryID,
					DiscrepancyType:  DiscStatusConflict,
					ExpectedAmount:   entry.TotalAmount,
					ActualAmount:     stlTx.Amount.Amount,
					DifferenceAmount: entry.TotalAmount - stlTx.Amount.Amount,
					Currency:         currencyOrIRR(stlTx.Amount.Currency),
					Description:      fmt.Sprintf("Status conflict for %s: unknown S5 settlement status %q", ref, stlTx.Status),
				})
			}
		}

		// S5 transactions missing from S2 ledger.
		for ref, stlTx := range stlByRef {
			if _, inS2 := ledgerByRef[ref]; inS2 {
				continue
			}
			if !inPrimaryWindow(stlTx.SettledAt, opts.FromTime, opts.ToTime) {
				continue
			}
			switch classifyS5Status(stlTx.Status) {
			case statusSettled:
				if isWithinGrace(stlTx.SettledAt, opts) {
					markDeferred(ref)
					countExtra(ref)
					continue
				}
				countExtra(ref)
				suspect[ref] = true
				addDiscrepancy(DetectedDiscrepancy{
					AccountID:        OptionalUUID(stlTx.AccountID),
					ReferenceID:      DeterministicUUID(ref),
					DiscrepancyType:  DiscMissingInLedger,
					ExpectedAmount:   0,
					ActualAmount:     stlTx.Amount.Amount,
					DifferenceAmount: -stlTx.Amount.Amount,
					Currency:         currencyOrIRR(stlTx.Amount.Currency),
					Description:      fmt.Sprintf("Settlement transaction %s (%d IRR) is %s in S5 but missing in S2 ledger", ref, stlTx.Amount.Amount, stlTx.Status),
				})
			case statusUnknown:
				countExtra(ref)
				suspect[ref] = true
				addDiscrepancy(DetectedDiscrepancy{
					AccountID:        OptionalUUID(stlTx.AccountID),
					ReferenceID:      DeterministicUUID(ref),
					DiscrepancyType:  DiscStatusConflict,
					ExpectedAmount:   0,
					ActualAmount:     stlTx.Amount.Amount,
					DifferenceAmount: -stlTx.Amount.Amount,
					Currency:         currencyOrIRR(stlTx.Amount.Currency),
					Description:      fmt.Sprintf("Settlement transaction %s has unknown S5 status %q and is missing in S2 ledger", ref, stlTx.Status),
				})
			}
		}
	}

	// 4. Final counts: only primary-window transfers checked across all required healthy sources, neither suspect nor deferred, match.
	if s2OK && s3OK {
		for ref, entry := range ledgerByRef {
			if !inPrimaryWindow(entry.PostedAt, opts.FromTime, opts.ToTime) {
				continue
			}
			if entry.EntryType == "TRANSFER_EXTERNAL" && scope != ScopeInternal && !s5OK {
				continue // cannot verify external transfer without S5
			}
			if deferred[ref] {
				outcome.TotalChecked++
				continue
			}
			outcome.TotalChecked++
			// A reversed posting moved no money, so it is neither reconciled nor a reference
			// that may auto-resolve an exception.
			if !suspect[ref] && !fullyReversed(ref) {
				outcome.MatchedCount++
				outcome.TotalAmountReconciled += entry.TotalAmount
				outcome.MatchedReferences = append(outcome.MatchedReferences, DeterministicUUID(ref))
			}
		}
	}

	outcome.DiscrepancyCount = len(outcome.Discrepancies)
	return outcome
}
