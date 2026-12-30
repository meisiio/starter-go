//go:build openapi

package httpapi

import (
	"net/http"
	"testing"
)

func TestOpenAPIListExceptionsSuccessMatchesContract(t *testing.T) {
	_, router := seededServer(t)
	checkAgainstSpec(t, router, http.MethodGet, "/api/v1/exceptions?limit=2")
}

func TestOpenAPIAccountExceptionsSuccessMatchesContract(t *testing.T) {
	_, router := seededServer(t)
	checkAgainstSpec(t, router, http.MethodGet, "/api/v1/accounts/"+seedAccountID+"/exceptions")
}

func TestOpenAPIUnknownAccountReturnsEmptyListMatchesContract(t *testing.T) {
	_, router := seededServer(t)
	checkAgainstSpec(t, router, http.MethodGet, "/api/v1/accounts/00000000-0000-0000-0000-000000000000/exceptions")
}

func TestOpenAPITriggerJobMatchesContract(t *testing.T) {
	_, router := seededServer(t)
	checkAgainstSpec(t, router, http.MethodPost, "/api/v1/reconciliations/jobs")
}
