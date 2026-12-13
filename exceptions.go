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

var (
	errExceptionNotFound = errors.New("exception not found")
	errExceptionConflict = errors.New("exception conflict")
)

// ResolveExceptionHandler serves PATCH /api/v1/exceptions/{id}/resolve (RCN-FR-04).
// Concurrency control: single atomic conditional UPDATE with status guard + optimistic lock version
// (WHERE id = $1 AND status IN ('OPEN', 'UNDER_REVIEW') [AND version = $5]), wrapped in bounded
// retry for transient PostgreSQL errors (40001/40P01). Works identically across multiple instances.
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
	if req.Version != nil && *req.Version < 1 {
		writeProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid Version",
			"version must be a positive integer")
		return
	}
	if s.db == nil {
		writeProblem(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "Database Error", "database not initialized")
		return
	}

	var (
		resolved       Discrepancy
		conflictDetail string
	)

	err := withTxRetry(r.Context(), 3, func(ctx context.Context) error {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()

		var d Discrepancy
		var dbType, currency string
		var ledgerAmt, gatewayAmt, diffAmt int64

		var row *sql.Row
		if req.Version != nil {
			row = tx.QueryRowContext(ctx, `
				UPDATE exceptions
				SET status = $2,
				    resolution_notes = $3,
				    resolved_by = $4,
				    version = version + 1,
				    updated_at = NOW()
				WHERE id = $1
				  AND status IN ('OPEN', 'UNDER_REVIEW')
				  AND version = $5
				RETURNING id::text, COALESCE(job_id::text, ''), reference_id::text, discrepancy_type, status,
				          expected_amount, actual_amount, difference_amount, currency,
				          resolution_notes, resolved_by, version, created_at
			`, idStr, targetStatus, req.Notes, req.OperatorUsername, *req.Version)
		} else {
			row = tx.QueryRowContext(ctx, `
				UPDATE exceptions
				SET status = $2,
				    resolution_notes = $3,
				    resolved_by = $4,
				    version = version + 1,
				    updated_at = NOW()
				WHERE id = $1
				  AND status IN ('OPEN', 'UNDER_REVIEW')
				RETURNING id::text, COALESCE(job_id::text, ''), reference_id::text, discrepancy_type, status,
				          expected_amount, actual_amount, difference_amount, currency,
				          resolution_notes, resolved_by, version, created_at
			`, idStr, targetStatus, req.Notes, req.OperatorUsername)
		}

		err = row.Scan(
			&d.ID, &d.JobID, &d.TransactionReference, &dbType, &d.Status,
			&ledgerAmt, &gatewayAmt, &diffAmt, &currency,
			&d.ResolutionNotes, &d.ResolvedBy, &d.Version, &d.CreatedAt,
		)
		if errors.Is(err, sql.ErrNoRows) {
			var curStatus string
			var curVersion int
			var curResolvedBy sql.NullString
			checkErr := tx.QueryRowContext(ctx,
				`SELECT status, version, resolved_by FROM exceptions WHERE id = $1`, idStr,
			).Scan(&curStatus, &curVersion, &curResolvedBy)
			if errors.Is(checkErr, sql.ErrNoRows) {
				return errExceptionNotFound
			}
			if checkErr != nil {
				return checkErr
			}
			by := "another operator"
			if curResolvedBy.Valid && curResolvedBy.String != "" {
				by = curResolvedBy.String
			}
			conflictDetail = fmt.Sprintf(
				"Exception %s was already updated by %s (current status: %s, version: %d). Reload to view the latest state.",
				idStr, by, curStatus, curVersion,
			)
			return errExceptionConflict
		}
		if err != nil {
			return err
		}

		if err := tx.Commit(); err != nil {
			return err
		}

		d.Type = mapDiscrepancyType(dbType)
		d.LedgerAmount = Money{Amount: ledgerAmt, Currency: strings.TrimSpace(currency)}
		d.GatewayAmount = Money{Amount: gatewayAmt, Currency: strings.TrimSpace(currency)}
		d.DifferenceAmount = Money{Amount: diffAmt, Currency: strings.TrimSpace(currency)}
		d.Description = fmt.Sprintf("%s: expected %d %s, actual %d", dbType, ledgerAmt, strings.TrimSpace(currency), gatewayAmt)
		resolved = d
		return nil
	})

	if errors.Is(err, errExceptionNotFound) {
		writeProblem(w, r, http.StatusNotFound, "NOT_FOUND", "Exception Not Found",
			fmt.Sprintf("No exception found with id %s", idStr))
		return
	}
	if errors.Is(err, errExceptionConflict) {
		writeProblem(w, r, http.StatusConflict, "CONFLICT", "Exception Already Modified", conflictDetail)
		return
	}
	if err != nil {
		writeDBError(w, r, err, "Database Error")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resolved)
}
