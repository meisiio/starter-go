package main

// Human approval evidence for ledger reversals (CSTAR-31).
//
//   S6: operator proposes LEDGER_REVERSAL -> second operator approves -> approval_id (APPROVED)
//   S6 -> S2: POST reverse (Idempotency-Key K, case_id, approval_id)       [execute]
//   S2 -> S6: POST /approvals/{approval_id}/consume (same key K)           [atomic, one-time]
//   S2: posts the reversal and commits.
//
// Rules agreed with S2:
//   - amount = sum of the DEBIT lines of the original entry; full reversal only
//   - one approval_id is valid for exactly one entry and is consumed at most once
//   - the consume key is the Idempotency-Key of the reverse request; repeating consume with
//     the same key and body returns the first answer, also when that answer was lost
//   - a successful consume is never undone; there is deliberately no "release" in this version
//   - if S6 cannot be reached, S2 does not post (fail closed)

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Approval is the evidence S2 reads and consumes.
type Approval struct {
	ApprovalID string     `json:"approval_id"`
	CaseID     string     `json:"case_id"`
	Status     string     `json:"status"` // APPROVED | CONSUMED | REVOKED | EXPIRED
	EntryID    string     `json:"entry_id"`
	Amount     Money      `json:"amount"`
	ApprovedBy string     `json:"approved_by"`
	ApprovedAt time.Time  `json:"approved_at"`
	ExpiresAt  time.Time  `json:"expires_at"`
	ConsumedAt *time.Time `json:"consumed_at,omitempty"`
}

const approvalColumns = `approval_id::text, case_id::text, entry_id::text, amount, currency, status,
	approved_by, approved_at, expires_at, consumed_at`

// scanApproval reads approvalColumns (plus extra destinations) and reports EXPIRED for an
// APPROVED row whose expires_at has passed. The stored status stays APPROVED.
func scanApproval(row interface{ Scan(...any) error }, extra ...any) (Approval, error) {
	var a Approval
	dest := append([]any{&a.ApprovalID, &a.CaseID, &a.EntryID, &a.Amount.Amount, &a.Amount.Currency, &a.Status,
		&a.ApprovedBy, &a.ApprovedAt, &a.ExpiresAt, &a.ConsumedAt}, extra...)
	if err := row.Scan(dest...); err != nil {
		return a, err
	}
	a.Amount.Currency = strings.TrimSpace(a.Amount.Currency)
	a.ApprovedAt, a.ExpiresAt = a.ApprovedAt.UTC(), a.ExpiresAt.UTC()
	if a.ConsumedAt != nil {
		t := a.ConsumedAt.UTC()
		a.ConsumedAt = &t
	}
	if a.Status == "APPROVED" && !a.ExpiresAt.After(time.Now()) {
		a.Status = "EXPIRED"
	}
	return a, nil
}

func (s *Server) approvalTTL() time.Duration {
	m := s.cfg.ApprovalTTLMinutes
	if m <= 0 {
		m = 30
	}
	return time.Duration(m) * time.Minute
}

// requireServiceToken authenticates S2 (scope approvals.consume). With no token configured
// every request is rejected, so a misconfigured deployment fails closed.
func (s *Server) requireServiceToken(w http.ResponseWriter, r *http.Request) bool {
	want := "Bearer " + s.cfg.ApprovalsToken
	got := r.Header.Get("Authorization")
	if s.cfg.ApprovalsToken == "" || subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeProblem(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "Unauthorized",
			"A valid service token for scope approvals.consume is required")
		return false
	}
	return true
}

func requireIdempotencyKey(w http.ResponseWriter, r *http.Request) (string, bool) {
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" {
		writeProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Missing Idempotency-Key",
			"The Idempotency-Key header is required")
	}
	return key, key != ""
}

