package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"example.com/softwarelab/starter/internal/auth"
	"example.com/softwarelab/starter/internal/clients"
	"example.com/softwarelab/starter/internal/logging"
	"example.com/softwarelab/starter/internal/store"
	"github.com/google/uuid"
)

const (
	DefaultExceptionsLimit = 50
	MaxExceptionsLimit     = 200
	MaxTextLength          = 2000
)

// ProblemDetails represents an RFC 9457 error response (GEN-06).
type ProblemDetails = clients.ProblemDetails

// APIError is a business error returned to the client as Problem Details.
type APIError struct {
	Status              int
	Code, Title, Detail string
}

func (e *APIError) Error() string { return e.Code + ": " + e.Detail }

func conflictError(title, detail string) error {
	return &APIError{http.StatusConflict, "CONFLICT", title, detail}
}

func notFoundError(what, id string) error {
	return &APIError{http.StatusNotFound, "NOT_FOUND", what + " Not Found",
		fmt.Sprintf("No %s found with id %s", strings.ToLower(what), id)}
}

func correlationID(r *http.Request) string {
	return logging.CorrelationID(r.Context())
}

// WriteProblem writes an RFC 9457 application/problem+json response.
func WriteProblem(w http.ResponseWriter, r *http.Request, status int, code, title, detail string) {
	p := ProblemDetails{
		Type:          fmt.Sprintf("https://errors.labbank.example/%s", strings.ReplaceAll(strings.ToLower(code), "_", "-")),
		Title:         title,
		Status:        status,
		Code:          code,
		Detail:        detail,
		CorrelationID: correlationID(r),
	}
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(p)
}

func writeTooLarge(w http.ResponseWriter, r *http.Request) {
	WriteProblem(w, r, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "Payload Too Large",
		"The request body is at most 1 MiB")
}

// writeDBError maps PostgreSQL constraint/concurrency codes to 409/422 and logs raw errors on 500.
func writeDBError(w http.ResponseWriter, r *http.Request, serviceName string, err error, fallbackTitle string) {
	if errors.Is(err, store.ErrConflict) {
		WriteProblem(w, r, http.StatusConflict, "CONFLICT", "Conflict", "A concurrent database conflict occurred. Please retry.")
		return
	}
	switch store.PgErrorCode(err) {
	case "23505":
		WriteProblem(w, r, http.StatusConflict, "CONFLICT", "Duplicate Resource Conflict",
			"A conflicting record already exists for this resource. Reload and try again.")
	case "23514":
		WriteProblem(w, r, http.StatusUnprocessableEntity, "BUSINESS_RULE_VIOLATION", "Business Rule Violated",
			"The requested state change violates a database integrity rule.")
	case "40001", "40P01", "55P03":
		WriteProblem(w, r, http.StatusConflict, "CONFLICT", "Concurrent Modification Conflict",
			"Another request modified this resource at the same time. Please reload and retry.")
	default:
		logging.LogJSONContext(r.Context(), "ERROR", serviceName, correlationID(r), "database error", map[string]any{"error": err.Error()})
		WriteProblem(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", fallbackTitle, "The request could not be processed")
	}
}

// writeUpstreamError maps upstream timeout/unavailability errors without exposing internal URLs.
func writeUpstreamError(w http.ResponseWriter, r *http.Request, serviceName, upstream string, err error) {
	logging.LogJSONContext(r.Context(), "WARN", serviceName, correlationID(r), "upstream request failed",
		map[string]any{"destination": upstream, "error": err.Error()})
	if errors.Is(err, clients.ErrUpstreamTimeout) {
		WriteProblem(w, r, http.StatusGatewayTimeout, "UPSTREAM_TIMEOUT", "Upstream Timeout",
			fmt.Sprintf("Upstream dependency %s did not respond in time", upstream))
		return
	}
	WriteProblem(w, r, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Service Unavailable",
		fmt.Sprintf("Upstream dependency %s is unavailable", upstream))
}

func pathUUID(w http.ResponseWriter, r *http.Request, what string) (string, bool) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		WriteProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid "+what+" ID",
			fmt.Sprintf("%s id must be a UUID", what))
		return "", false
	}
	return id.String(), true
}

func decodeBody(w http.ResponseWriter, r *http.Request, dst any) ([]byte, bool) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, auth.MaxBodyBytes))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeTooLarge(w, r)
		return nil, false
	}
	if err == nil {
		err = json.Unmarshal(raw, dst)
	}
	if err != nil {
		WriteProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid JSON", "request body must be valid JSON")
		return nil, false
	}
	return raw, true
}

func validText(w http.ResponseWriter, r *http.Request, field, value string) bool {
	if strings.TrimSpace(value) == "" || len([]rune(value)) > MaxTextLength || strings.ContainsRune(value, 0) {
		WriteProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid "+field,
			fmt.Sprintf("%s is required: at most %d characters, no NUL character", field, MaxTextLength))
		return false
	}
	return true
}

func verifiedOperator(w http.ResponseWriter, r *http.Request, name *string) bool {
	*name = auth.OperatorName(r)
	if *name == "" {
		WriteProblem(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "Unauthorized", "Valid credentials are required")
		return false
	}
	return true
}

func requireIdempotencyKey(w http.ResponseWriter, r *http.Request) (string, bool) {
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" {
		WriteProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Missing Idempotency-Key",
			"The Idempotency-Key header is required")
		return "", false
	}
	return key, true
}

func parsePageParams(w http.ResponseWriter, r *http.Request, defaultLimit int) (int, *store.Cursor, bool) {
	q := r.URL.Query()
	limit := defaultLimit
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > MaxExceptionsLimit {
			WriteProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid limit",
				fmt.Sprintf("limit must be an integer between 1 and %d", MaxExceptionsLimit))
			return 0, nil, false
		}
		limit = n
	}
	var cursor *store.Cursor
	if v := q.Get("cursor"); v != "" {
		c, err := store.DecodeCursor(v)
		if err != nil {
			WriteProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid cursor",
				"cursor is not a valid token")
			return 0, nil, false
		}
		cursor = &c
	}
	return limit, cursor, true
}
