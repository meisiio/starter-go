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

	"example.com/softwarelab/starter/internal/auth"
	"example.com/softwarelab/starter/internal/clients"
	"example.com/softwarelab/starter/internal/domain"
	"example.com/softwarelab/starter/internal/logging"
	"example.com/softwarelab/starter/internal/store"
	"github.com/google/uuid"
)

// Approval is the human approval evidence S2 reads and consumes (CSTAR-31).
type Approval struct {
	ApprovalID string        `json:"approval_id"`
	CaseID     string        `json:"case_id"`
	Status     string        `json:"status"` // APPROVED | CONSUMED | REVOKED | EXPIRED
	EntryID    string        `json:"entry_id"`
	Amount     clients.Money `json:"amount"`
	ApprovedBy string        `json:"approved_by"`
	ApprovedAt time.Time     `json:"approved_at"`
	ExpiresAt  time.Time     `json:"expires_at"`
	ConsumedAt *time.Time    `json:"consumed_at,omitempty"`
}

const approvalColumns = `approval_id::text, case_id::text, entry_id::text, amount, currency, status,
	approved_by, approved_at, expires_at, consumed_at`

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
	m := s.Cfg.ApprovalTTLMinutes
	if m <= 0 {
		m = 30
	}
	return time.Duration(m) * time.Minute
}

func (s *Server) verifyReversalAgainstLedger(w http.ResponseWriter, r *http.Request, proposalID string) bool {
	if s.DB == nil {
		return true
	}
	var action, status string
	var entryID, caseEntryID sql.NullString
	var caseRef string
	var amount int64
	err := s.DB.QueryRowContext(r.Context(),
		`SELECT p.action_type, p.status, p.entry_id::text, p.amount, e.reference_id::text, e.entry_id::text
		 FROM correction_proposals p JOIN exceptions e ON e.id = p.exception_id WHERE p.id = $1`, proposalID).
		Scan(&action, &status, &entryID, &amount, &caseRef, &caseEntryID)
	if err != nil || action != "LEDGER_REVERSAL" || status != "PENDING" || !entryID.Valid {
		return true
	}
	if s.S2Client == nil {
		WriteProblem(w, r, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Service Unavailable",
			"S2 ledger client is not configured; cannot verify the entry to reverse")
		return false
	}
	entry, err := s.S2Client.FetchJournalEntry(r.Context(), entryID.String)
	if err != nil {
		var pe *clients.S2ProblemError
		if errors.As(err, &pe) && pe.StatusCode == http.StatusNotFound {
			WriteProblem(w, r, http.StatusConflict, "CONFLICT", "Ledger Entry Not Found",
				fmt.Sprintf("Ledger entry %s does not exist in S2; no approval was issued", entryID.String))
			return false
		}
		writeUpstreamError(w, r, s.serviceName(), "S2-LDG", err)
		return false
	}
	entryRef := entryID.String
	if entry.ReferenceID != nil && *entry.ReferenceID != "" {
		entryRef = *entry.ReferenceID
	}
	if entryID.String != caseEntryID.String && domain.DeterministicUUID(entryRef) != caseRef {
		WriteProblem(w, r, http.StatusConflict, "CONFLICT", "Unrelated Ledger Entry",
			fmt.Sprintf("Ledger entry %s does not belong to the reference of this exception; no approval was issued", entryID.String))
		return false
	}
	if got := entry.DebitTotal(); got != amount {
		WriteProblem(w, r, http.StatusConflict, "CONFLICT", "Amount Mismatch",
			fmt.Sprintf("The proposal amount %d IRR differs from the debit total of entry %s in S2 (%d IRR); no approval was issued",
				amount, entryID.String, got))
		return false
	}
	return true
}

