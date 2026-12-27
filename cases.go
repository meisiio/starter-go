package main

// Case management and human-approved correction proposals.
//
//   OPEN --review--> UNDER_REVIEW --propose--> PENDING proposal
//   PENDING --approve (by a second operator)--> APPROVED, exception RESOLVED, CorrectionApproved event
//   PENDING --reject--> REJECTED, exception stays UNDER_REVIEW and accepts a new proposal
//
// S6 never moves money itself: an approved correction is published through the outbox
// and it is up to the owner of the data (S2 ledger) to post the reversal/adjustment.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	EventTypeCorrectionApproved  = "CorrectionApproved"
	RoutingKeyCorrectionApproved = "reconciliation.CorrectionApproved"
)

var validCorrectionActions = map[string]bool{
	"LEDGER_ADJUSTMENT":    true,
	"LEDGER_REVERSAL":      true,
	"SETTLEMENT_FOLLOW_UP": true,
}

// apiError is a business error that is returned to the client as Problem Details.
type apiError struct {
	status              int
	code, title, detail string
}

func (e *apiError) Error() string { return e.code + ": " + e.detail }

func conflictError(title, detail string) error {
	return &apiError{http.StatusConflict, "CONFLICT", title, detail}
}

func notFoundError(what, id string) error {
	return &apiError{http.StatusNotFound, "NOT_FOUND", what + " Not Found",
		fmt.Sprintf("No %s found with id %s", strings.ToLower(what), id)}
}

func pathUUID(w http.ResponseWriter, r *http.Request, what string) (string, bool) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid "+what+" ID",
			fmt.Sprintf("%s id must be a UUID", what))
		return "", false
	}
	return id.String(), true
}

func decodeBody(w http.ResponseWriter, r *http.Request, dst any) ([]byte, bool) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeTooLarge(w, r)
		return nil, false
	}
	if err == nil {
		// Unmarshal, unlike Decoder.Decode, also rejects data after the JSON value.
		err = json.Unmarshal(raw, dst)
	}
	if err != nil {
		writeProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid JSON", "request body must be valid JSON")
		return nil, false
	}
	return raw, true
}

const maxTextLength = 2000

// validText allows a non-blank text of at most maxTextLength characters without NUL
// (PostgreSQL cannot store NUL, which would end as a 500).
func validText(w http.ResponseWriter, r *http.Request, field, value string) bool {
	if strings.TrimSpace(value) == "" || len([]rune(value)) > maxTextLength || strings.ContainsRune(value, 0) {
		writeProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid "+field,
			fmt.Sprintf("%s is required: at most %d characters, no NUL character", field, maxTextLength))
		return false
	}
	return true
}

// verifiedOperator overwrites *name with the authenticated operator. Whatever the body
// said in operator_username is ignored (two-person rule, RCN-BR-03).
func verifiedOperator(w http.ResponseWriter, r *http.Request, name *string) bool {
	*name = operatorName(r)
	if *name == "" {
		writeProblem(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "Unauthorized", "Valid credentials are required")
		return false
	}
	return true
}

