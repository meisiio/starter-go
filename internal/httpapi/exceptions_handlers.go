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

	"example.com/softwarelab/starter/internal/clients"
	"example.com/softwarelab/starter/internal/store"
	"github.com/google/uuid"
)

// Discrepancy represents an exception case in S6-RCN.
// AccountID is nil when no owning bank account is known.
type Discrepancy struct {
	ID                   string        `json:"id"`
	JobID                string        `json:"job_id"`
	AccountID            *string       `json:"account_id"`
	EntryID              *string       `json:"entry_id,omitempty"`
	TransactionReference string        `json:"transaction_reference"`
	Type                 string        `json:"type"`
	Status               string        `json:"status"`
	LedgerAmount         clients.Money `json:"ledger_amount"`
	GatewayAmount        clients.Money `json:"gateway_amount"`
	DifferenceAmount     clients.Money `json:"difference_amount"`
	Description          string        `json:"description"`
	ResolutionNotes      *string       `json:"resolution_notes"`
	ResolvedBy           *string       `json:"resolved_by"`
	Version              int           `json:"version"`
	CreatedAt            time.Time     `json:"created_at"`
}

// ExceptionsResponse represents a paginated list of discrepancy exceptions.
type ExceptionsResponse struct {
	Items      []Discrepancy `json:"items"`
	NextCursor *string       `json:"next_cursor"`
	OpenCount  int           `json:"open_count"`
}

// AccountExceptionItem represents a discrepancy item returned for Team 1 (Consumer).
type AccountExceptionItem struct {
	ID              string    `json:"id"`
	ReferenceID     string    `json:"reference_id"`
	DiscrepancyType string    `json:"discrepancy_type"`
	ExpectedAmount  int64     `json:"expected_amount"`
	ActualAmount    int64     `json:"actual_amount"`
	Difference      int64     `json:"difference"`
	Currency        string    `json:"currency"`
	Status          string    `json:"status"`
	CreatedAt       time.Time `json:"created_at"`
}

// ResolveExceptionRequest matches OpenAPI ResolveExceptionRequest.
type ResolveExceptionRequest struct {
	Action           string `json:"action"`
	Notes            string `json:"notes"`
	OperatorUsername string `json:"operator_username"`
	Version          *int   `json:"version,omitempty"`
	PostingReference string `json:"posting_reference,omitempty"`
}