// verifyReversalAgainstLedger runs before a LEDGER_REVERSAL proposal is approved: the approved
// amount must equal the debit total of the entry as S2 reports it right now. If S2 cannot be
// asked, no approval is issued. It writes the error response itself and returns false then.
func (s *Server) verifyReversalAgainstLedger(w http.ResponseWriter, r *http.Request, proposalID string) bool {
	if s.db == nil {
		return true // the transaction reports the missing database
	}
	var action, status string
	var entryID sql.NullString
	var amount int64
	err := s.db.QueryRowContext(r.Context(),
		`SELECT action_type, status, entry_id::text, amount FROM correction_proposals WHERE id = $1`, proposalID).
		Scan(&action, &status, &entryID, &amount)
	if err != nil || action != "LEDGER_REVERSAL" || status != "PENDING" || !entryID.Valid {
		return true // not found / not a reversal / replay of a decided proposal: handled in the transaction
	}
	if s.s2Client == nil {
		writeProblem(w, r, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Service Unavailable",
			"S2 ledger client is not configured; cannot verify the entry to reverse")
		return false
	}
	entry, err := s.s2Client.FetchJournalEntry(r.Context(), entryID.String)
	if err != nil {
		var pe *S2ProblemError
		if errors.As(err, &pe) && pe.StatusCode == http.StatusNotFound {
			writeProblem(w, r, http.StatusConflict, "CONFLICT", "Ledger Entry Not Found",
				fmt.Sprintf("Ledger entry %s does not exist in S2; no approval was issued", entryID.String))
			return false
		}
		writeUpstreamError(w, r, "S2-LDG", err)
		return false
	}
	if got := entry.DebitTotal(); got != amount {
		writeProblem(w, r, http.StatusConflict, "CONFLICT", "Amount Mismatch",
			fmt.Sprintf("The proposal amount %d IRR differs from the debit total of entry %s in S2 (%d IRR); no approval was issued",
				amount, entryID.String, got))
		return false
	}
	return true
}

