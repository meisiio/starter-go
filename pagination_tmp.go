package main

import (
	"fmt"
	"net/http"
	"strconv"
)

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
				"cursor is not a valid token: "+err.Error())
			return 0, nil, false
		}
		cursor = &c
	}
	return limit, cursor, true
}
