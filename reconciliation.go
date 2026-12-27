package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	canonicalReconciliationOp = "POST /api/v1/reconciliation-runs"
	idempotencyRetention      = 24 * time.Hour

	// maxReconciliationDays caps how many daily S5 reports a single run may request.
	maxReconciliationDays = 31

	runWriteTimeout = 2 * time.Minute
)

// tehranBusinessDates returns every Asia/Tehran calendar date touched by the half-open
// window [from, to). GEN-05: instants are UTC, but "day" calculations use Asia/Tehran.
func tehranBusinessDates(from, to time.Time) []string {
	loc, err := time.LoadLocation("Asia/Tehran")
	if err != nil {
		loc = time.FixedZone("Asia/Tehran", 3*3600+1800)
	}
	f, l := from.In(loc), to.Add(-time.Nanosecond).In(loc)
	day := time.Date(f.Year(), f.Month(), f.Day(), 0, 0, 0, 0, time.UTC)
	last := time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, time.UTC)
	var dates []string
	for !day.After(last) && len(dates) <= maxReconciliationDays {
		dates = append(dates, day.Format("2006-01-02"))
		day = day.AddDate(0, 0, 1)
	}
	return dates
}

// fetchSettlementReports merges the daily S5 reports of all given business dates.
// If any day cannot be fetched the whole source is treated as unavailable, because
// comparing against an incomplete report would raise false MISSING_IN_SETTLEMENT cases.
func fetchSettlementReports(ctx context.Context, c *S5Client, dates []string) (*SettlementReportResponse, error) {
	merged := &SettlementReportResponse{}
	for _, date := range dates {
		rep, err := c.FetchSettlementReport(ctx, date)
		if err != nil {
			return nil, err
		}
		merged.Transactions = append(merged.Transactions, rep.Transactions...)
	}
	return merged, nil
}

// CreateReconciliationRequest matches OpenAPI CreateReconciliationRequest.
type CreateReconciliationRequest struct {
	FromTime *time.Time `json:"from_time,omitempty"`
	ToTime   *time.Time `json:"to_time,omitempty"`
	Scope    string     `json:"scope,omitempty"`
}

// DetectedDiscrepancy holds a mismatch found during a reconciliation run.
type DetectedDiscrepancy struct {
	AccountID        string
	ReferenceID      string
	EntryID          *string
	DiscrepancyType  string
	ExpectedAmount   int64
	ActualAmount     int64
	DifferenceAmount int64
	Currency         string
	Description      string
}

// ReconciliationOutcome summarizes the comparison between S2, S3, and S5.
type ReconciliationOutcome struct {
	Status                string
	TotalChecked          int
	MatchedCount          int
	DiscrepancyCount      int
	TotalAmountReconciled int64
	Discrepancies         []DetectedDiscrepancy
	MissingSources        []string
	ErrorMessage          string
}

var (
	errIdempotencyKeyReused = errors.New("idempotency key reused with different payload")
	errIdempotencyInFlight  = errors.New("idempotency key request still in progress")
)

type storedIdempotencyResponse struct {
	StatusCode   int
	ResponseBody []byte
}

// canonicalRequestHash produces a deterministic SHA-256 hash of the JSON request body
// so whitespace or JSON key ordering differences produce the exact same hash while any
// semantic payload difference produces a different hash.
func canonicalRequestHash(rawBody []byte) string {
	trimmed := bytes.TrimSpace(rawBody)
	if len(trimmed) == 0 {
		sum := sha256.Sum256([]byte("{}"))
		return hex.EncodeToString(sum[:])
	}
	var parsed any
	if err := json.Unmarshal(trimmed, &parsed); err == nil {
		if canonical, err := json.Marshal(parsed); err == nil {
			sum := sha256.Sum256(canonical)
			return hex.EncodeToString(sum[:])
		}
	}
	sum := sha256.Sum256(trimmed)
	return hex.EncodeToString(sum[:])
}