// GetApprovalHandler serves GET /api/v1/approvals/{id}.
func (s *Server) GetApprovalHandler(w http.ResponseWriter, r *http.Request) {
	id, ok := pathUUID(w, r, "Approval")
	if !ok {
		return
	}
	a, err := scanApproval(s.DB.QueryRowContext(r.Context(),
		`SELECT `+approvalColumns+` FROM reversal_approvals WHERE approval_id = $1`, id))
	if errors.Is(err, sql.ErrNoRows) {
		WriteProblem(w, r, http.StatusNotFound, "NOT_FOUND", "Approval Not Found", "No approval found with id "+id)
		return
	}
	if err != nil {
		writeDBError(w, r, s.serviceName(), err, "Database Error")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(a)
}

// ConsumeApprovalRequest is the body of POST /api/v1/approvals/{id}/consume.
type ConsumeApprovalRequest struct {
	CaseID   string `json:"case_id"`
	EntryID  string `json:"entry_id"`
	Amount   *int64 `json:"amount"`
	Currency string `json:"currency"`
}

// ConsumeApprovalResponse is returned on success and on every replay.
type ConsumeApprovalResponse struct {
	ApprovalID string    `json:"approval_id"`
	CaseID     string    `json:"case_id"`
	EntryID    string    `json:"entry_id"`
	Amount     int64     `json:"amount"`
	Currency   string    `json:"currency"`
	Status     string    `json:"status"`
	ApprovedBy string    `json:"approved_by"`
	ApprovedAt time.Time `json:"approved_at"`
}

// ConsumeApprovalHandler atomically validates and consumes an approval (S2).
func (s *Server) ConsumeApprovalHandler(w http.ResponseWriter, r *http.Request) {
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
	if err1 != nil || err2 != nil || req.Amount == nil || *req.Amount <= 0 || req.Currency == "" {
		WriteProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid Body",
			`case_id and entry_id must be UUIDs, amount a positive integer and currency a code such as "IRR"`)
		return
	}
	hash := store.CanonicalRequestHash(raw)

	s.runIdempotent(w, r, "POST /api/v1/approvals/"+id+"/consume", raw, http.StatusOK,
		func(ctx context.Context, tx *sql.Tx) (any, error) {
			var storedKey, storedHash sql.NullString
			var storedResp []byte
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
					return nil, &APIError{http.StatusConflict, "IDEMPOTENCY_KEY_REUSED", "Idempotency Key Reused",
						"This Idempotency-Key was already used with a different request payload"}
				}
				return json.RawMessage(storedResp), nil
			}
			if caseID.String() != a.CaseID || entryID.String() != a.EntryID ||
				*req.Amount != a.Amount.Amount || req.Currency != a.Amount.Currency {
				return nil, &APIError{http.StatusForbidden, "FORBIDDEN", "Approval Mismatch",
					"case_id, entry_id, amount and currency must match the approval"}
			}
			switch a.Status {
			case "REVOKED":
				return nil, conflictError("Approval Revoked", fmt.Sprintf("Approval %s was revoked", id))
			case "EXPIRED":
				return nil, conflictError("Approval Expired", fmt.Sprintf("Approval %s expired at %s", id, a.ExpiresAt.Format(time.RFC3339)))
			}
			resp, err := json.Marshal(ConsumeApprovalResponse{
				ApprovalID: a.ApprovalID, CaseID: a.CaseID, EntryID: a.EntryID,
				Amount: a.Amount.Amount, Currency: a.Amount.Currency,
				Status: "CONSUMED", ApprovedBy: a.ApprovedBy, ApprovedAt: a.ApprovedAt,
			})
			if err != nil {
				return nil, err
			}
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
	if !ok || !verifiedOperator(w, r, &req.OperatorUsername) || !validText(w, r, "notes", req.Notes) {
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
				return nil, conflictError("Approval Not Revocable", fmt.Sprintf("Approval %s is already %s", id, a.Status))
			}
			return scanApproval(tx.QueryRowContext(ctx, `
				UPDATE reversal_approvals SET status = 'REVOKED', revoked_by = $2, revoked_at = NOW()
				WHERE approval_id = $1 RETURNING `+approvalColumns, id, req.OperatorUsername))
		})
}

// reversalWriteTimeout covers the S2 retries of one reversal.
const reversalWriteTimeout = 45 * time.Second

