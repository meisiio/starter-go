package httpapi

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"sync"
	"time"

	"example.com/softwarelab/starter/internal/auth"
	"example.com/softwarelab/starter/internal/clients"
	"example.com/softwarelab/starter/internal/domain"
	"example.com/softwarelab/starter/internal/logging"
	"example.com/softwarelab/starter/internal/store"
	"github.com/google/uuid"
	"github.com/lib/pq"
)

const (
	canonicalReconciliationOp = "POST /api/v1/reconciliation-runs"
	runWriteTimeout           = 2 * time.Minute
)

// CreateReconciliationRequest matches OpenAPI CreateReconciliationRequest.
type CreateReconciliationRequest struct {
	FromTime *time.Time `json:"from_time,omitempty"`
	ToTime   *time.Time `json:"to_time,omitempty"`
	Scope    string     `json:"scope,omitempty"`
}

// ReconciliationJob represents a reconciliation execution job result.
type ReconciliationJob struct {
	ID                    string        `json:"id"`
	Status                string        `json:"status"`
	Scope                 string        `json:"scope"`
	FromTime              time.Time     `json:"from_time"`
	ToTime                time.Time     `json:"to_time"`
	MatchedCount          int           `json:"matched_count"`
	DiscrepancyCount      int           `json:"discrepancy_count"`
	TotalAmountReconciled clients.Money `json:"total_amount_reconciled"`
	CreatedAt             time.Time     `json:"created_at"`
	CompletedAt           *time.Time    `json:"completed_at,omitempty"`
	ErrorMessage          *string       `json:"error_message,omitempty"`
}

// fetchSettlementReports merges the daily reports. A 404 on an optional (lookback only)
// date means S5 has no report for that day.
func fetchSettlementReports(ctx context.Context, c *clients.S5Client, dates []string, optional map[string]bool) (*clients.SettlementReportResponse, error) {
	merged := &clients.SettlementReportResponse{}
	for _, date := range dates {
		rep, err := c.FetchSettlementReport(ctx, date)
		if err != nil {
			var pe *clients.ProblemError
			if optional[date] && errors.As(err, &pe) && pe.StatusCode == http.StatusNotFound {
				continue
			}
			return nil, err
		}
		merged.Transactions = append(merged.Transactions, rep.Transactions...)
	}
	return merged, nil
}

func outsideWindow(t, from, to time.Time) bool {
	return !t.IsZero() && (t.Before(from) || t.After(to))
}

func (s *Server) gracePeriod() time.Duration {
	if s.Cfg.GracePeriodMinutes <= 0 {
		return 0
	}
	return time.Duration(s.Cfg.GracePeriodMinutes) * time.Minute
}

func (s *Server) staleThreshold() time.Duration {
	if s.Cfg.StaleTransferMinutes <= 0 {
		return 0
	}
	return time.Duration(s.Cfg.StaleTransferMinutes) * time.Minute
}