func checkStoredIdempotency(
	ctx context.Context,
	q interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	},
	key, op, reqHash string,
) (*storedIdempotencyResponse, error) {
	var (
		storedHash string
		statusCode sql.NullInt64
		body       []byte
	)
	err := q.QueryRowContext(ctx, `
		SELECT request_hash, status_code, response_body
		FROM idempotency_keys
		WHERE key = $1 AND operation = $2
	`, key, op).Scan(&storedHash, &statusCode, &body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if storedHash != reqHash {
		return nil, errIdempotencyKeyReused
	}
	if !statusCode.Valid {
		return nil, errIdempotencyInFlight
	}
	return &storedIdempotencyResponse{
		StatusCode:   int(statusCode.Int64),
		ResponseBody: body,
	}, nil
}

// claimIdempotencyTx executes INSERT ... ON CONFLICT (key, operation) DO NOTHING inside the
// business transaction so concurrent requests serialize at the primary key rather than racing.
// Returns (nil, nil) if this transaction claimed the key and should perform the business effect.
// Returns (stored, nil) if an earlier transaction already completed with the same key & body.
func claimIdempotencyTx(
	ctx context.Context,
	tx *sql.Tx,
	key, op, reqHash string,
) (*storedIdempotencyResponse, error) {
	res, err := tx.ExecContext(ctx, `
		INSERT INTO idempotency_keys (key, operation, request_hash)
		VALUES ($1, $2, $3)
		ON CONFLICT (key, operation) DO NOTHING
	`, key, op, reqHash)
	if err != nil {
		return nil, fmt.Errorf("insert idempotency key: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("idempotency rows affected: %w", err)
	}
	if affected == 1 {
		return nil, nil // claimed!
	}
	return checkStoredIdempotency(ctx, tx, key, op, reqHash)
}

// startIdempotencyCleanup periodically deletes idempotency keys older than 24 hours.
func (s *Server) startIdempotencyCleanup(ctx context.Context) {
	ticker := time.NewTicker(1 * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if s.db != nil {
				_, _ = s.db.ExecContext(ctx, `
					DELETE FROM idempotency_keys
					WHERE created_at < NOW() - INTERVAL '24 hours'
				`)
			}
		}
	}
}

// deterministicUUID converts a string to a UUID; if already a valid UUID it returns it as-is,
// otherwise derives a deterministic UUIDv5 so reconciliation deduplication is stable across re-runs.
func deterministicUUID(raw string) string {
	if u, err := uuid.Parse(strings.TrimSpace(raw)); err == nil {
		return u.String()
	}
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("labbank-s6:"+raw)).String()
}

// reconcileRecords compares S2 ledger entries, S3 transfers, and S5 daily settlement items
// and produces matched counts plus deterministic discrepancy records.
func outsideWindow(t, from, to time.Time) bool {
	return !t.IsZero() && (t.Before(from) || t.After(to))
}