// runIdempotent executes fn in one transaction together with the Idempotency-Key claim (GEN-07)
// and writes the response. A failed fn rolls the claim back, so the client may retry with the same key.
func (s *Server) runIdempotent(w http.ResponseWriter, r *http.Request, op string, rawBody []byte,
	successStatus int, fn func(context.Context, *sql.Tx) (any, error)) {
	if s.db == nil {
		writeProblem(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "Database Error", "database not initialized")
		return
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	hash := canonicalRequestHash(rawBody)
	if actor := operatorName(r); actor != "" {
		hash += ":" + actor // another operator reusing the key gets 409, not the first one's answer
	}

	var (
		status int
		body   []byte
	)
	err := withTxRetry(r.Context(), 3, func(ctx context.Context) error {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()

		if key != "" {
			stored, err := claimIdempotencyTx(ctx, tx, key, op, hash)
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

	var ae *apiError
	switch {
	case err == nil:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(body)
	case errors.As(err, &ae):
		writeProblem(w, r, ae.status, ae.code, ae.title, ae.detail)
	case errors.Is(err, errIdempotencyKeyReused):
		writeProblem(w, r, http.StatusConflict, "IDEMPOTENCY_KEY_REUSED", "Idempotency Key Reused",
			"This Idempotency-Key was already used with a different request payload")
	case errors.Is(err, errIdempotencyInFlight):
		writeProblem(w, r, http.StatusConflict, "CONFLICT", "Request In Progress",
			"A request with this Idempotency-Key is currently being processed")
	default:
		writeDBError(w, r, err, "Database Error")
	}
}

// lockOpenException locks the exception row and verifies that the case is still open
// (and, if given, that the caller has seen the current version).
func lockOpenException(ctx context.Context, tx *sql.Tx, id string, version *int) (string, error) {
	var (
		status     string
		current    int
		resolvedBy sql.NullString
	)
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

// updateExceptionTx moves a locked exception to status and bumps its version.
// nil notes / resolvedBy leave the stored values unchanged.
func updateExceptionTx(ctx context.Context, tx *sql.Tx, id, status string, notes, resolvedBy *string) (Discrepancy, error) {
	var d Discrepancy
	var dbType, currency string
	var ledgerAmt, gatewayAmt, diffAmt int64
	err := tx.QueryRowContext(ctx, `
		UPDATE exceptions
		SET status = $2,
		    resolution_notes = COALESCE($3, resolution_notes),
		    resolved_by = COALESCE($4, resolved_by),
		    version = version + 1,
		    updated_at = NOW()
		WHERE id = $1
		RETURNING id::text, COALESCE(job_id::text, ''), account_id::text, reference_id::text, discrepancy_type, status,
		          expected_amount, actual_amount, difference_amount, currency,
		          resolution_notes, resolved_by, version, created_at
	`, id, status, notes, resolvedBy).Scan(
		&d.ID, &d.JobID, &d.AccountID, &d.TransactionReference, &dbType, &d.Status,
		&ledgerAmt, &gatewayAmt, &diffAmt, &currency,
		&d.ResolutionNotes, &d.ResolvedBy, &d.Version, &d.CreatedAt,
	)
	if err != nil {
		return d, err
	}
	currency = strings.TrimSpace(currency)
	d.Type = mapDiscrepancyType(dbType)
	d.LedgerAmount = Money{Amount: ledgerAmt, Currency: currency}
	d.GatewayAmount = Money{Amount: gatewayAmt, Currency: currency}
	d.DifferenceAmount = Money{Amount: diffAmt, Currency: currency}
	d.Description = fmt.Sprintf("%s: expected %d %s, actual %d", dbType, ledgerAmt, currency, gatewayAmt)
	return d, nil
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
		writeProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid Version", "version must be a positive integer")
		return
	}
	s.runIdempotent(w, r, "POST /api/v1/exceptions/"+id+"/review", raw, http.StatusOK,
		func(ctx context.Context, tx *sql.Tx) (any, error) {
			status, err := lockOpenException(ctx, tx, id, req.Version)
			if err != nil {
				return nil, err
			}
			if status != "OPEN" {
				return nil, conflictError("Exception Already Under Review",
					fmt.Sprintf("Exception %s is already UNDER_REVIEW", id))
			}
			return updateExceptionTx(ctx, tx, id, "UNDER_REVIEW", nil, nil)
		})
}

// CorrectionProposal is a suggested fix for an exception, effective only after human approval.
type CorrectionProposal struct {
	ID            string     `json:"id"`
	ExceptionID   string     `json:"exception_id"`
	ActionType    string     `json:"action_type"`
	Amount        Money      `json:"amount"`
	Reason        string     `json:"reason"`
	Status        string     `json:"status"`
	ProposedBy    string     `json:"proposed_by"`
	DecidedBy     *string    `json:"decided_by"`
	DecisionNotes *string    `json:"decision_notes"`
	CreatedAt     time.Time  `json:"created_at"`
	DecidedAt     *time.Time `json:"decided_at"`
	EntryID       *string    `json:"entry_id"`    // ledger entry to reverse (LEDGER_REVERSAL)
	ApprovalID    *string    `json:"approval_id"` // set once a reversal proposal is approved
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
	ActionType       string  `json:"action_type"`
	Amount           *Money  `json:"amount"`
	Reason           string  `json:"reason"`
	OperatorUsername string  `json:"operator_username"`
	EntryID          *string `json:"entry_id,omitempty"` // required for LEDGER_REVERSAL; defaults to the exception's entry
}

// CreateProposalHandler records a PENDING correction proposal; an OPEN case moves to UNDER_REVIEW.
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
	case strings.TrimSpace(req.Reason) == "" || len([]rune(req.Reason)) > maxTextLength || strings.ContainsRune(req.Reason, 0):
		invalid = "reason is required: at most 2000 characters, no NUL character"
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
		writeProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid Proposal", invalid)
		return
	}

	s.runIdempotent(w, r, "POST /api/v1/exceptions/"+id+"/correction-proposals", raw, http.StatusCreated,
		func(ctx context.Context, tx *sql.Tx) (any, error) {
			status, err := lockOpenException(ctx, tx, id, nil)
			if err != nil {
				return nil, err
			}
			entryID := req.EntryID
			if req.ActionType == "LEDGER_REVERSAL" {
				if entryID == nil {
					var e sql.NullString
					if err := tx.QueryRowContext(ctx, `SELECT entry_id::text FROM exceptions WHERE id = $1`, id).Scan(&e); err != nil {
						return nil, err
					}
					if e.Valid {
						entryID = &e.String
					}
				}
				if entryID == nil {
					return nil, &apiError{http.StatusBadRequest, "VALIDATION_ERROR", "Invalid Proposal",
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

// DecideProposalRequest is the body of the approve and reject endpoints.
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
	if !ok || !verifiedOperator(w, r, &req.OperatorUsername) {
		return
	}
	if !validText(w, r, "notes", req.Notes) {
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
			// Same lock order as every other writer: exception row first, then its proposal.
			if _, err := lockOpenException(ctx, tx, exceptionID, nil); err != nil {
				return nil, err
			}
			p, err := scanProposal(tx.QueryRowContext(ctx,
				`SELECT `+proposalColumns+` FROM correction_proposals WHERE id = $1 FOR UPDATE`, id))
			if err != nil {
				return nil, err
			}
			if p.Status != "PENDING" {
				return nil, conflictError("Proposal Already Decided",
					fmt.Sprintf("Proposal %s is already %s", id, p.Status))
			}
			if decision == "APPROVED" && strings.EqualFold(p.ProposedBy, req.OperatorUsername) {
				return nil, &apiError{http.StatusForbidden, "FORBIDDEN", "Self Approval Not Allowed",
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
				var accountID, referenceID string
				if err := tx.QueryRowContext(ctx, `SELECT account_id::text, reference_id::text FROM exceptions WHERE id = $1`,
					exceptionID).Scan(&accountID, &referenceID); err != nil {
					return nil, err
				}
				data := map[string]any{
					"proposal_id":  p.ID,
					"exception_id": exceptionID,
					"account_id":   accountID,
					"reference_id": referenceID,
					"action_type":  p.ActionType,
					"amount":       p.Amount,
					"reason":       p.Reason,
					"proposed_by":  p.ProposedBy,
					"approved_by":  req.OperatorUsername,
				}
				if p.ActionType == "LEDGER_REVERSAL" {
					// The case stays UNDER_REVIEW: S2 still has to consume the approval and post
					// the reversal. An operator closes the case afterwards.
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
				} else if _, err := updateExceptionTx(ctx, tx, exceptionID, "RESOLVED", &req.Notes, &req.OperatorUsername); err != nil {
					return nil, err
				}
				env := EventEnvelope{
					EventID:       uuid.NewString(),
					EventType:     EventTypeCorrectionApproved,
					EventVersion:  1,
					OccurredAt:    time.Now().UTC().Format(time.RFC3339Nano),
					Producer:      ProducerReconciliation,
					CorrelationID: cid,
					AggregateID:   exceptionID,
					Data:          data,
				}
				if err := insertOutboxEventTx(ctx, tx, RoutingKeyCorrectionApproved, env); err != nil {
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
	p, err := scanProposal(s.db.QueryRowContext(r.Context(),
		`SELECT `+proposalColumns+` FROM correction_proposals WHERE id = $1`, id))
	if errors.Is(err, sql.ErrNoRows) {
		writeProblem(w, r, http.StatusNotFound, "NOT_FOUND", "Proposal Not Found", "No proposal found with id "+id)
		return
	}
	if err != nil {
		writeDBError(w, r, err, "Database Error")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(p)
}

// parsePageParams validates ?limit= and ?cursor= (GEN-09).
func parsePageParams(w http.ResponseWriter, r *http.Request, defaultLimit int) (int, *exceptionCursor, bool) {
	q := r.URL.Query()
	limit := defaultLimit
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxExceptionsLimit {
			writeProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid limit",
				fmt.Sprintf("limit must be an integer between 1 and %d", maxExceptionsLimit))
			return 0, nil, false
		}
		limit = n
	}
	var cursor *exceptionCursor
	if v := q.Get("cursor"); v != "" {
		c, err := decodeExceptionCursor(v)
		if err != nil {
			writeProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid cursor",
				"cursor is not a valid token")
			return 0, nil, false
		}
		cursor = &c
	}
	return limit, cursor, true
}

// ListProposalsHandler serves GET /api/v1/exceptions/{id}/correction-proposals, oldest first.
func (s *Server) ListProposalsHandler(w http.ResponseWriter, r *http.Request) {
	id, ok := pathUUID(w, r, "Exception")
	if !ok {
		return
	}
	limit, cursor, ok := parsePageParams(w, r, defaultExceptionsLimit)
	if !ok {
		return
	}
	var exists bool
	if err := s.db.QueryRowContext(r.Context(), `SELECT EXISTS(SELECT 1 FROM exceptions WHERE id = $1)`, id).Scan(&exists); err != nil {
		writeDBError(w, r, err, "Database Error")
		return
	}
	if !exists {
		writeProblem(w, r, http.StatusNotFound, "NOT_FOUND", "Exception Not Found", "No exception found with id "+id)
		return
	}

	query := `SELECT ` + proposalColumns + ` FROM correction_proposals WHERE exception_id = $1`
	args := []any{id, limit + 1}
	if cursor != nil {
		query += ` AND (created_at, id) > ($3::timestamptz, $4::uuid)`
		args = append(args, cursor.CreatedAt, cursor.ID)
	}
	query += ` ORDER BY created_at, id LIMIT $2`

	rows, err := s.db.QueryContext(r.Context(), query, args...)
	if err != nil {
		writeDBError(w, r, err, "Database Error")
		return
	}
	defer rows.Close()
	items := make([]CorrectionProposal, 0)
	for rows.Next() {
		p, err := scanProposal(rows)
		if err != nil {
			writeDBError(w, r, err, "Database Error")
			return
		}
		items = append(items, p)
	}
	if err := rows.Err(); err != nil {
		writeDBError(w, r, err, "Database Error")
		return
	}
	var next *string
	if len(items) > limit {
		items = items[:limit]
		last := items[limit-1]
		token := exceptionCursor{CreatedAt: last.CreatedAt, ID: last.ID}.encode()
		next = &token
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "next_cursor": next})
}