// ExecuteApprovalHandler asks S2 to post the reversal and marks the exception RESOLVED only after S2 succeeds.
func (s *Server) ExecuteApprovalHandler(w http.ResponseWriter, r *http.Request) {
	id, ok := pathUUID(w, r, "Approval")
	if !ok {
		return
	}
	key, ok := requireIdempotencyKey(w, r)
	if !ok {
		return
	}
	actor := auth.OperatorName(r)
	if actor == "" {
		WriteProblem(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "Unauthorized", "Valid credentials are required")
		return
	}
	var reason string
	a, err := scanApproval(s.DB.QueryRowContext(r.Context(), `
		SELECT `+strings.ReplaceAll(approvalColumns, "\n", " ")+`, (SELECT reason FROM correction_proposals p WHERE p.id = proposal_id)
		FROM reversal_approvals WHERE approval_id = $1`, id), &reason)
	if errors.Is(err, sql.ErrNoRows) {
		WriteProblem(w, r, http.StatusNotFound, "NOT_FOUND", "Approval Not Found", "No approval found with id "+id)
		return
	}
	if err != nil {
		writeDBError(w, r, s.serviceName(), err, "Database Error")
		return
	}
	switch a.Status {
	case "REVOKED":
		WriteProblem(w, r, http.StatusConflict, "CONFLICT", "Approval Revoked", fmt.Sprintf("Approval %s was revoked", id))
		return
	case "EXPIRED":
		WriteProblem(w, r, http.StatusConflict, "CONFLICT", "Approval Expired", fmt.Sprintf("Approval %s expired", id))
		return
	}
	if s.S2Client == nil {
		WriteProblem(w, r, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Service Unavailable", "S2 ledger client is not configured")
		return
	}
	// Once S2 is asked to move money, a client disconnect must not stop us from closing the case.
	ctx := context.WithoutCancel(r.Context())
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(reversalWriteTimeout))
	status, body, err := s.S2Client.ReverseEntry(ctx, key, a.EntryID,
		clients.ReverseRequest{Reason: reason, CaseID: a.CaseID, ApprovalID: a.ApprovalID, EntryID: a.EntryID, Amount: a.Amount})
	if err != nil {
		var pe *clients.S2ProblemError
		if errors.As(err, &pe) {
			if pe.StatusCode == http.StatusUnauthorized || pe.StatusCode == http.StatusForbidden {
				writeUpstreamError(w, r, s.serviceName(), "S2-LDG", err)
				return
			}
			WriteProblem(w, r, pe.StatusCode, pe.Code, pe.Title, pe.Detail)
			return
		}
		writeUpstreamError(w, r, s.serviceName(), "S2-LDG", err)
		return
	}

	// Only close the exception AFTER S2 confirms the reversal entry was posted (2xx).
	if status >= 200 && status < 300 {
		note := fmt.Sprintf("Reversal posted in S2 via approval %s", a.ApprovalID)
		var parsed struct {
			ReversalEntryID string `json:"reversal_entry_id"`
			EntryID         string `json:"entry_id"`
		}
		if json.Unmarshal(body, &parsed) == nil {
			if parsed.ReversalEntryID != "" {
				note = fmt.Sprintf("Reversal posted in S2 (reversal_entry_id=%s, approval=%s)", parsed.ReversalEntryID, a.ApprovalID)
			} else if parsed.EntryID != "" {
				note = fmt.Sprintf("Reversal posted in S2 (entry_id=%s, approval=%s)", parsed.EntryID, a.ApprovalID)
			}
		}
		dbCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if _, err := s.DB.ExecContext(dbCtx, `
			UPDATE exceptions
			SET status = 'RESOLVED',
			    resolution_notes = $2,
			    resolved_by = $3,
			    version = version + 1,
			    updated_at = NOW()
			WHERE id = $1 AND status IN ('OPEN', 'UNDER_REVIEW')
		`, a.CaseID, note, actor); err != nil {
			logging.LogJSONContext(ctx, "ERROR", s.serviceName(), correlationID(r), "reversal posted but case not closed",
				map[string]any{"approval_id": a.ApprovalID, "case_id": a.CaseID, "error": err.Error()})
			WriteProblem(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "Case Not Closed",
				"S2 posted the reversal but the case could not be closed. Retry with the same Idempotency-Key.")
			return
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