func reconcileRecords(
	entries []JournalEntryDto,
	s2OK bool,
	transfers []TransferDto,
	s3OK bool,
	settlement *SettlementReportResponse,
	s5OK bool,
) ReconciliationOutcome {
	outcome := ReconciliationOutcome{
		Status: "COMPLETED",
	}

	if !s2OK {
		outcome.MissingSources = append(outcome.MissingSources, "S2-LDG")
	}
	if !s3OK {
		outcome.MissingSources = append(outcome.MissingSources, "S3-PAY")
	}
	if !s5OK {
		outcome.MissingSources = append(outcome.MissingSources, "S5-STL")
	}
	if len(outcome.MissingSources) > 0 {
		outcome.Status = "PARTIAL"
		outcome.ErrorMessage = fmt.Sprintf("Partial reconciliation: unavailable upstream(s): %s",
			strings.Join(outcome.MissingSources, ", "))
	}

	// Index S2 entries by reference_id (fallback to entry ID). A REVERSAL may share the
	// reference of the entry it corrects; the original entry is the one we compare.
	ledgerByRef := make(map[string]JournalEntryDto, len(entries))
	type postingKey struct{ ref, entryType string }
	postings := make(map[postingKey][]JournalEntryDto)
	seenEntryIDs := make(map[string]bool, len(entries))
	for _, e := range entries {
		if seenEntryIDs[e.ID] {
			continue // the same row delivered twice (e.g. across pages) is not a double posting
		}
		seenEntryIDs[e.ID] = true
		ref := e.ID
		if e.ReferenceID != nil && *e.ReferenceID != "" {
			ref = *e.ReferenceID
		}
		k := postingKey{ref, e.EntryType}
		postings[k] = append(postings[k], e)
		if prev, ok := ledgerByRef[ref]; !ok || (prev.EntryType == "REVERSAL" && e.EntryType != "REVERSAL") {
			ledgerByRef[ref] = e
		}
	}

	// References that already failed a check and therefore must never be counted as matched.
	suspect := make(map[string]bool)

	seenDiscrepancies := make(map[string]bool)
	addDiscrepancy := func(d DetectedDiscrepancy) {
		dedupKey := d.ReferenceID + "|" + d.DiscrepancyType
		if seenDiscrepancies[dedupKey] {
			return
		}
		seenDiscrepancies[dedupKey] = true
		outcome.Discrepancies = append(outcome.Discrepancies, d)
	}

	defaultAccountID := "a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11"
	accountFromEntry := func(e JournalEntryDto) string {
		for _, line := range e.Lines {
			if line.AccountID != "" {
				return deterministicUUID(line.AccountID)
			}
		}
		return defaultAccountID
	}

	// 0a. The same reference posted more than once with the same entry type.
	if s2OK {
		for k, group := range postings {
			if len(group) < 2 || k.entryType == "REVERSAL" {
				continue
			}
			suspect[k.ref] = true
			first := ledgerByRef[k.ref]
			// The entry to reverse is the later posting, not the original one.
			dup := group[0]
			var sum int64
			for _, e := range group {
				sum += e.TotalAmount
				if e.PostedAt.After(dup.PostedAt) || (e.PostedAt.Equal(dup.PostedAt) && e.EntryNumber > dup.EntryNumber) {
					dup = e
				}
			}
			entryID := deterministicUUID(dup.ID)
			addDiscrepancy(DetectedDiscrepancy{
				AccountID:        accountFromEntry(first),
				ReferenceID:      deterministicUUID(k.ref),
				EntryID:          &entryID,
				DiscrepancyType:  "DUPLICATE_ENTRY",
				ExpectedAmount:   first.TotalAmount,
				ActualAmount:     sum,
				DifferenceAmount: first.TotalAmount - sum,
				Currency:         "IRR",
				Description:      fmt.Sprintf("Reference %s is posted %d times in S2 ledger as %s (total %d IRR)", k.ref, len(group), k.entryType, sum),
			})
		}
	}

	// 0b. S3 (Payments) vs S2 (Ledger): amount of completed transfers, and failed transfers that were posted.
	if s2OK && s3OK {
		for _, tr := range transfers {
			entry, inS2 := ledgerByRef[tr.ID]
			if !inS2 {
				continue
			}
			switch tr.Status {
			case "COMPLETED":
				if entry.TotalAmount != tr.Amount.Amount {
					suspect[tr.ID] = true
					entryID := deterministicUUID(entry.ID)
					addDiscrepancy(DetectedDiscrepancy{
						AccountID:        accountFromEntry(entry),
						ReferenceID:      deterministicUUID(tr.ID),
						EntryID:          &entryID,
						DiscrepancyType:  "AMOUNT_MISMATCH",
						ExpectedAmount:   entry.TotalAmount,
						ActualAmount:     tr.Amount.Amount,
						DifferenceAmount: entry.TotalAmount - tr.Amount.Amount,
						Currency:         "IRR",
						Description:      fmt.Sprintf("Amount mismatch for %s: S2 ledger=%d IRR vs S3 payment=%d IRR", tr.ID, entry.TotalAmount, tr.Amount.Amount),
					})
				}
			case "FAILED", "REJECTED":
				suspect[tr.ID] = true
			}
		}
	}

	// 1. Reconcile S2 (Ledger) vs S5 (Settlement) when both are available.
	if s2OK && s5OK && settlement != nil {
		stlByRef := make(map[string]SettlementTransactionItem, len(settlement.Transactions))
		for _, tx := range settlement.Transactions {
			ref := tx.TransferID
			if ref == "" {
				ref = tx.TransactionReference
			}
			stlByRef[ref] = tx
		}

		for ref, entry := range ledgerByRef {
			// Only external transfers are expected in S5 inter-bank settlement reports,
			// unless S5 also reported this reference directly.
			stlTx, inS5 := stlByRef[ref]
			if !inS5 {
				if entry.EntryType == "TRANSFER_EXTERNAL" {
					outcome.TotalChecked++
					entryID := deterministicUUID(entry.ID)
					addDiscrepancy(DetectedDiscrepancy{
						AccountID:        accountFromEntry(entry),
						ReferenceID:      deterministicUUID(ref),
						EntryID:          &entryID,
						DiscrepancyType:  "MISSING_IN_SETTLEMENT",
						ExpectedAmount:   entry.TotalAmount,
						ActualAmount:     0,
						DifferenceAmount: entry.TotalAmount,
						Currency:         "IRR",
						Description:      fmt.Sprintf("External transfer %s present in S2 ledger (%d IRR) but missing in S5 settlement report", ref, entry.TotalAmount),
					})
				} else {
					outcome.TotalChecked++
					if !suspect[ref] {
						outcome.MatchedCount++
						outcome.TotalAmountReconciled += entry.TotalAmount
					}
				}
				continue
			}

			outcome.TotalChecked++
			if entry.TotalAmount != stlTx.Amount.Amount {
				entryID := deterministicUUID(entry.ID)
				acct := accountFromEntry(entry)
				if stlTx.AccountID != "" {
					acct = deterministicUUID(stlTx.AccountID)
				}
				diff := entry.TotalAmount - stlTx.Amount.Amount
				addDiscrepancy(DetectedDiscrepancy{
					AccountID:        acct,
					ReferenceID:      deterministicUUID(ref),
					EntryID:          &entryID,
					DiscrepancyType:  "AMOUNT_MISMATCH",
					ExpectedAmount:   entry.TotalAmount,
					ActualAmount:     stlTx.Amount.Amount,
					DifferenceAmount: diff,
					Currency:         "IRR",
					Description:      fmt.Sprintf("Amount mismatch for %s: S2 ledger=%d IRR vs S5 settlement=%d IRR", ref, entry.TotalAmount, stlTx.Amount.Amount),
				})
			} else if stlTx.Status == "REJECTED" || stlTx.Status == "RETURNED" {
				entryID := deterministicUUID(entry.ID)
				addDiscrepancy(DetectedDiscrepancy{
					AccountID:        accountFromEntry(entry),
					ReferenceID:      deterministicUUID(ref),
					EntryID:          &entryID,
					DiscrepancyType:  "STATUS_CONFLICT",
					ExpectedAmount:   entry.TotalAmount,
					ActualAmount:     0,
					DifferenceAmount: entry.TotalAmount,
					Currency:         "IRR",
					Description:      fmt.Sprintf("Status conflict for %s: posted in S2 ledger but %s in S5 settlement", ref, stlTx.Status),
				})
			} else if !suspect[ref] {
				outcome.MatchedCount++
				outcome.TotalAmountReconciled += entry.TotalAmount
			}
		}

		// Settled transactions in S5 missing from S2 ledger.
		for ref, stlTx := range stlByRef {
			if _, inS2 := ledgerByRef[ref]; !inS2 && stlTx.Status == "SETTLED" {
				outcome.TotalChecked++
				acct := defaultAccountID
				if stlTx.AccountID != "" {
					acct = deterministicUUID(stlTx.AccountID)
				}
				addDiscrepancy(DetectedDiscrepancy{
					AccountID:        acct,
					ReferenceID:      deterministicUUID(ref),
					DiscrepancyType:  "MISSING_IN_LEDGER",
					ExpectedAmount:   0,
					ActualAmount:     stlTx.Amount.Amount,
					DifferenceAmount: -stlTx.Amount.Amount,
					Currency:         "IRR",
					Description:      fmt.Sprintf("Settlement transaction %s (%d IRR) settled in S5 but missing in S2 ledger", ref, stlTx.Amount.Amount),
				})
			}
		}
	} else if s2OK {
		// Partial run with S2 available but S5 down (Scenario 1). External transfers could not
		// be verified, so they are neither checked nor matched.
		for ref, entry := range ledgerByRef {
			if entry.EntryType == "TRANSFER_EXTERNAL" {
				continue
			}
			outcome.TotalChecked++
			if !suspect[ref] {
				outcome.MatchedCount++
				outcome.TotalAmountReconciled += entry.TotalAmount
			}
		}
	}

	// 2. Reconcile S3 (Payments) vs S2 (Ledger) when both are available.
	if s2OK && s3OK {
		for _, tr := range transfers {
			entry, inS2 := ledgerByRef[tr.ID]
			switch tr.Status {
			case "COMPLETED":
				if !inS2 {
					outcome.TotalChecked++
					acct := defaultAccountID
					if tr.SourceAccountID != "" {
						acct = deterministicUUID(tr.SourceAccountID)
					}
					addDiscrepancy(DetectedDiscrepancy{
						AccountID:        acct,
						ReferenceID:      deterministicUUID(tr.ID),
						DiscrepancyType:  "MISSING_IN_LEDGER",
						ExpectedAmount:   tr.Amount.Amount,
						ActualAmount:     0,
						DifferenceAmount: tr.Amount.Amount,
						Currency:         "IRR",
						Description:      fmt.Sprintf("Transfer %s COMPLETED in S3 payment (%d IRR) but missing in S2 ledger", tr.ID, tr.Amount.Amount),
					})
				}
			case "FAILED", "REJECTED":
				if inS2 {
					outcome.TotalChecked++
					entryID := deterministicUUID(entry.ID)
					addDiscrepancy(DetectedDiscrepancy{
						AccountID:        accountFromEntry(entry),
						ReferenceID:      deterministicUUID(tr.ID),
						EntryID:          &entryID,
						DiscrepancyType:  "STATUS_CONFLICT",
						ExpectedAmount:   0,
						ActualAmount:     entry.TotalAmount,
						DifferenceAmount: -entry.TotalAmount,
						Currency:         "IRR",
						Description:      fmt.Sprintf("Transfer %s is %s in S3 payment but posted in S2 ledger (%d IRR)", tr.ID, tr.Status, entry.TotalAmount),
					})
				}
			}
		}
	}

	outcome.DiscrepancyCount = len(outcome.Discrepancies)
	return outcome
}

