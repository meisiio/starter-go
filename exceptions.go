package main

import (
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
		       reference_id::text,
		       discrepancy_type,
		       status,
		       expected_amount, actual_amount, difference_amount, currency,
		       resolution_notes, resolved_by, version, created_at
		FROM exceptions
		WHERE id = $1
	`, idStr).Scan(
		&d.ID, &d.JobID, &d.TransactionReference, &dbType, &d.Status,
		&ledgerAmt, &gatewayAmt, &diffAmt, &currency,
		&d.ResolutionNotes, &d.ResolvedBy, &d.Version, &d.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		writeProblem(w, r, http.StatusNotFound, "NOT_FOUND", "Exception Not Found",
			fmt.Sprintf("No exception found with id %s", idStr))
		return
	}
	if err != nil {
		writeProblem(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "Database Error", err.Error())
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

// ResolveExceptionHandler serves PATCH /api/v1/exceptions/{id}/resolve.
// NOTE: Initial naive Check-then-Act implementation (deliberately vulnerable for Red CI step).
func (s *Server) ResolveExceptionHandler(w http.ResponseWriter, r *http.Request) {
	idStr := r.PathValue("id")
	if _, err := uuid.Parse(idStr); err != nil {
		writeProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid Exception ID",
			fmt.Sprintf("Invalid exception UUID format: %q", idStr))
		return
	}

	var req ResolveExceptionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid JSON", "request body must be valid JSON")
		return
	}
	targetStatus, ok := mapResolveActionToStatus(req.Action)
	if !ok {
		writeProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid Action",
			"action must be one of RESOLVED, DISMISSED, ADJUSTED")
		return
	}
	if strings.TrimSpace(req.Notes) == "" || strings.TrimSpace(req.OperatorUsername) == "" {
		writeProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Missing Fields",
			"notes and operator_username are required")
		return
	}
	if s.db == nil {
		writeProblem(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "Database Error", "database not initialized")
		return
	}

	// Naive Check-then-Act (vulnerable to concurrent lost updates!)
	var currentStatus string
	err := s.db.QueryRowContext(r.Context(), `SELECT status FROM exceptions WHERE id = $1`, idStr).Scan(&currentStatus)
	if errors.Is(err, sql.ErrNoRows) {
		writeProblem(w, r, http.StatusNotFound, "NOT_FOUND", "Exception Not Found",
			fmt.Sprintf("No exception found with id %s", idStr))
		return
	}
	if err != nil {
		writeProblem(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "Database Error", err.Error())
		return
	}
	if currentStatus != "OPEN" && currentStatus != "UNDER_REVIEW" {
		writeProblem(w, r, http.StatusConflict, "CONFLICT", "Exception Already Resolved",
			fmt.Sprintf("Exception %s is already in terminal status %s", idStr, currentStatus))
		return
	}

	var d Discrepancy
	var dbType, currency string
	var ledgerAmt, gatewayAmt, diffAmt int64
	err = s.db.QueryRowContext(r.Context(), `
		UPDATE exceptions
		SET status = $2,
		    resolution_notes = $3,
		    resolved_by = $4,
		    version = version + 1,
		    updated_at = NOW()
		WHERE id = $1
		RETURNING id::text, COALESCE(job_id::text, ''), reference_id::text, discrepancy_type, status,
		          expected_amount, actual_amount, difference_amount, currency,
		          resolution_notes, resolved_by, version, created_at
	`, idStr, targetStatus, req.Notes, req.OperatorUsername).Scan(
		&d.ID, &d.JobID, &d.TransactionReference, &dbType, &d.Status,
		&ledgerAmt, &gatewayAmt, &diffAmt, &currency,
		&d.ResolutionNotes, &d.ResolvedBy, &d.Version, &d.CreatedAt,
	)
	if err != nil {
		writeProblem(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "Database Error", err.Error())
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