// ExecuteReconciliationRun fetches configured upstreams, reconciles, and persists the run.
// Shared between TriggerJobHandler and the nightly scheduler.
func (s *Server) ExecuteReconciliationRun(
	ctx context.Context,
	cid string,
	fromTime, toTime time.Time,
	scope string,
	idemKey, reqHash string,
) (*ReconciliationJob, *store.StoredIdempotencyResponse, string, error) {
	scope = domain.NormalizeScope(scope)
	needS5 := s.S5Client != nil && scope != domain.ScopeInternal
	if s.S2Client == nil && s.S3Client == nil && !needS5 {
		return nil, nil, "", &APIError{
			Status: http.StatusServiceUnavailable,
			Code:   "SERVICE_UNAVAILABLE",
			Title:  "No Upstreams Configured",
			Detail: "Cannot run reconciliation without any configured upstream service (S2/S3/S5).",
		}
	}

	now := time.Now().UTC()
	grace := s.gracePeriod()
	// A transfer can be posted long after it was created (PAYA cycles, manual review),
	// so S3 transfers and S5 reports are read further back than the run window.
	lookback := time.Duration(max(s.Cfg.LookbackHours, 0)) * time.Hour
	s3Lookback := max(grace, lookback)
	if stale := s.staleThreshold(); stale > s3Lookback {
		s3Lookback = stale
	}
	s2From, s2To := fromTime.Add(-grace), toTime.Add(grace)
	s3From, s3To := fromTime.Add(-s3Lookback), toTime.Add(grace)
	reportDates := domain.TehranBusinessDates(fromTime.Add(-grace), toTime.Add(grace))
	if len(reportDates) > domain.MaxReconciliationDays+2 {
		reportDates = reportDates[:domain.MaxReconciliationDays+2]
	}
	optionalDates := make(map[string]bool)
	if lookback > 0 {
		// Older report items are kept below only when S2 posted them inside the window.
		older := domain.TehranBusinessDates(fromTime.Add(-lookback), fromTime)
		for _, date := range older {
			optionalDates[date] = !slices.Contains(reportDates, date)
		}
		reportDates = append(older, reportDates...)
		slices.Sort(reportDates)
		reportDates = slices.Compact(reportDates)
	}
	businessDate := domain.TehranBusinessDates(fromTime, toTime)[0]

	var (
		entries    []clients.JournalEntryDto
		transfers  []clients.TransferDto
		settlement *clients.SettlementReportResponse
		s2Err      error
		s3Err      error
		s5Err      error
		wg         sync.WaitGroup
		s2Took     time.Duration
		s3Took     time.Duration
		s5Took     time.Duration
	)
	fetchStart := time.Now()
	if s.S2Client != nil {
		wg.Go(func() {
			start := time.Now()
			entries, s2Err = s.S2Client.FetchAllJournalEntries(ctx, clients.JournalEntryQuery{From: &s2From, To: &s2To, Limit: 200})
			s2Took = time.Since(start)
		})
	}
	if s.S3Client != nil {
		wg.Go(func() {
			start := time.Now()
			transfers, s3Err = s.S3Client.FetchAllTransfers(ctx, clients.TransferQuery{From: &s3From, To: &s3To, Limit: 200})
			s3Took = time.Since(start)
		})
	}
	if needS5 {
		wg.Go(func() {
			start := time.Now()
			settlement, s5Err = fetchSettlementReports(ctx, s.S5Client, reportDates, optionalDates)
			s5Took = time.Since(start)
		})
	}
	wg.Wait()

	s2OK := s.S2Client != nil
	s3OK := s.S3Client != nil
	s5OK := needS5
	var configuredN, failedN int
	var firstErr error
	var firstSrc string

	if s.S2Client != nil {
		configuredN++
		if s2Err != nil {
			s2OK = false
			failedN++
			firstErr, firstSrc = s2Err, "S2-LDG"
			logging.LogJSONContext(ctx, "WARN", s.serviceName(), cid, "reconciliation source S2 unavailable", map[string]any{"error": s2Err.Error()})
		}
	}
	if s.S3Client != nil {
		configuredN++
		if s3Err != nil {
			s3OK = false
			failedN++
			if firstErr == nil {
				firstErr, firstSrc = s3Err, "S3-PAY"
			}
			logging.LogJSONContext(ctx, "WARN", s.serviceName(), cid, "reconciliation source S3 unavailable", map[string]any{"error": s3Err.Error()})
		}
	}
	if needS5 {
		configuredN++
		if s5Err != nil {
			s5OK = false
			failedN++
			if firstErr == nil {
				firstErr, firstSrc = s5Err, "S5-STL"
			}
			logging.LogJSONContext(ctx, "WARN", s.serviceName(), cid, "reconciliation source S5 unavailable; continuing with PARTIAL status", map[string]any{"error": s5Err.Error()})
		}
	}

	logging.LogJSONContext(ctx, "INFO", s.serviceName(), cid, "reconciliation sources fetched", map[string]any{
		"scope": scope, "s2_ms": s2Took.Milliseconds(), "s3_ms": s3Took.Milliseconds(),
		"s5_ms": s5Took.Milliseconds(), "fetch_wall_ms": time.Since(fetchStart).Milliseconds(),
	})

	if configuredN > 0 && failedN == configuredN {
		return nil, nil, firstSrc, firstErr
	}

	if settlement != nil && s2OK {
		posted := make(map[string]bool, len(entries))
		for _, e := range entries {
			if e.ReferenceID != nil {
				posted[*e.ReferenceID] = true
			}
		}
		windowStart, windowEnd := fromTime.Add(-grace), toTime.Add(grace)
		kept := settlement.Transactions[:0]
		for _, t := range settlement.Transactions {
			ref := t.TransferID
			if ref == "" {
				ref = t.TransactionReference
			}
			if posted[ref] || !outsideWindow(t.SettledAt, windowStart, windowEnd) {
				kept = append(kept, t)
			}
		}
		settlement.Transactions = kept
	}

	outcome := domain.ReconcileRecords(entries, s2OK, transfers, s3OK, settlement, s5OK, domain.ReconcileOptions{
		Scope:          scope,
		FromTime:       fromTime,
		ToTime:         toTime,
		Now:            now,
		GracePeriod:    grace,
		StaleThreshold: s.staleThreshold(),
	})

	if s.DB == nil {
		return nil, nil, "", errors.New("database not initialized")
	}

	sort.Slice(outcome.Discrepancies, func(i, j int) bool {
		if outcome.Discrepancies[i].ReferenceID != outcome.Discrepancies[j].ReferenceID {
			return outcome.Discrepancies[i].ReferenceID < outcome.Discrepancies[j].ReferenceID
		}
		return outcome.Discrepancies[i].DiscrepancyType < outcome.Discrepancies[j].DiscrepancyType
	})

	var (
		replayedResp   *store.StoredIdempotencyResponse
		finalJob       *ReconciliationJob
		newEventsCount int
		autoClosed     int64
	)

	txErr := store.WithTxRetry(ctx, 3, func(txCtx context.Context) error {
		replayedResp, finalJob, newEventsCount, autoClosed = nil, nil, 0, 0
		tx, err := s.DB.BeginTx(txCtx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()

		if idemKey != "" {
			stored, err := store.ClaimIdempotencyTx(txCtx, tx, idemKey, canonicalReconciliationOp, reqHash)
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
				(id, business_date, status, scope, total_checked, matched_count, discrepancy_count, started_at, completed_at, error_message, from_time, to_time, total_amount)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
		`, jobID, businessDate, outcome.Status, scope, outcome.TotalChecked, outcome.MatchedCount,
			outcome.DiscrepancyCount, now, completedAt, errMsgPtr, fromTime, toTime, outcome.TotalAmountReconciled); err != nil {
			return fmt.Errorf("save reconciliation job: %w", err)
		}

		// Partial unique index covers ONLY active (OPEN, UNDER_REVIEW) cases:
		// a resolved/dismissed discrepancy will open a fresh OPEN case if it recurs.
		for _, disc := range outcome.Discrepancies {
			currency := disc.Currency
			if currency == "" {
				currency = "IRR"
			}
			var insertedID string
			err := tx.QueryRowContext(txCtx, `
				INSERT INTO exceptions
					(id, job_id, account_id, reference_id, entry_id, discrepancy_type,
					 expected_amount, actual_amount, difference_amount, currency, status, description, version, created_at, updated_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, 'OPEN', $11, 1, $12, $12)
				ON CONFLICT (reference_id, discrepancy_type) WHERE status IN ('OPEN', 'UNDER_REVIEW') DO NOTHING
				RETURNING id::text
			`, uuid.NewString(), jobID, disc.AccountID, disc.ReferenceID, disc.EntryID, disc.DiscrepancyType,
				disc.ExpectedAmount, disc.ActualAmount, disc.DifferenceAmount, currency, disc.Description, completedAt).Scan(&insertedID)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return fmt.Errorf("persist exception: %w", err)
			}
			env := store.BuildExceptionOpenedEnvelope(cid, completedAt, store.ExceptionOpenedData{
				ExceptionID:      insertedID,
				JobID:            jobID,
				AccountID:        disc.AccountID,
				ReferenceID:      disc.ReferenceID,
				DiscrepancyType:  disc.DiscrepancyType,
				ExpectedAmount:   clients.Money{Amount: disc.ExpectedAmount, Currency: currency},
				ActualAmount:     clients.Money{Amount: disc.ActualAmount, Currency: currency},
				DifferenceAmount: clients.Money{Amount: disc.DifferenceAmount, Currency: currency},
				Status:           "OPEN",
				Description:      disc.Description,
			})
			if err := store.InsertOutboxEventTx(txCtx, tx, store.RoutingKeyExceptionOpened, env); err != nil {
				return fmt.Errorf("enqueue outbox event: %w", err)
			}
			newEventsCount++
		}

		// Auto-resolve previously opened MISSING_IN_SETTLEMENT timing cases now confirmed settled.
		if s2OK && s5OK && len(outcome.MatchedReferences) > 0 {
			res, err := tx.ExecContext(txCtx, `
				UPDATE exceptions
				SET status = 'RESOLVED',
				    resolved_by = 'system:reconciler',
				    resolution_notes = 'Auto-resolved: transfer confirmed settled in subsequent reconciliation run',
				    version = version + 1,
				    updated_at = NOW()
				WHERE status = 'OPEN'
				  AND discrepancy_type = 'MISSING_IN_SETTLEMENT'
				  AND reference_id = ANY($1::uuid[])
			`, pq.Array(outcome.MatchedReferences))
			if err != nil {
				return fmt.Errorf("auto-resolve timing exceptions: %w", err)
			}
			autoClosed, _ = res.RowsAffected()
		}

		jobResp := &ReconciliationJob{
			ID:                    jobID,
			Status:                outcome.Status,
			Scope:                 scope,
			FromTime:              fromTime,
			ToTime:                toTime,
			MatchedCount:          outcome.MatchedCount,
			DiscrepancyCount:      outcome.DiscrepancyCount,
			TotalAmountReconciled: clients.Money{Amount: outcome.TotalAmountReconciled, Currency: "IRR"},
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
				UPDATE idempotency_keys SET status_code = $1, response_body = $2::jsonb
				WHERE key = $3 AND operation = $4
			`, http.StatusCreated, string(respBytes), idemKey, canonicalReconciliationOp); err != nil {
				return fmt.Errorf("store idempotency response: %w", err)
			}
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit reconciliation: %w", err)
		}
		finalJob = jobResp
		return nil
	})
	if txErr != nil {
		return nil, nil, "", txErr
	}
	if replayedResp != nil {
		return nil, replayedResp, "", nil
	}

	logging.LogJSONContext(ctx, "INFO", s.serviceName(), cid, "reconciliation run committed", map[string]any{
		"job_id": finalJob.ID, "status": finalJob.Status, "scope": scope,
		"matched_count": finalJob.MatchedCount, "discrepancy_count": finalJob.DiscrepancyCount,
		"deferred_count": outcome.DeferredCount, "auto_closed": autoClosed, "outbox_events_sent": newEventsCount,
	})
	return finalJob, nil, "", nil
}