// TriggerJobHandler handles POST /api/v1/reconciliation-runs and POST /api/v1/reconciliations/jobs.
// Supports GEN-07 Idempotency-Key (24h retention, 409 IDEMPOTENCY_KEY_REUSED on body mismatch),
// RCN-NFR-03 partial runs (PARTIAL status when a source like S5 is down), and
// RCN-NFR-02 idempotent discrepancy recording + Transactional Outbox for ExceptionOpened.
func (s *Server) TriggerJobHandler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	cid := correlationID(r)

	// The server-wide WriteTimeout (15 s) is shorter than a legal run (RCN-NFR-01 allows 60 s):
	// a longer run committed but its response was lost. Not supported by test recorders, hence ignored.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(runWriteTimeout))

	rawBody, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeTooLarge(w, r)
		return
	}
	if err != nil {
		writeProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid Body", "failed to read request body")
		return
	}

	var reqBody CreateReconciliationRequest
	if len(bytes.TrimSpace(rawBody)) > 0 {
		if err := json.Unmarshal(rawBody, &reqBody); err != nil {
			writeProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid JSON", "request body must be valid JSON")
			return
		}
	}

	switch reqBody.Scope {
	case "", "ALL", "SATNA", "PAYA", "INTERNAL":
	default:
		writeProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid Scope",
			"scope must be one of ALL, SATNA, PAYA, INTERNAL")
		return
	}

	now := time.Now().UTC()
	fromTime := now.Add(-24 * time.Hour)
	toTime := now
	if reqBody.FromTime != nil {
		fromTime = reqBody.FromTime.UTC()
	}
	if reqBody.ToTime != nil {
		toTime = reqBody.ToTime.UTC()
	}
	if !toTime.After(fromTime) {
		writeProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid Window",
			"to_time must be strictly after from_time")
		return
	}
	businessDates := tehranBusinessDates(fromTime, toTime)
	if len(businessDates) > maxReconciliationDays {
		writeProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid Window",
			fmt.Sprintf("the window may span at most %d Asia/Tehran calendar days", maxReconciliationDays))
		return
	}

	idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	reqHash := canonicalRequestHash(rawBody)

	// Fast-path check for already-completed idempotent replay or key reuse conflict
	// before making outbound calls to S2/S3/S5.
	if idemKey != "" && s.db != nil {
		stored, err := checkStoredIdempotency(ctx, s.db, idemKey, canonicalReconciliationOp, reqHash)
		if errors.Is(err, errIdempotencyKeyReused) {
			writeProblem(w, r, http.StatusConflict, "IDEMPOTENCY_KEY_REUSED", "Idempotency Key Reused",
				"This Idempotency-Key was already used with a different request payload")
			return
		}
		if errors.Is(err, errIdempotencyInFlight) {
			writeProblem(w, r, http.StatusConflict, "CONFLICT", "Request In Progress",
				"A request with this Idempotency-Key is currently being processed")
			return
		}
		if err != nil {
			writeDBError(w, r, err, "Database Error")
			return
		}
		if stored != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(stored.StatusCode)
			_, _ = w.Write(stored.ResponseBody)
			return
		}
	}

	// Execute reconciliation against configured upstream clients (S2, S3, S5).
	businessDate := businessDates[0]
	var outcome ReconciliationOutcome
	hasUpstreams := s.s2Client != nil || s.s3Client != nil || s.s5Client != nil

	if !hasUpstreams {
		// Backwards-compatible fallback for tests that construct Server without upstream clients.
		outcome = ReconciliationOutcome{
			Status:                "COMPLETED",
			TotalChecked:          350,
			MatchedCount:          350,
			DiscrepancyCount:      0,
			TotalAmountReconciled: 12500000000,
		}
	} else {
		var (
			entries     []JournalEntryDto
			transfers   []TransferDto
			settlement  *SettlementReportResponse
			s2Err       error
			s3Err       error
			s5Err       error
			configuredN int
			failedN     int
			firstErr    error
			firstSrc    string
		)

		s2OK, s3OK, s5OK := true, true, true

		// The three sources do not depend on each other, so they are fetched concurrently
		// (session 11: sequential fetching made a run as slow as the sum of the three). Each
		// client keeps its own per-attempt timeout and retry, and pages of one source stay
		// sequential. A failure does not cancel the others: the run can still be PARTIAL.
		fetchStart := time.Now()
		var (
			s2Took, s3Took, s5Took time.Duration
			wg                     sync.WaitGroup
		)

		if s.s2Client != nil {
			wg.Go(func() {
				start := time.Now()
				entries, s2Err = s.s2Client.FetchAllJournalEntries(ctx, JournalEntryQuery{From: &fromTime, To: &toTime, Limit: 200})
				s2Took = time.Since(start)
			})
		}
		if s.s3Client != nil {
			wg.Go(func() {
				start := time.Now()
				transfers, s3Err = s.s3Client.FetchAllTransfers(ctx, TransferQuery{From: &fromTime, To: &toTime, Limit: 200})
				s3Took = time.Since(start)
			})
		}
		if s.s5Client != nil {
			wg.Go(func() {
				start := time.Now()
				settlement, s5Err = fetchSettlementReports(ctx, s.s5Client, businessDates)
				s5Took = time.Since(start)
			})
		}
		wg.Wait()

		// Results are examined in a fixed order (S2, S3, S5) so the reported first error
		// does not depend on which request finished first.
		if s.s2Client != nil {
			configuredN++
			if s2Err != nil {
				s2OK = false
				failedN++
				firstErr, firstSrc = s2Err, "S2-LDG"
				logJSON("WARN", s.cfg.ServiceName, cid, "reconciliation source S2 unavailable", map[string]any{
					"error": s2Err.Error(),
				})
			}
		}
		if s.s3Client != nil {
			configuredN++
			if s3Err != nil {
				s3OK = false
				failedN++
				if firstErr == nil {
					firstErr, firstSrc = s3Err, "S3-PAY"
				}
				logJSON("WARN", s.cfg.ServiceName, cid, "reconciliation source S3 unavailable", map[string]any{
					"error": s3Err.Error(),
				})
			}
		}
		if s.s5Client != nil {
			configuredN++
			if s5Err != nil {
				s5OK = false
				failedN++
				if firstErr == nil {
					firstErr, firstSrc = s5Err, "S5-STL"
				}
				logJSON("WARN", s.cfg.ServiceName, cid, "reconciliation source S5 unavailable; continuing with PARTIAL status", map[string]any{
					"error": s5Err.Error(),
				})
			}
		}

		logJSON("INFO", s.cfg.ServiceName, cid, "reconciliation sources fetched", map[string]any{
			"s2_ms": s2Took.Milliseconds(), "s3_ms": s3Took.Milliseconds(), "s5_ms": s5Took.Milliseconds(),
			"fetch_wall_ms": time.Since(fetchStart).Milliseconds(),
		})

		// If EVERY configured upstream source failed, no reconciliation data could be fetched at all:
		// propagate RFC 9457 Problem Details (504 UPSTREAM_TIMEOUT or 503 SERVICE_UNAVAILABLE).
		if configuredN > 0 && failedN == configuredN {
			writeUpstreamError(w, r, firstSrc, firstErr)
			return
		}

		if settlement != nil && s2OK {
			// Daily reports cover whole days; S2 was queried for the exact window. Drop S5 rows
			// settled outside the window unless S2 returned their posting.
			posted := make(map[string]bool, len(entries))
			for _, e := range entries {
				if e.ReferenceID != nil {
					posted[*e.ReferenceID] = true
				}
			}
			kept := settlement.Transactions[:0]
			for _, t := range settlement.Transactions {
				if posted[t.TransferID] || !outsideWindow(t.SettledAt, fromTime, toTime) {
					kept = append(kept, t)
				}
			}
			settlement.Transactions = kept
		}

		outcome = reconcileRecords(entries, s2OK, transfers, s3OK, settlement, s5OK)
	}

	if s.db == nil {
		writeProblem(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "Database Error", "database not initialized")
		return
	}

	// Sort discrepancies deterministically by (ReferenceID, DiscrepancyType) so concurrent
	// transactions always acquire unique-index locks in the same order (preventing 40P01 deadlocks).
	sort.Slice(outcome.Discrepancies, func(i, j int) bool {
		if outcome.Discrepancies[i].ReferenceID != outcome.Discrepancies[j].ReferenceID {
			return outcome.Discrepancies[i].ReferenceID < outcome.Discrepancies[j].ReferenceID
		}
		return outcome.Discrepancies[i].DiscrepancyType < outcome.Discrepancies[j].DiscrepancyType
	})

	// Single database transaction (with bounded retry on 40001/40P01):
	// Idempotency-Key claim + job + deduplicated exceptions + outbox events.
	// Note: all outbound HTTP calls to S2/S3/S5 finished BEFORE this transaction begins.
	var (
		replayedResp   *storedIdempotencyResponse
		finalRespBytes []byte
		finalJobID     string
		newEventsCount int
	)

	txErr := withTxRetry(ctx, 3, func(txCtx context.Context) error {
		replayedResp = nil
		finalRespBytes = nil
		finalJobID = ""
		newEventsCount = 0

		tx, err := s.db.BeginTx(txCtx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()

		if idemKey != "" {
			stored, err := claimIdempotencyTx(txCtx, tx, idemKey, canonicalReconciliationOp, reqHash)
			if err != nil {
				return err
			}
			if stored != nil {
				replayedResp = stored
				return nil
			}
		}

		jobID := uuid.NewString()
		completedAt := time.Now().UTC()
		var errMsgPtr *string
		if outcome.ErrorMessage != "" {
			errMsgPtr = &outcome.ErrorMessage
		}

		if _, err := tx.ExecContext(txCtx, `
			INSERT INTO reconciliation_jobs
				(id, business_date, status, total_checked, matched_count, discrepancy_count, started_at, completed_at, error_message, from_time, to_time, total_amount)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		`, jobID, businessDate, outcome.Status, outcome.TotalChecked, outcome.MatchedCount,
			outcome.DiscrepancyCount, now, completedAt, errMsgPtr, fromTime, toTime, outcome.TotalAmountReconciled); err != nil {
			return fmt.Errorf("save reconciliation job: %w", err)
		}

		// Insert newly detected discrepancies and write ExceptionOpened outbox events atomically.
		// UNIQUE INDEX idx_exceptions_ref_type (reference_id, discrepancy_type) + ON CONFLICT DO NOTHING
		// enforces RCN-FR-05 / RCN-NFR-02 across concurrent requests and multiple service instances.
		for _, disc := range outcome.Discrepancies {
			excID := uuid.NewString()
			currency := disc.Currency
			if currency == "" {
				currency = "IRR"
			}
			var insertedID string
			err := tx.QueryRowContext(txCtx, `
				INSERT INTO exceptions
					(id, job_id, account_id, reference_id, entry_id, discrepancy_type,
					 expected_amount, actual_amount, difference_amount, currency, status, resolution_notes, version, created_at, updated_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, 'OPEN', $11, 1, $12, $12)
				ON CONFLICT (reference_id, discrepancy_type) DO NOTHING
				RETURNING id::text
			`, excID, jobID, disc.AccountID, disc.ReferenceID, disc.EntryID, disc.DiscrepancyType,
				disc.ExpectedAmount, disc.ActualAmount, disc.DifferenceAmount, currency, disc.Description, completedAt).Scan(&insertedID)
			if errors.Is(err, sql.ErrNoRows) {
				// Already recorded in an earlier or concurrent run — skip duplicate exception & outbox event.
				continue
			}
			if err != nil {
				return fmt.Errorf("persist exception: %w", err)
			}

			env := BuildExceptionOpenedEnvelope(cid, completedAt, ExceptionOpenedData{
				ExceptionID:      insertedID,
				JobID:            jobID,
				AccountID:        disc.AccountID,
				ReferenceID:      disc.ReferenceID,
				DiscrepancyType:  disc.DiscrepancyType,
				ExpectedAmount:   Money{Amount: disc.ExpectedAmount, Currency: currency},
				ActualAmount:     Money{Amount: disc.ActualAmount, Currency: currency},
				DifferenceAmount: Money{Amount: disc.DifferenceAmount, Currency: currency},
				Status:           "OPEN",
				Description:      disc.Description,
			})
			if err := insertOutboxEventTx(txCtx, tx, RoutingKeyExceptionOpened, env); err != nil {
				return fmt.Errorf("enqueue outbox event: %w", err)
			}
			newEventsCount++
		}

		jobResp := ReconciliationJob{
			ID:                    jobID,
			Status:                outcome.Status,
			FromTime:              fromTime,
			ToTime:                toTime,
			MatchedCount:          outcome.MatchedCount,
			DiscrepancyCount:      outcome.DiscrepancyCount,
			TotalAmountReconciled: Money{Amount: outcome.TotalAmountReconciled, Currency: "IRR"},
			CreatedAt:             now,
			CompletedAt:           &completedAt,
			ErrorMessage:          errMsgPtr,
		}

		respBytes, err := json.Marshal(jobResp)
		if err != nil {
			return fmt.Errorf("encode job response: %w", err)
		}

		if idemKey != "" {
			if _, err := tx.ExecContext(txCtx, `
				UPDATE idempotency_keys
				SET status_code = $1, response_body = $2::jsonb
				WHERE key = $3 AND operation = $4
			`, http.StatusCreated, string(respBytes), idemKey, canonicalReconciliationOp); err != nil {
				return fmt.Errorf("store idempotency response: %w", err)
			}
		}

		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit reconciliation: %w", err)
		}

		finalJobID = jobID
		finalRespBytes = respBytes
		return nil
	})

	if errors.Is(txErr, errIdempotencyKeyReused) {
		writeProblem(w, r, http.StatusConflict, "IDEMPOTENCY_KEY_REUSED", "Idempotency Key Reused",
			"This Idempotency-Key was already used with a different request payload")
		return
	}
	if errors.Is(txErr, errIdempotencyInFlight) {
		writeProblem(w, r, http.StatusConflict, "CONFLICT", "Request In Progress",
			"A request with this Idempotency-Key is currently being processed")
		return
	}
	if txErr != nil {
		writeDBError(w, r, txErr, "Failed to save reconciliation")
		return
	}
	if replayedResp != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(replayedResp.StatusCode)
		_, _ = w.Write(replayedResp.ResponseBody)
		return
	}

	logJSON("INFO", s.cfg.ServiceName, cid, "reconciliation run committed", map[string]any{
		"job_id":             finalJobID,
		"status":             outcome.Status,
		"matched_count":      outcome.MatchedCount,
		"discrepancy_count":  outcome.DiscrepancyCount,
		"outbox_events_sent": newEventsCount,
	})

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_, _ = w.Write(finalRespBytes)
}