// ValidExceptionStatuses lists all accepted ?status= query values.
var ValidExceptionStatuses = map[string]bool{
	"OPEN":         true,
	"UNDER_REVIEW": true,
	"RESOLVED":     true,
	"DISMISSED":    true,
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

func scanException(row interface{ Scan(...any) error }) (Discrepancy, error) {
	var (
		d                    Discrepancy
		acctID, entryID      sql.NullString
		dbType, currency     string
		description          sql.NullString
		ledger, gateway, dif int64
	)
	err := row.Scan(
		&d.ID, &d.JobID, &acctID, &entryID, &d.TransactionReference, &dbType, &d.Status,
		&ledger, &gateway, &dif, &currency,
		&d.ResolutionNotes, &d.ResolvedBy, &d.Version, &d.CreatedAt, &description,
	)
	if err != nil {
		return d, err
	}
	if acctID.Valid && acctID.String != "" {
		v := acctID.String
		d.AccountID = &v
	}
	if entryID.Valid && entryID.String != "" {
		v := entryID.String
		d.EntryID = &v
	}
	currency = strings.TrimSpace(currency)
	d.Type = mapDiscrepancyType(dbType)
	d.LedgerAmount = clients.Money{Amount: ledger, Currency: currency}
	d.GatewayAmount = clients.Money{Amount: gateway, Currency: currency}
	d.DifferenceAmount = clients.Money{Amount: dif, Currency: currency}
	d.Description = fmt.Sprintf("%s: expected %d %s, actual %d", dbType, ledger, currency, gateway)
	if description.String != "" {
		d.Description = description.String
	}
	d.CreatedAt = d.CreatedAt.UTC()
	return d, nil
}

const exceptionSelectColumns = `
	id::text, COALESCE(job_id::text, ''), account_id::text, entry_id::text, reference_id::text,
	discrepancy_type, status, expected_amount, actual_amount, difference_amount, currency,
	resolution_notes, resolved_by, version, created_at, description`

// ListExceptionsHandler serves GET /api/v1/exceptions (GEN-09).
func (s *Server) ListExceptionsHandler(w http.ResponseWriter, r *http.Request) {
	limit, cursor, ok := parsePageParams(w, r, DefaultExceptionsLimit)
	if !ok {
		return
	}
	status := r.URL.Query().Get("status")
	if status != "" && !ValidExceptionStatuses[status] {
		WriteProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid status",
			"status must be one of OPEN, UNDER_REVIEW, RESOLVED, DISMISSED")
		return
	}
	if s.DB == nil {
		WriteProblem(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "Database Error", "The request could not be processed")
		return
	}

	var conds []string
	var args []any
	if status != "" {
		args = append(args, status)
		conds = append(conds, fmt.Sprintf("status = $%d", len(args)))
	}
	if cursor != nil {
		args = append(args, cursor.CreatedAt, cursor.ID)
		conds = append(conds, fmt.Sprintf("(created_at, id) > ($%d::timestamptz, $%d::uuid)", len(args)-1, len(args)))
	}
	query := "SELECT " + exceptionSelectColumns + " FROM exceptions"
	if len(conds) > 0 {
		query += " WHERE " + strings.Join(conds, " AND ")
	}
	args = append(args, limit+1)
	query += fmt.Sprintf(" ORDER BY created_at ASC, id ASC LIMIT $%d", len(args))

	rows, err := s.DB.QueryContext(r.Context(), query, args...)
	if err != nil {
		writeDBError(w, r, s.serviceName(), err, "Database Error")
		return
	}
	defer rows.Close()

	items := make([]Discrepancy, 0, limit)
	for rows.Next() {
		d, err := scanException(rows)
		if err != nil {
			writeDBError(w, r, s.serviceName(), err, "Database Error")
			return
		}
		items = append(items, d)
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

	var openCount int
	if err := s.DB.QueryRowContext(r.Context(), `
		SELECT COUNT(*) FROM exceptions WHERE status IN ('OPEN', 'UNDER_REVIEW')
	`).Scan(&openCount); err != nil {
		writeDBError(w, r, s.serviceName(), err, "Database Error")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(ExceptionsResponse{Items: items, NextCursor: next, OpenCount: openCount})
}

// GetExceptionHandler serves GET /api/v1/exceptions/{id}.
func (s *Server) GetExceptionHandler(w http.ResponseWriter, r *http.Request) {
	idStr, ok := pathUUID(w, r, "Exception")
	if !ok {
		return
	}
	if s.DB == nil {
		WriteProblem(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "Database Error", "The request could not be processed")
		return
	}
	d, err := scanException(s.DB.QueryRowContext(r.Context(),
		"SELECT "+exceptionSelectColumns+" FROM exceptions WHERE id = $1", idStr))
	if errors.Is(err, sql.ErrNoRows) {
		WriteProblem(w, r, http.StatusNotFound, "NOT_FOUND", "Exception Not Found", fmt.Sprintf("No exception found with id %s", idStr))
		return
	}
	if err != nil {
		writeDBError(w, r, s.serviceName(), err, "Database Error")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(d)
}

// ResolveExceptionHandler serves PATCH /api/v1/exceptions/{id}/resolve.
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
		WriteProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid Action",
			"action must be one of RESOLVED, DISMISSED, ADJUSTED")
		return
	}
	if !verifiedOperator(w, r, &req.OperatorUsername) || !validText(w, r, "notes", req.Notes) {
		return
	}
	if req.Version != nil && *req.Version < 1 {
		WriteProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid Version", "version must be a positive integer")
		return
	}
	postingRef := strings.TrimSpace(req.PostingReference)
	if len([]rune(postingRef)) > 128 || strings.ContainsRune(postingRef, 0) {
		WriteProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid Posting Reference",
			"posting_reference must be at most 128 characters and contain no NUL character")
		return
	}
	// Fetch the posting_reference entry from S2 before opening the DB transaction.
	var proof *clients.JournalEntryDto
	if targetStatus == "RESOLVED" && postingRef != "" && s.S2Client != nil {
		if entryUUID, err := uuid.Parse(postingRef); err == nil {
			entry, err := s.S2Client.FetchJournalEntry(r.Context(), entryUUID.String())
			if err != nil {
				var pe *clients.S2ProblemError
				if errors.As(err, &pe) && pe.StatusCode == http.StatusNotFound {
					WriteProblem(w, r, http.StatusConflict, "CONFLICT", "Posting Entry Not Found",
						fmt.Sprintf("Ledger entry %s does not exist in S2", entryUUID.String()))
					return
				}
				writeUpstreamError(w, r, s.serviceName(), "S2-LDG", err)
				return
			}
			proof = entry
		}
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
				SELECT EXISTS(SELECT 1 FROM reversal_approvals WHERE case_id = $1 AND status = 'APPROVED' AND expires_at > NOW())
			`, id).Scan(&outstanding); err != nil {
				return nil, err
			}
			if outstanding {
				return nil, conflictError("Reversal Approval Outstanding",
					fmt.Sprintf("Exception %s has an unexpired reversal approval. Revoke it or wait until it is consumed or expires.", id))
			}
			if targetStatus == "RESOLVED" {
				var unexecutedReversal bool
				if err := tx.QueryRowContext(ctx, `
					SELECT EXISTS(
						SELECT 1 FROM correction_proposals cp
						WHERE cp.exception_id = $1 AND cp.action_type = 'LEDGER_REVERSAL' AND cp.status = 'APPROVED'
						  AND NOT EXISTS (
							SELECT 1 FROM reversal_approvals ra
							WHERE ra.proposal_id = cp.id AND ra.status = 'CONSUMED'
						  )
					)
				`, id).Scan(&unexecutedReversal); err != nil {
					return nil, err
				}
				if unexecutedReversal {
					return nil, conflictError("Reversal Not Executed",
						fmt.Sprintf("Exception %s has an approved LEDGER_REVERSAL that has not been executed in S2. Execute it or dismiss the case instead.", id))
				}
				var approvedAmount int64
				err := tx.QueryRowContext(ctx, `
					SELECT amount FROM correction_proposals
					WHERE exception_id = $1 AND action_type = 'LEDGER_ADJUSTMENT' AND status = 'APPROVED'
					ORDER BY decided_at DESC LIMIT 1
				`, id).Scan(&approvedAmount)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return nil, err
				}
				if err == nil {
					// Only a UUID was checked against S2 above; free text proves nothing.
					ref, err := uuid.Parse(postingRef)
					var isOriginal bool
					if err == nil {
						if err := tx.QueryRowContext(ctx,
							`SELECT COALESCE(entry_id = $2, FALSE) FROM exceptions WHERE id = $1`,
							id, ref.String()).Scan(&isOriginal); err != nil {
							return nil, err
						}
					}
					if err != nil || isOriginal {
						return nil, conflictError("Posting Reference Required",
							fmt.Sprintf("Exception %s has an approved LEDGER_ADJUSTMENT. posting_reference must be the S2 entry id of the correcting entry.", id))
					}
					// Fail closed: without the entry from S2 there is nothing to verify.
					if proof == nil {
						return nil, conflictError("Posting Entry Not Verified",
							"The posting_reference entry could not be read from S2")
					}
					if proof.IsReversed {
						return nil, conflictError("Posting Entry Reversed",
							fmt.Sprintf("Ledger entry %s has been reversed in S2 and no longer proves the adjustment", ref))
					}
					if got := proof.DebitTotal(); got != approvedAmount {
						return nil, conflictError("Amount Mismatch",
							fmt.Sprintf("Ledger entry %s has a debit total of %d IRR, but the approved adjustment is %d IRR", ref, got, approvedAmount))
					}
				}
			}
			notes := req.Notes
			if postingRef != "" {
				notes = strings.TrimSpace(notes) + " [posting_reference=" + postingRef + "]"
			}
			return updateExceptionTx(ctx, tx, id, targetStatus, &notes, &req.OperatorUsername)
		})
}

// GetAccountExceptionsHandler serves GET /api/v1/accounts/{id}/exceptions for S1-ACC.
func (s *Server) GetAccountExceptionsHandler(w http.ResponseWriter, r *http.Request) {
	idStr := r.PathValue("id")
	if idStr == "" {
		p := strings.TrimPrefix(r.URL.Path, "/api/v1/accounts/")
		idStr = strings.TrimSuffix(p, "/exceptions")
	}
	accountUUID, err := uuid.Parse(idStr)
	if err != nil {
		WriteProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Validation Error", "Account id must be a UUID")
		return
	}
	rows, err := s.DB.QueryContext(r.Context(), `
		SELECT id, reference_id, discrepancy_type, expected_amount, actual_amount, difference_amount, currency, status, created_at
		FROM exceptions WHERE account_id = $1 ORDER BY created_at DESC
	`, accountUUID)
	if err != nil {
		writeDBError(w, r, s.serviceName(), err, "Database Error")
		return
	}
	defer rows.Close()

	items := make([]AccountExceptionItem, 0)
	for rows.Next() {
		var item AccountExceptionItem
		if err := rows.Scan(&item.ID, &item.ReferenceID, &item.DiscrepancyType,
			&item.ExpectedAmount, &item.ActualAmount, &item.Difference,
			&item.Currency, &item.Status, &item.CreatedAt); err != nil {
			writeDBError(w, r, s.serviceName(), err, "Database Error")
			return
		}
		item.Currency = strings.TrimSpace(item.Currency)
		item.CreatedAt = item.CreatedAt.UTC()
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		writeDBError(w, r, s.serviceName(), err, "Database Error")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(items)
}