// TriggerJobHandler handles POST /api/v1/reconciliation-runs and POST /api/v1/reconciliations/jobs.
func (s *Server) TriggerJobHandler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	cid := correlationID(r)
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(runWriteTimeout))

	rawBody, err := io.ReadAll(http.MaxBytesReader(w, r.Body, auth.MaxBodyBytes))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeTooLarge(w, r)
		return
	}
	if err != nil {
		WriteProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid Body", "failed to read request body")
		return
	}

	var reqBody CreateReconciliationRequest
	if len(bytes.TrimSpace(rawBody)) > 0 {
		if err := json.Unmarshal(rawBody, &reqBody); err != nil {
			WriteProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid JSON", "request body must be valid JSON")
			return
		}
	}

	scope := domain.NormalizeScope(reqBody.Scope)
	switch scope {
	case domain.ScopeAll, domain.ScopeSatna, domain.ScopePaya, domain.ScopeInternal:
	default:
		WriteProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid Scope",
			"scope must be one of ALL, SATNA, PAYA, INTERNAL")
		return
	}

	now := time.Now().UTC()
	fromTime, toTime := now.Add(-24*time.Hour), now
	if reqBody.FromTime != nil {
		fromTime = reqBody.FromTime.UTC()
	}
	if reqBody.ToTime != nil {
		toTime = reqBody.ToTime.UTC()
	}
	if !toTime.After(fromTime) {
		WriteProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid Window", "to_time must be strictly after from_time")
		return
	}
	if len(domain.TehranBusinessDates(fromTime, toTime)) > domain.MaxReconciliationDays {
		WriteProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid Window",
			fmt.Sprintf("the window may span at most %d Asia/Tehran calendar days", domain.MaxReconciliationDays))
		return
	}

	idemKey := r.Header.Get("Idempotency-Key")
	if len(idemKey) > 0 {
		idemKey = string(bytes.TrimSpace([]byte(idemKey)))
	}
	reqHash := store.CanonicalRequestHash(rawBody)

	if idemKey != "" && s.DB != nil {
		stored, err := store.CheckStoredIdempotency(ctx, s.DB, idemKey, canonicalReconciliationOp, reqHash)
		if errors.Is(err, store.ErrIdempotencyKeyReused) {
			WriteProblem(w, r, http.StatusConflict, "IDEMPOTENCY_KEY_REUSED", "Idempotency Key Reused",
				"This Idempotency-Key was already used with a different request payload")
			return
		}
		if errors.Is(err, store.ErrIdempotencyInFlight) {
			WriteProblem(w, r, http.StatusConflict, "CONFLICT", "Request In Progress",
				"A request with this Idempotency-Key is currently being processed")
			return
		}
		if err != nil {
			writeDBError(w, r, s.serviceName(), err, "Database Error")
			return
		}
		if stored != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(stored.StatusCode)
			_, _ = w.Write(stored.ResponseBody)
			return
		}
	}

	job, replayed, failedSrc, runErr := s.ExecuteReconciliationRun(ctx, cid, fromTime, toTime, scope, idemKey, reqHash)
	if runErr != nil {
		var ae *APIError
		switch {
		case errors.As(runErr, &ae):
			WriteProblem(w, r, ae.Status, ae.Code, ae.Title, ae.Detail)
		case errors.Is(runErr, store.ErrIdempotencyKeyReused):
			WriteProblem(w, r, http.StatusConflict, "IDEMPOTENCY_KEY_REUSED", "Idempotency Key Reused",
				"This Idempotency-Key was already used with a different request payload")
		case errors.Is(runErr, store.ErrIdempotencyInFlight):
			WriteProblem(w, r, http.StatusConflict, "CONFLICT", "Request In Progress",
				"A request with this Idempotency-Key is currently being processed")
		case failedSrc != "":
			writeUpstreamError(w, r, s.serviceName(), failedSrc, runErr)
		default:
			writeDBError(w, r, s.serviceName(), runErr, "Failed to save reconciliation")
		}
		return
	}
	if replayed != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(replayed.StatusCode)
		_, _ = w.Write(replayed.ResponseBody)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(job)
}