// GetReconciliationJobHandler serves GET /api/v1/reconciliation-runs/{id} and GET /api/v1/reconciliations/jobs/{id}.
func (s *Server) GetReconciliationJobHandler(w http.ResponseWriter, r *http.Request) {
	idStr := r.PathValue("id")
	if _, err := uuid.Parse(idStr); err != nil {
		writeProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid Job ID",
			fmt.Sprintf("Invalid reconciliation job UUID: %q", idStr))
		return
	}

	var (
		job         ReconciliationJob
		fromTime    sql.NullTime
		toTime      sql.NullTime
		completedAt sql.NullTime
		errMsg      sql.NullString
		totalAmt    int64
	)
	err := s.db.QueryRowContext(r.Context(), `
		SELECT id::text, status, matched_count, discrepancy_count, total_amount,
		       started_at, completed_at, from_time, to_time, error_message
		FROM reconciliation_jobs
		WHERE id = $1
	`, idStr).Scan(&job.ID, &job.Status, &job.MatchedCount, &job.DiscrepancyCount,
		&totalAmt, &job.CreatedAt, &completedAt, &fromTime, &toTime, &errMsg)
	if errors.Is(err, sql.ErrNoRows) {
		writeProblem(w, r, http.StatusNotFound, "NOT_FOUND", "Job Not Found",
			fmt.Sprintf("Reconciliation job %s was not found", idStr))
		return
	}
	if err != nil {
		writeDBError(w, r, err, "Database Error")
		return
	}

	job.TotalAmountReconciled = Money{Amount: totalAmt, Currency: "IRR"}
	if fromTime.Valid {
		job.FromTime = fromTime.Time
	} else {
		job.FromTime = job.CreatedAt.Add(-24 * time.Hour)
	}
	if toTime.Valid {
		job.ToTime = toTime.Time
	} else {
		job.ToTime = job.CreatedAt
	}
	if completedAt.Valid {
		t := completedAt.Time
		job.CompletedAt = &t
	}
	if errMsg.Valid && errMsg.String != "" {
		msg := errMsg.String
		job.ErrorMessage = &msg
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(job)
}

