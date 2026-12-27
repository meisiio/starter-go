package metrics

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHTTPMetricsWritesPrometheusHistogram(t *testing.T) {
	m := NewHTTPMetrics()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	h := m.Middleware(mux)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/health", nil))

	out := httptest.NewRecorder()
	m.Handler(out, httptest.NewRequest("GET", "/metrics", nil))
	body := out.Body.String()
	if !strings.Contains(body, `http_request_duration_seconds_count{method="GET",route="/health",status="200"} 1`) {
		t.Fatalf("unexpected metrics output:\n%s", body)
	}
}