// GetReconciliationJobHandler serves GET /api/v1/reconciliation-runs/{id}.
func (s *Server) GetReconciliationJobHandler(w http.ResponseWriter, r *http.Request) {
	idStr, ok := pathUUID(w, r, "Job")
	if !ok {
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
	err := s.DB.QueryRowContext(r.Context(), `
		SELECT id::text, status, scope, matched_count, discrepancy_count, total_amount,
		       started_at, completed_at, from_time, to_time, error_message
		FROM reconciliation_jobs WHERE id = $1
	`, idStr).Scan(&job.ID, &job.Status, &job.Scope, &job.MatchedCount, &job.DiscrepancyCount,
		&totalAmt, &job.CreatedAt, &completedAt, &fromTime, &toTime, &errMsg)
	if errors.Is(err, sql.ErrNoRows) {
		WriteProblem(w, r, http.StatusNotFound, "NOT_FOUND", "Job Not Found", fmt.Sprintf("Reconciliation job %s was not found", idStr))
		return
	}
	if err != nil {
		writeDBError(w, r, s.serviceName(), err, "Database Error")
		return
	}
	job.TotalAmountReconciled = clients.Money{Amount: totalAmt, Currency: "IRR"}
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
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(job)
}

// ListReconciliationJobsHandler serves GET /api/v1/reconciliation-runs (GEN-09).
func (s *Server) ListReconciliationJobsHandler(w http.ResponseWriter, r *http.Request) {
	limit, cursor, ok := parsePageParams(w, r, 20)
	if !ok {
		return
	}
	query := `
		SELECT id::text, status, scope, matched_count, discrepancy_count, total_amount,
		       started_at, completed_at, from_time, to_time, error_message
		FROM reconciliation_jobs`
	args := []any{limit + 1}
	if cursor != nil {
		query += ` WHERE (started_at, id) < ($2::timestamptz, $3::uuid)`
		args = append(args, cursor.CreatedAt, cursor.ID)
	}
	query += ` ORDER BY started_at DESC, id DESC LIMIT $1`

	rows, err := s.DB.QueryContext(r.Context(), query, args...)
	if err != nil {
		writeDBError(w, r, s.serviceName(), err, "Database Error")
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
		if err := rows.Scan(&job.ID, &job.Status, &job.Scope, &job.MatchedCount, &job.DiscrepancyCount,
			&totalAmt, &job.CreatedAt, &completedAt, &fromTime, &toTime, &errMsg); err != nil {
			writeDBError(w, r, s.serviceName(), err, "Database Error")
			return
		}
		job.CreatedAt = job.CreatedAt.UTC()
		job.TotalAmountReconciled = clients.Money{Amount: totalAmt, Currency: "IRR"}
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
		writeDBError(w, r, s.serviceName(), err, "Database Error")
		return
	}
	var next *string
	if len(jobs) > limit {
		jobs = jobs[:limit]
		last := jobs[limit-1]
		token := store.Cursor{CreatedAt: last.CreatedAt, ID: last.ID}.Encode()
		next = &token
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"items": jobs, "next_cursor": next})
}

// GetTrialBalanceHandler queries S2 trial balance integrity report.
func (s *Server) GetTrialBalanceHandler(w http.ResponseWriter, r *http.Request) {
	if s.S2Client == nil {
		WriteProblem(w, r, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Service Unavailable",
			"S2 Ledger client is not configured")
		return
	}
	tb, err := s.S2Client.FetchTrialBalance(r.Context())
	if err != nil {
		if errors.Is(err, clients.ErrTrialBalanceFailed) {
			WriteProblem(w, r, http.StatusConflict, "TRIAL_BALANCE_UNBALANCED", "Trial Balance Unbalanced",
				"S2 ledger total debits do not equal total credits")
			return
		}
		writeUpstreamError(w, r, s.serviceName(), "S2-LDG", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(tb)
}
