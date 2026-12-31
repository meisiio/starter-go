package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf16"

	"example.com/softwarelab/starter/internal/auth"
	"example.com/softwarelab/starter/internal/clients"
	"example.com/softwarelab/starter/internal/store"
	"github.com/google/uuid"
)

// S2 rejects longer reversal reasons; it counts UTF-16 code units.
const maxReversalReasonLength = 300

var validCorrectionActions = map[string]bool{
	"LEDGER_ADJUSTMENT":    true,
	"LEDGER_REVERSAL":      true,
	"SETTLEMENT_FOLLOW_UP": true,
}

func (s *Server) runIdempotent(w http.ResponseWriter, r *http.Request, op string, rawBody []byte,
	successStatus int, fn func(context.Context, *sql.Tx) (any, error)) {
	if s.DB == nil {
		WriteProblem(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "Database Error", "The request could not be processed")
		return
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	hash := store.CanonicalRequestHash(rawBody)
	if actor := auth.OperatorName(r); actor != "" {
		hash += ":" + actor
	}

	var status int
	var body []byte
	err := store.WithTxRetry(r.Context(), 3, func(ctx context.Context) error {
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if key != "" {
			stored, err := store.ClaimIdempotencyTx(ctx, tx, key, op, hash)
			if err != nil {
				return err
			}
			if stored != nil {
				status, body = stored.StatusCode, stored.ResponseBody
				return nil
			}
		}
		result, err := fn(ctx, tx)
		if err != nil {
			return err
		}
		b, err := json.Marshal(result)
		if err != nil {
			return err
		}
		if key != "" {
			if _, err := tx.ExecContext(ctx, `
				UPDATE idempotency_keys SET status_code = $1, response_body = $2::jsonb
				WHERE key = $3 AND operation = $4
			`, successStatus, string(b), key, op); err != nil {
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		status, body = successStatus, b
		return nil
	})

	var ae *APIError
	switch {
	case err == nil:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(body)
	case errors.As(err, &ae):
		WriteProblem(w, r, ae.Status, ae.Code, ae.Title, ae.Detail)
	case errors.Is(err, store.ErrIdempotencyKeyReused):
		WriteProblem(w, r, http.StatusConflict, "IDEMPOTENCY_KEY_REUSED", "Idempotency Key Reused",
			"This Idempotency-Key was already used with a different request payload")
	case errors.Is(err, store.ErrIdempotencyInFlight):
		WriteProblem(w, r, http.StatusConflict, "CONFLICT", "Request In Progress",
			"A request with this Idempotency-Key is currently being processed")
	default:
		writeDBError(w, r, s.serviceName(), err, "Database Error")
	}
}

func lockOpenException(ctx context.Context, tx *sql.Tx, id string, version *int) (string, error) {
	var status string
	var current int
	var resolvedBy sql.NullString
	err := tx.QueryRowContext(ctx, `
		SELECT status, version, resolved_by FROM exceptions WHERE id = $1 FOR UPDATE
	`, id).Scan(&status, &current, &resolvedBy)
	if errors.Is(err, sql.ErrNoRows) {
		return "", notFoundError("Exception", id)
	}
	if err != nil {
		return "", err
	}
	if (status != "OPEN" && status != "UNDER_REVIEW") || (version != nil && *version != current) {
		by := "another operator"
		if resolvedBy.Valid && resolvedBy.String != "" {
			by = resolvedBy.String
		}
		return "", conflictError("Exception Already Modified", fmt.Sprintf(
			"Exception %s was already updated by %s (current status: %s, version: %d). Reload to view the latest state.",
			id, by, status, current))
	}
	return status, nil
}

func updateExceptionTx(ctx context.Context, tx *sql.Tx, id, status string, notes, resolvedBy *string) (Discrepancy, error) {
	return scanException(tx.QueryRowContext(ctx, `
		UPDATE exceptions
		SET status = $2,
		    resolution_notes = COALESCE($3, resolution_notes),
		    resolved_by = COALESCE($4, resolved_by),
		    version = version + 1,
		    updated_at = NOW()
		WHERE id = $1
		RETURNING `+exceptionSelectColumns, id, status, notes, resolvedBy))
}

func absInt64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

// validateProposalAmount enforces strict single-entry full reversal amounts and exact adjustment amounts.
func validateProposalAmount(discrepancyType, actionType string, amount, expectedAmt, actualAmt, diffAmt int64, explicitEntryID *string) error {
	if actionType == "LEDGER_REVERSAL" {
		switch discrepancyType {
		case "AMOUNT_MISMATCH", "MISSING_IN_SETTLEMENT", "MISSING_IN_PAYMENT", "DUPLICATE_ENTRY":
			if expectedAmt > 0 && amount == expectedAmt {
				return nil
			}
			return &APIError{
				Status: http.StatusBadRequest,
				Code:   "VALIDATION_ERROR",
				Title:  "Invalid Proposal Amount",
				Detail: fmt.Sprintf("LEDGER_REVERSAL for %s must equal the single ledger entry amount (%d IRR), got %d IRR",
					discrepancyType, expectedAmt, amount),
			}
		case "STATUS_CONFLICT":
			want := expectedAmt
			if want <= 0 {
				want = actualAmt
			}
			if want > 0 && amount == want {
				return nil
			}
			return &APIError{
				Status: http.StatusBadRequest,
				Code:   "VALIDATION_ERROR",
				Title:  "Invalid Proposal Amount",
				Detail: fmt.Sprintf("LEDGER_REVERSAL for STATUS_CONFLICT must equal the ledger entry amount (%d IRR), got %d IRR",
					want, amount),
			}
		case "MISSING_IN_LEDGER", "STALE_TRANSFER":
			if explicitEntryID != nil && *explicitEntryID != "" && amount > 0 {
				return nil
			}
			return &APIError{
				Status: http.StatusBadRequest,
				Code:   "VALIDATION_ERROR",
				Title:  "Invalid Proposal Amount",
				Detail: fmt.Sprintf("LEDGER_REVERSAL for %s requires an explicit entry_id and positive amount", discrepancyType),
			}
		default:
			if expectedAmt > 0 && amount == expectedAmt {
				return nil
			}
			return &APIError{
				Status: http.StatusBadRequest,
				Code:   "VALIDATION_ERROR",
				Title:  "Invalid Proposal Amount",
				Detail: fmt.Sprintf("LEDGER_REVERSAL amount %d IRR does not match ledger entry amount %d IRR", amount, expectedAmt),
			}
		}
	}
	want := absInt64(diffAmt)
	if want == 0 {
		if expectedAmt > 0 {
			want = expectedAmt
		} else {
			want = actualAmt
		}
	}
	if want > 0 && amount != want {
		return &APIError{
			Status: http.StatusBadRequest,
			Code:   "VALIDATION_ERROR",
			Title:  "Invalid Proposal Amount",
			Detail: fmt.Sprintf("proposal amount %d IRR does not match discrepancy amount %d IRR", amount, want),
		}
	}
	return nil
}

// StartReviewRequest is the body of POST /api/v1/exceptions/{id}/review.
type StartReviewRequest struct {
	OperatorUsername string `json:"operator_username"`
	Version          *int   `json:"version,omitempty"`
}

// StartReviewHandler moves an OPEN exception to UNDER_REVIEW.
func (s *Server) StartReviewHandler(w http.ResponseWriter, r *http.Request) {
	id, ok := pathUUID(w, r, "Exception")
	if !ok {
		return
	}
	var req StartReviewRequest
	raw, ok := decodeBody(w, r, &req)
	if !ok || !verifiedOperator(w, r, &req.OperatorUsername) {
		return
	}
	if req.Version != nil && *req.Version < 1 {
		WriteProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid Version", "version must be a positive integer")
		return
	}
	s.runIdempotent(w, r, "POST /api/v1/exceptions/"+id+"/review", raw, http.StatusOK,
		func(ctx context.Context, tx *sql.Tx) (any, error) {
			status, err := lockOpenException(ctx, tx, id, req.Version)
			if err != nil {
				return nil, err
			}
			if status != "OPEN" {
				return nil, conflictError("Exception Already Under Review", fmt.Sprintf("Exception %s is already UNDER_REVIEW", id))
			}
			return updateExceptionTx(ctx, tx, id, "UNDER_REVIEW", nil, nil)
		})
}

// CorrectionProposal is a suggested fix for an exception, effective only after human approval.
type CorrectionProposal struct {
	ID            string        `json:"id"`
	ExceptionID   string        `json:"exception_id"`
	ActionType    string        `json:"action_type"`
	Amount        clients.Money `json:"amount"`
	Reason        string        `json:"reason"`
	Status        string        `json:"status"`
	ProposedBy    string        `json:"proposed_by"`
	DecidedBy     *string       `json:"decided_by"`
	DecisionNotes *string       `json:"decision_notes"`
	CreatedAt     time.Time     `json:"created_at"`
	DecidedAt     *time.Time    `json:"decided_at"`
	EntryID       *string       `json:"entry_id"`
	ApprovalID    *string       `json:"approval_id"`
}

const proposalColumns = `id::text, exception_id::text, action_type, amount, currency, reason, status,
	proposed_by, decided_by, decision_notes, created_at, decided_at, entry_id::text,
	(SELECT approval_id::text FROM reversal_approvals WHERE proposal_id = correction_proposals.id)`

func scanProposal(row interface{ Scan(...any) error }) (CorrectionProposal, error) {
	var p CorrectionProposal
	err := row.Scan(&p.ID, &p.ExceptionID, &p.ActionType, &p.Amount.Amount, &p.Amount.Currency, &p.Reason, &p.Status,
		&p.ProposedBy, &p.DecidedBy, &p.DecisionNotes, &p.CreatedAt, &p.DecidedAt, &p.EntryID, &p.ApprovalID)
	p.Amount.Currency = strings.TrimSpace(p.Amount.Currency)
	p.CreatedAt = p.CreatedAt.UTC()
	if p.DecidedAt != nil {
		t := p.DecidedAt.UTC()
		p.DecidedAt = &t
	}
	return p, err
}

// CreateProposalRequest is the body of POST /api/v1/exceptions/{id}/correction-proposals.
type CreateProposalRequest struct {
	ActionType       string         `json:"action_type"`
	Amount           *clients.Money `json:"amount"`
	Reason           string         `json:"reason"`
	OperatorUsername string         `json:"operator_username"`
	EntryID          *string        `json:"entry_id,omitempty"`
}

// CreateProposalHandler records a PENDING correction proposal after checking the amount matches the discrepancy.
func (s *Server) CreateProposalHandler(w http.ResponseWriter, r *http.Request) {
	id, ok := pathUUID(w, r, "Exception")
	if !ok {
		return
	}
	var req CreateProposalRequest
	raw, ok := decodeBody(w, r, &req)
	if !ok || !verifiedOperator(w, r, &req.OperatorUsername) {
		return
	}
	var invalid string
	switch {
	case !validCorrectionActions[req.ActionType]:
		invalid = "action_type must be one of LEDGER_ADJUSTMENT, LEDGER_REVERSAL, SETTLEMENT_FOLLOW_UP"
	case req.Amount == nil || req.Amount.Amount <= 0 || req.Amount.Currency != "IRR":
		invalid = `amount is required as {"amount": <positive integer>, "currency": "IRR"}`
	case strings.TrimSpace(req.Reason) == "" || len([]rune(req.Reason)) > MaxTextLength || strings.ContainsRune(req.Reason, 0):
		invalid = "reason is required: at most 2000 characters, no NUL character"
	case req.ActionType == "LEDGER_REVERSAL" && len(utf16.Encode([]rune(req.Reason))) > maxReversalReasonLength:
		invalid = "reason of a LEDGER_REVERSAL is at most 300 characters (S2 limit)"
	}
	if req.EntryID != nil {
		u, err := uuid.Parse(*req.EntryID)
		if err != nil {
			invalid = "entry_id must be a UUID"
		} else {
			v := u.String()
			req.EntryID = &v
		}
	}
	if invalid != "" {
		WriteProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid Proposal", invalid)
		return
	}

	s.runIdempotent(w, r, "POST /api/v1/exceptions/"+id+"/correction-proposals", raw, http.StatusCreated,
		func(ctx context.Context, tx *sql.Tx) (any, error) {
			status, err := lockOpenException(ctx, tx, id, nil)
			if err != nil {
				return nil, err
			}
			var discType string
			var expectedAmt, actualAmt, diffAmt int64
			var excEntryID sql.NullString
			if err := tx.QueryRowContext(ctx, `
				SELECT discrepancy_type, expected_amount, actual_amount, difference_amount, entry_id::text
				FROM exceptions WHERE id = $1
			`, id).Scan(&discType, &expectedAmt, &actualAmt, &diffAmt, &excEntryID); err != nil {
				return nil, err
			}
			if err := validateProposalAmount(discType, req.ActionType, req.Amount.Amount, expectedAmt, actualAmt, diffAmt, req.EntryID); err != nil {
				return nil, err
			}
			entryID := req.EntryID
			if req.ActionType == "LEDGER_REVERSAL" {
				if entryID == nil && excEntryID.Valid {
					v := excEntryID.String
					entryID = &v
				}
				if entryID == nil {
					return nil, &APIError{http.StatusBadRequest, "VALIDATION_ERROR", "Invalid Proposal",
						"entry_id is required for LEDGER_REVERSAL"}
				}
			}
			p, err := scanProposal(tx.QueryRowContext(ctx, `
				INSERT INTO correction_proposals (id, exception_id, action_type, amount, currency, reason, proposed_by, entry_id)
				VALUES ($1, $2, $3, $4, 'IRR', $5, $6, $7::uuid)
				ON CONFLICT (exception_id) WHERE status = 'PENDING' DO NOTHING
				RETURNING `+proposalColumns,
				uuid.NewString(), id, req.ActionType, req.Amount.Amount, req.Reason, req.OperatorUsername, entryID))
			if errors.Is(err, sql.ErrNoRows) {
				return nil, conflictError("Correction Proposal Pending",
					fmt.Sprintf("Exception %s already has a correction proposal awaiting approval", id))
			}
			if err != nil {
				return nil, err
			}
			if status == "OPEN" {
				if _, err := updateExceptionTx(ctx, tx, id, "UNDER_REVIEW", nil, nil); err != nil {
					return nil, err
				}
			}
			return p, nil
		})
}

// DecideProposalRequest is the body of approve/reject endpoints.
type DecideProposalRequest struct {
	OperatorUsername string `json:"operator_username"`
	Notes            string `json:"notes"`
}

func (s *Server) ApproveProposalHandler(w http.ResponseWriter, r *http.Request) {
	s.decideProposal(w, r, "approve", "APPROVED")
}

func (s *Server) RejectProposalHandler(w http.ResponseWriter, r *http.Request) {
	s.decideProposal(w, r, "reject", "REJECTED")
}

func (s *Server) decideProposal(w http.ResponseWriter, r *http.Request, verb, decision string) {
	id, ok := pathUUID(w, r, "Proposal")
	if !ok {
		return
	}
	var req DecideProposalRequest
	raw, ok := decodeBody(w, r, &req)
	if !ok || !verifiedOperator(w, r, &req.OperatorUsername) || !validText(w, r, "notes", req.Notes) {
		return
	}
	cid := correlationID(r)
	if decision == "APPROVED" && !s.verifyReversalAgainstLedger(w, r, id) {
		return
	}

	s.runIdempotent(w, r, "POST /api/v1/correction-proposals/"+id+"/"+verb, raw, http.StatusOK,
		func(ctx context.Context, tx *sql.Tx) (any, error) {
			var exceptionID string
			err := tx.QueryRowContext(ctx, `SELECT exception_id::text FROM correction_proposals WHERE id = $1`, id).Scan(&exceptionID)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, notFoundError("Proposal", id)
			}
			if err != nil {
				return nil, err
			}
			if _, err := lockOpenException(ctx, tx, exceptionID, nil); err != nil {
				return nil, err
			}
			p, err := scanProposal(tx.QueryRowContext(ctx,
				`SELECT `+proposalColumns+` FROM correction_proposals WHERE id = $1 FOR UPDATE`, id))
			if err != nil {
				return nil, err
			}
			if p.Status != "PENDING" {
				return nil, conflictError("Proposal Already Decided", fmt.Sprintf("Proposal %s is already %s", id, p.Status))
			}
			if decision == "APPROVED" && strings.EqualFold(p.ProposedBy, req.OperatorUsername) {
				return nil, &APIError{http.StatusForbidden, "FORBIDDEN", "Self Approval Not Allowed",
					"A correction proposal must be approved by an operator other than its author"}
			}
			p, err = scanProposal(tx.QueryRowContext(ctx, `
				UPDATE correction_proposals
				SET status = $2, decided_by = $3, decision_notes = $4, decided_at = NOW()
				WHERE id = $1
				RETURNING `+proposalColumns, id, decision, req.OperatorUsername, req.Notes))
			if err != nil {
				return nil, err
			}
			if decision == "APPROVED" {
				var acctID sql.NullString
				var referenceID string
				if err := tx.QueryRowContext(ctx, `SELECT account_id::text, reference_id::text FROM exceptions WHERE id = $1`,
					exceptionID).Scan(&acctID, &referenceID); err != nil {
					return nil, err
				}
				var accountVal any
				if acctID.Valid && acctID.String != "" {
					accountVal = acctID.String
				}
				data := map[string]any{
					"proposal_id":  p.ID,
					"exception_id": exceptionID,
					"account_id":   accountVal,
					"reference_id": referenceID,
					"action_type":  p.ActionType,
					"amount":       p.Amount,
					"reason":       p.Reason,
					"proposed_by":  p.ProposedBy,
					"approved_by":  req.OperatorUsername,
				}
				// Exception stays UNDER_REVIEW for ALL action types until the correcting entry
				// is actually posted (via ExecuteApprovalHandler or explicit operator resolve).
				if p.ActionType == "LEDGER_REVERSAL" {
					approvalID := uuid.NewString()
					if _, err := tx.ExecContext(ctx, `
						INSERT INTO reversal_approvals (approval_id, case_id, proposal_id, entry_id, amount, currency, approved_by, expires_at)
						VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
					`, approvalID, exceptionID, p.ID, *p.EntryID, p.Amount.Amount, p.Amount.Currency,
						req.OperatorUsername, time.Now().UTC().Add(s.approvalTTL())); err != nil {
						return nil, err
					}
					data["approval_id"] = approvalID
					data["entry_id"] = *p.EntryID
					if p, err = scanProposal(tx.QueryRowContext(ctx,
						`SELECT `+proposalColumns+` FROM correction_proposals WHERE id = $1`, id)); err != nil {
						return nil, err
					}
				}
				env := store.EventEnvelope{
					EventID:       uuid.NewString(),
					EventType:     store.EventTypeCorrectionApproved,
					EventVersion:  1,
					OccurredAt:    time.Now().UTC().Format(time.RFC3339Nano),
					Producer:      store.ProducerReconciliation,
					CorrelationID: cid,
					AggregateID:   exceptionID,
					Data:          data,
				}
				if err := store.InsertOutboxEventTx(ctx, tx, store.RoutingKeyCorrectionApproved, env); err != nil {
					return nil, err
				}
			}
			return p, nil
		})
}

// GetProposalHandler serves GET /api/v1/correction-proposals/{id}.
func (s *Server) GetProposalHandler(w http.ResponseWriter, r *http.Request) {
	id, ok := pathUUID(w, r, "Proposal")
	if !ok {
		return
	}
	p, err := scanProposal(s.DB.QueryRowContext(r.Context(),
		`SELECT `+proposalColumns+` FROM correction_proposals WHERE id = $1`, id))
	if errors.Is(err, sql.ErrNoRows) {
		WriteProblem(w, r, http.StatusNotFound, "NOT_FOUND", "Proposal Not Found", "No proposal found with id "+id)
		return
	}
	if err != nil {
		writeDBError(w, r, s.serviceName(), err, "Database Error")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(p)
}

// ListProposalsHandler serves GET /api/v1/exceptions/{id}/correction-proposals.
func (s *Server) ListProposalsHandler(w http.ResponseWriter, r *http.Request) {
	id, ok := pathUUID(w, r, "Exception")
	if !ok {
		return
	}
	limit, cursor, ok := parsePageParams(w, r, DefaultExceptionsLimit)
	if !ok {
		return
	}
	var exists bool
	if err := s.DB.QueryRowContext(r.Context(), `SELECT EXISTS(SELECT 1 FROM exceptions WHERE id = $1)`, id).Scan(&exists); err != nil {
		writeDBError(w, r, s.serviceName(), err, "Database Error")
		return
	}
	if !exists {
		WriteProblem(w, r, http.StatusNotFound, "NOT_FOUND", "Exception Not Found", "No exception found with id "+id)
		return
	}
	query := `SELECT ` + proposalColumns + ` FROM correction_proposals WHERE exception_id = $1`
	args := []any{id, limit + 1}
	if cursor != nil {
		query += ` AND (created_at, id) > ($3::timestamptz, $4::uuid)`
		args = append(args, cursor.CreatedAt, cursor.ID)
	}
	query += ` ORDER BY created_at, id LIMIT $2`

	rows, err := s.DB.QueryContext(r.Context(), query, args...)
	if err != nil {
		writeDBError(w, r, s.serviceName(), err, "Database Error")
		return
	}
	defer rows.Close()

	items := make([]CorrectionProposal, 0)
	for rows.Next() {
		p, err := scanProposal(rows)
		if err != nil {
			writeDBError(w, r, s.serviceName(), err, "Database Error")
			return
		}
		items = append(items, p)
	}
	if err := rows.Err(); err != nil {
		writeDBError(w, r, s.serviceName(), err, "Database Error")
		return
	}
	var next *string
	if len(items) > limit {
		items = items[:limit]
		last := items[limit-1]
		token := store.Cursor{CreatedAt: last.CreatedAt, ID: last.ID}.Encode()
		next = &token
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "next_cursor": next})
}