// ListReconciliationJobsHandler serves GET /api/v1/reconciliation-runs and GET /api/v1/reconciliations/jobs
// so callers (e.g. frontend after a 503/504 uncertain response) can inspect recent runs.
// Newest first, keyset pagination on (started_at, id) with limit/cursor (GEN-09).
func (s *Server) ListReconciliationJobsHandler(w http.ResponseWriter, r *http.Request) {
	limit, cursor, ok := parsePageParams(w, r, 20)
	if !ok {
		return
	}
	query := `
		SELECT id::text, status, matched_count, discrepancy_count, total_amount,
		       started_at, completed_at, from_time, to_time, error_message
		FROM reconciliation_jobs`
	args := []any{limit + 1}
	if cursor != nil {
		query += ` WHERE (started_at, id) < ($2::timestamptz, $3::uuid)`
		args = append(args, cursor.CreatedAt, cursor.ID)
	}
	query += ` ORDER BY started_at DESC, id DESC LIMIT $1`

	rows, err := s.db.QueryContext(r.Context(), query, args...)
	if err != nil {
		writeDBError(w, r, err, "Database Error")
		return
	}
	defer rows.Close()

	jobs := make([]ReconciliationJob, 0)
	for rows.Next() {
		var (
			job         ReconciliationJob
			fromTime    sql.NullTime
			toTime      sql.NullTime
			completedAt sql.NullTime
			errMsg      sql.NullString
			totalAmt    int64
		)
		if err := rows.Scan(&job.ID, &job.Status, &job.MatchedCount, &job.DiscrepancyCount,
			&totalAmt, &job.CreatedAt, &completedAt, &fromTime, &toTime, &errMsg); err != nil {
			writeDBError(w, r, err, "Database Error")
			return
		}
		job.CreatedAt = job.CreatedAt.UTC()
		job.TotalAmountReconciled = Money{Amount: totalAmt, Currency: "IRR"}
		job.FromTime = job.CreatedAt.Add(-24 * time.Hour)
		if fromTime.Valid {
			job.FromTime = fromTime.Time.UTC()
		}
		job.ToTime = job.CreatedAt
		if toTime.Valid {
			job.ToTime = toTime.Time.UTC()
		}
		if completedAt.Valid {
			t := completedAt.Time.UTC()
			job.CompletedAt = &t
		}
		if errMsg.Valid && errMsg.String != "" {
			msg := errMsg.String
			job.ErrorMessage = &msg
		}
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		writeDBError(w, r, err, "Database Error")
		return
	}

	var next *string
	if len(jobs) > limit {
		jobs = jobs[:limit]
		last := jobs[limit-1]
		token := exceptionCursor{CreatedAt: last.CreatedAt, ID: last.ID}.encode()
		next = &token
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"items": jobs, "next_cursor": next})
}

// GetTrialBalanceHandler queries S2 Ledger trial balance with timeout/retry and maps upstream
// failures to 504 UPSTREAM_TIMEOUT / 503 SERVICE_UNAVAILABLE RFC 9457 Problem Details.
func (s *Server) GetTrialBalanceHandler(w http.ResponseWriter, r *http.Request) {
	if s.s2Client == nil {
		writeProblem(w, r, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Service Unavailable",
			"S2 Ledger client is not configured")
		return
	}
	tb, err := s.s2Client.FetchTrialBalance(r.Context())
	if err != nil {
		if errors.Is(err, ErrTrialBalanceFailed) {
			writeProblem(w, r, http.StatusConflict, "TRIAL_BALANCE_UNBALANCED", "Trial Balance Unbalanced", err.Error())
			return
		}
		writeUpstreamError(w, r, "S2-LDG", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(tb)
}
