package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMetricsUseRouteTemplate(t *testing.T) {
	srv := &Server{}
	h := testAuth(srv, srv.routes())
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/v1/exceptions/not-a-uuid", nil))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := rec.Body.String()

	want := `http_request_duration_seconds_count{method="GET",route="/api/v1/exceptions/{id}",status="400"} 1`
	if !strings.Contains(body, want) {
		t.Fatalf("missing %q in:\n%s", want, body)
	}
	if strings.Contains(body, "not-a-uuid") {
		t.Fatal("real path leaked into a label")
	}
}
