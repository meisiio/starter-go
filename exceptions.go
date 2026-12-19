package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/uuid"
)

// ResolveExceptionRequest matches OpenAPI ResolveExceptionRequest (with optional optimistic lock version).
type ResolveExceptionRequest struct {
	Action           string `json:"action"`
	Notes            string `json:"notes"`
	OperatorUsername string `json:"operator_username"`
	Version          *int   `json:"version,omitempty"`
}

func mapDiscrepancyType(dbType string) string {
	switch dbType {
	case "MISSING_IN_SETTLEMENT":
		return "MISSING_IN_GATEWAY"
	case "STATUS_CONFLICT":
		return "STATUS_MISMATCH"
	default:
		return dbType
	}
}

func mapResolveActionToStatus(action string) (string, bool) {
	switch strings.ToUpper(strings.TrimSpace(action)) {
	case "RESOLVED", "ADJUSTED":
		return "RESOLVED", true
	case "DISMISSED":
		return "DISMISSED", true
	default:
		return "", false
	}
}

// GetExceptionHandler serves GET /api/v1/exceptions/{id}.
func (s *Server) GetExceptionHandler(w http.ResponseWriter, r *http.Request) {
	idStr := r.PathValue("id")
	if _, err := uuid.Parse(idStr); err != nil {
		writeProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid Exception ID",
			fmt.Sprintf("Invalid exception UUID format: %q", idStr))
		return
	}
	if s.db == nil {
		writeProblem(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "Database Error", "database not initialized")
		return
	}

	var d Discrepancy
	var dbType, currency string
	var ledgerAmt, gatewayAmt, diffAmt int64
	err := s.db.QueryRowContext(r.Context(), `
		SELECT id::text,
		       COALESCE(job_id::text, ''),
		       account_id::text,
		       reference_id::text,
		       discrepancy_type,
		       status,
		       expected_amount, actual_amount, difference_amount, currency,
		       resolution_notes, resolved_by, version, created_at
		FROM exceptions
		WHERE id = $1
	`, idStr).Scan(
		&d.ID, &d.JobID, &d.AccountID, &d.TransactionReference, &dbType, &d.Status,
		&ledgerAmt, &gatewayAmt, &diffAmt, &currency,
		&d.ResolutionNotes, &d.ResolvedBy, &d.Version, &d.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		writeProblem(w, r, http.StatusNotFound, "NOT_FOUND", "Exception Not Found",
			fmt.Sprintf("No exception found with id %s", idStr))
		return
	}
	if err != nil {
		writeDBError(w, r, err, "Database Error")
		return
	}

	d.Type = mapDiscrepancyType(dbType)
	d.LedgerAmount = Money{Amount: ledgerAmt, Currency: strings.TrimSpace(currency)}
	d.GatewayAmount = Money{Amount: gatewayAmt, Currency: strings.TrimSpace(currency)}
	d.DifferenceAmount = Money{Amount: diffAmt, Currency: strings.TrimSpace(currency)}
	d.Description = fmt.Sprintf("%s: expected %d %s, actual %d", dbType, ledgerAmt, strings.TrimSpace(currency), gatewayAmt)

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(d)
}

// ResolveExceptionHandler serves PATCH /api/v1/exceptions/{id}/resolve (RCN-FR-04).
// The row is locked first, so the status, the optional optimistic-lock version and the
// "no pending correction proposal" rule are all checked against the same state, also
// across multiple instances. Honors Idempotency-Key (GEN-07).
func (s *Server) ResolveExceptionHandler(w http.ResponseWriter, r *http.Request) {
	id, ok := pathUUID(w, r, "Exception")
	if !ok {
		return
	}
	var req ResolveExceptionRequest
	raw, ok := decodeBody(w, r, &req)
	if !ok {
		return
	}
	targetStatus, valid := mapResolveActionToStatus(req.Action)
	if !valid {
		writeProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid Action",
			"action must be one of RESOLVED, DISMISSED, ADJUSTED")
		return
	}
	if strings.TrimSpace(req.Notes) == "" || strings.TrimSpace(req.OperatorUsername) == "" {
		writeProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Missing Fields",
			"notes and operator_username are required")
		return
	}
	if req.Version != nil && *req.Version < 1 {
		writeProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid Version",
			"version must be a positive integer")
		return
	}

	s.runIdempotent(w, r, "PATCH /api/v1/exceptions/"+id+"/resolve", raw, http.StatusOK,
		func(ctx context.Context, tx *sql.Tx) (any, error) {
			if _, err := lockOpenException(ctx, tx, id, req.Version); err != nil {
				return nil, err
			}
			var pending bool
			if err := tx.QueryRowContext(ctx, `
				SELECT EXISTS(SELECT 1 FROM correction_proposals WHERE exception_id = $1 AND status = 'PENDING')
			`, id).Scan(&pending); err != nil {
				return nil, err
			}
			if pending {
				return nil, conflictError("Correction Proposal Pending",
					fmt.Sprintf("Exception %s has a correction proposal awaiting approval. Approve or reject it first.", id))
			}
			var outstanding bool
			if err := tx.QueryRowContext(ctx, `
				SELECT EXISTS(SELECT 1 FROM reversal_approvals
				              WHERE case_id = $1 AND status = 'APPROVED' AND expires_at > NOW())
			`, id).Scan(&outstanding); err != nil {
				return nil, err
			}
			if outstanding {
				return nil, conflictError("Reversal Approval Outstanding",
					fmt.Sprintf("Exception %s has an unexpired reversal approval. Revoke it or wait until it is consumed or expires.", id))
			}
			return updateExceptionTx(ctx, tx, id, targetStatus, &req.Notes, &req.OperatorUsername)
		})
}
