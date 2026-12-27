//go:build openapi

package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers/gorillamux"
)

func checkAgainstSpec(t *testing.T, h http.Handler, method, path string) {
	t.Helper()
	ctx := context.Background()
	doc, err := openapi3.NewLoader().LoadFromFile("../../openapi/reconciliation.yaml")
	if err != nil {
		t.Fatalf("load spec: %v", err)
	}
	if err := doc.Validate(ctx); err != nil {
		t.Fatalf("OpenAPI spec invalid: %v", err)
	}
	router, err := gorillamux.NewRouter(doc)
	if err != nil {
		t.Fatalf("build router: %v", err)
	}
	req := httptest.NewRequest(method, "http://localhost:8086"+path, nil)
	route, pathParams, err := router.FindRoute(req)
	if err != nil {
		t.Fatalf("%s %s not in spec: %v", method, path, err)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	input := &openapi3filter.ResponseValidationInput{
		RequestValidationInput: &openapi3filter.RequestValidationInput{Request: req, PathParams: pathParams, Route: route},
		Status:                 rec.Code,
		Header:                 rec.Header(),
		Options:                &openapi3filter.Options{IncludeResponseStatus: true},
	}
	input.SetBodyBytes(rec.Body.Bytes())
	if err := openapi3filter.ValidateResponse(ctx, input); err != nil {
		t.Errorf("%s %s -> %d violates OpenAPI contract: %v\nbody: %s", method, path, rec.Code, err, rec.Body.String())
	}
}

func TestOpenAPIHealthMatchesContract(t *testing.T) {
	srv := newBaseServer(nil)
	checkAgainstSpec(t, testAuth(srv, srv.Routes()), http.MethodGet, "/health")
}

func TestOpenAPIListExceptionsErrorMatchesContract(t *testing.T) {
	srv := newBaseServer(nil)
	checkAgainstSpec(t, testAuth(srv, srv.Routes()), http.MethodGet, "/api/v1/exceptions?limit=201")
}

func TestOpenAPIAccountExceptionsErrorMatchesContract(t *testing.T) {
	srv := newBaseServer(nil)
	checkAgainstSpec(t, testAuth(srv, srv.Routes()), http.MethodGet, "/api/v1/accounts/not-a-uuid/exceptions")
}