// GetApprovalHandler serves GET /api/v1/approvals/{id}: a read-only view for the first check
// and for display. The authoritative check is consume.
func (s *Server) GetApprovalHandler(w http.ResponseWriter, r *http.Request) {
	if !s.requireServiceToken(w, r) {
		return
	}
	id, ok := pathUUID(w, r, "Approval")
	if !ok {
		return
	}
	a, err := scanApproval(s.db.QueryRowContext(r.Context(),
		`SELECT `+approvalColumns+` FROM reversal_approvals WHERE approval_id = $1`, id))
	if errors.Is(err, sql.ErrNoRows) {
		writeProblem(w, r, http.StatusNotFound, "NOT_FOUND", "Approval Not Found", "No approval found with id "+id)
		return
	}
	if err != nil {
		writeDBError(w, r, err, "Database Error")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(a)
}

// ConsumeApprovalRequest is the body of POST /api/v1/approvals/{id}/consume.
type ConsumeApprovalRequest struct {
	CaseID   string `json:"case_id"`
	EntryID  string `json:"entry_id"`
	Amount   *int64 `json:"amount"` // flat, as agreed with S2 (contract 3.0.0)
	Currency string `json:"currency"`
}

// ConsumeApprovalResponse is returned on success (and on every replay).
type ConsumeApprovalResponse struct {
	ApprovalID string    `json:"approval_id"`
	CaseID     string    `json:"case_id"`
	EntryID    string    `json:"entry_id"`
	Amount     int64     `json:"amount"`
	Currency   string    `json:"currency"`
	Status     string    `json:"status"` // CONSUMED
	ApprovedBy string    `json:"approved_by"`
	ApprovedAt time.Time `json:"approved_at"`
}

// ConsumeApprovalHandler atomically validates and consumes an approval.
//
//	401 bad token | 400 invalid body / missing key | 404 unknown approval
//	403 case/entry/amount/currency do not match the approval
//	409 revoked, expired, already consumed with another key, or same key with another body
func (s *Server) ConsumeApprovalHandler(w http.ResponseWriter, r *http.Request) {
	if !s.requireServiceToken(w, r) {
		return
	}
	id, ok := pathUUID(w, r, "Approval")
	if !ok {
		return
	}
	key, ok := requireIdempotencyKey(w, r)
	if !ok {
		return
	}
	var req ConsumeApprovalRequest
	raw, ok := decodeBody(w, r, &req)
	if !ok {
		return
	}
	caseID, err1 := uuid.Parse(req.CaseID)
	entryID, err2 := uuid.Parse(req.EntryID)
	if err1 != nil || err2 != nil || req.Amount == nil || *req.Amount < 0 || req.Currency == "" {
		writeProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid Body",
			`case_id and entry_id must be UUIDs, amount an integer and currency a code such as "IRR"`)
		return
	}
	hash := canonicalRequestHash(raw)

	s.runIdempotent(w, r, "POST /api/v1/approvals/"+id+"/consume", raw, http.StatusOK,
		func(ctx context.Context, tx *sql.Tx) (any, error) {
			var (
				storedKey, storedHash sql.NullString
				storedResp            []byte
			)
			a, err := scanApproval(tx.QueryRowContext(ctx, `
				SELECT `+approvalColumns+`, consume_key, consume_hash, consume_response
				FROM reversal_approvals WHERE approval_id = $1 FOR UPDATE`, id),
				&storedKey, &storedHash, &storedResp)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, notFoundError("Approval", id)
			}
			if err != nil {
				return nil, err
			}

			if a.Status == "CONSUMED" {
				if storedKey.String != key {
					return nil, conflictError("Approval Already Consumed",
						fmt.Sprintf("Approval %s was already consumed by another operation", id))
				}
				if storedHash.String != hash {
					return nil, &apiError{http.StatusConflict, "IDEMPOTENCY_KEY_REUSED", "Idempotency Key Reused",
						"This Idempotency-Key was already used with a different request payload"}
				}
				// Same operation, answer lost or retried: return the first answer again.
				return json.RawMessage(storedResp), nil
			}

			if caseID.String() != a.CaseID || entryID.String() != a.EntryID ||
				*req.Amount != a.Amount.Amount || req.Currency != a.Amount.Currency {
				return nil, &apiError{http.StatusForbidden, "FORBIDDEN", "Approval Mismatch",
					"case_id, entry_id, amount and currency must match the approval"}
			}
			switch a.Status {
			case "REVOKED":
				return nil, conflictError("Approval Revoked", fmt.Sprintf("Approval %s was revoked", id))
			case "EXPIRED":
				return nil, conflictError("Approval Expired", fmt.Sprintf("Approval %s expired at %s", id, a.ExpiresAt.Format(time.RFC3339)))
			}

			resp, err := json.Marshal(ConsumeApprovalResponse{
				ApprovalID: a.ApprovalID, CaseID: a.CaseID, EntryID: a.EntryID, Amount: a.Amount.Amount, Currency: a.Amount.Currency,
				Status: "CONSUMED", ApprovedBy: a.ApprovedBy, ApprovedAt: a.ApprovedAt,
			})
			if err != nil {
				return nil, err
			}
			// The unique indexes on consume_key and (entry_id WHERE CONSUMED) turn a second
			// consume of the same key or entry into a 409 even if the row lock were bypassed.
			if _, err := tx.ExecContext(ctx, `
				UPDATE reversal_approvals
				SET status = 'CONSUMED', consumed_at = NOW(), consume_key = $2, consume_hash = $3, consume_response = $4::jsonb
				WHERE approval_id = $1`, id, key, hash, string(resp)); err != nil {
				return nil, err
			}
			return json.RawMessage(resp), nil
		})
}

// RevokeApprovalRequest is the body of POST /api/v1/approvals/{id}/revoke.
type RevokeApprovalRequest struct {
	OperatorUsername string `json:"operator_username"`
	Notes            string `json:"notes"`
}

// RevokeApprovalHandler withdraws an approval that has not been consumed.
func (s *Server) RevokeApprovalHandler(w http.ResponseWriter, r *http.Request) {
	id, ok := pathUUID(w, r, "Approval")
	if !ok {
		return
	}
	var req RevokeApprovalRequest
	raw, ok := decodeBody(w, r, &req)
	if !ok || !validOperator(w, r, &req.OperatorUsername) {
		return
	}
	if strings.TrimSpace(req.Notes) == "" {
		writeProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Missing Fields", "notes is required")
		return
	}
	s.runIdempotent(w, r, "POST /api/v1/approvals/"+id+"/revoke", raw, http.StatusOK,
		func(ctx context.Context, tx *sql.Tx) (any, error) {
			a, err := scanApproval(tx.QueryRowContext(ctx,
				`SELECT `+approvalColumns+` FROM reversal_approvals WHERE approval_id = $1 FOR UPDATE`, id))
			if errors.Is(err, sql.ErrNoRows) {
				return nil, notFoundError("Approval", id)
			}
			if err != nil {
				return nil, err
			}
			if a.Status == "CONSUMED" || a.Status == "REVOKED" {
				return nil, conflictError("Approval Not Revocable",
					fmt.Sprintf("Approval %s is already %s", id, a.Status))
			}
			return scanApproval(tx.QueryRowContext(ctx, `
				UPDATE reversal_approvals SET status = 'REVOKED', revoked_by = $2, revoked_at = NOW()
				WHERE approval_id = $1 RETURNING `+approvalColumns, id, req.OperatorUsername))
		})
}

// ExecuteApprovalHandler asks S2 to post the reversal for an approved case. S2 consumes the
// approval itself with the same Idempotency-Key. Repeating the call with the same key after a
// timeout is the recovery path.
func (s *Server) ExecuteApprovalHandler(w http.ResponseWriter, r *http.Request) {
	id, ok := pathUUID(w, r, "Approval")
	if !ok {
		return
	}
	key, ok := requireIdempotencyKey(w, r)
	if !ok {
		return
	}
	var reason string
	a, err := scanApproval(s.db.QueryRowContext(r.Context(), `
		SELECT `+strings.ReplaceAll(approvalColumns, "\n", " ")+`, (SELECT reason FROM correction_proposals p WHERE p.id = proposal_id)
		FROM reversal_approvals WHERE approval_id = $1`, id), &reason)
	if errors.Is(err, sql.ErrNoRows) {
		writeProblem(w, r, http.StatusNotFound, "NOT_FOUND", "Approval Not Found", "No approval found with id "+id)
		return
	}
	if err != nil {
		writeDBError(w, r, err, "Database Error")
		return
	}
	switch a.Status {
	case "REVOKED":
		writeProblem(w, r, http.StatusConflict, "CONFLICT", "Approval Revoked", fmt.Sprintf("Approval %s was revoked", id))
		return
	case "EXPIRED":
		writeProblem(w, r, http.StatusConflict, "CONFLICT", "Approval Expired", fmt.Sprintf("Approval %s expired", id))
		return
	}
	if s.s2Client == nil {
		writeProblem(w, r, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Service Unavailable",
			"S2 ledger client is not configured")
		return
	}
	// CONSUMED is allowed on purpose: the first attempt may have been consumed with its answer lost.
	status, body, err := s.s2Client.ReverseEntry(r.Context(), key, a.EntryID,
		ReverseRequest{Reason: reason, CaseID: a.CaseID, ApprovalID: a.ApprovalID,
			EntryID: a.EntryID, Amount: a.Amount.Amount, Currency: a.Amount.Currency})
	if err != nil {
		var pe *S2ProblemError
		if errors.As(err, &pe) {
			writeProblem(w, r, pe.StatusCode, pe.Code, pe.Title, pe.Detail)
			return
		}
		writeUpstreamError(w, r, "S2-LDG", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
