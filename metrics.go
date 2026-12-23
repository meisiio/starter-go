package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/pprof"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// RED metrics (session 11) in the Prometheus text format: one latency histogram labelled by
// method, route template and status. Written by hand to avoid a new dependency.

// durationBuckets contains the RCN-NFR-01 limit (60 s) so p95 is not interpolated around it.
var durationBuckets = []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 20, 30, 45, 60, 90, 120}

type seriesKey struct{ method, route, status string }

type histogram struct {
	buckets []uint64
	sum     float64
	count   uint64
}

type httpMetrics struct {
	mu     sync.Mutex
	series map[seriesKey]*histogram
}

func newHTTPMetrics() *httpMetrics { return &httpMetrics{series: map[seriesKey]*histogram{}} }

func (m *httpMetrics) observe(k seriesKey, seconds float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	h := m.series[k]
	if h == nil {
		h = &histogram{buckets: make([]uint64, len(durationBuckets))}
		m.series[k] = h
	}
	for i, le := range durationBuckets {
		if seconds <= le {
			h.buckets[i]++
		}
	}
	h.sum += seconds
	h.count++
}

func (m *httpMetrics) write(w io.Writer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	keys := make([]seriesKey, 0, len(m.series))
	for k := range m.series {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return fmt.Sprint(keys[i]) < fmt.Sprint(keys[j]) })

	const name = "http_request_duration_seconds"
	fmt.Fprintf(w, "# HELP %s HTTP request duration.\n# TYPE %s histogram\n", name, name)
	for _, k := range keys {
		h := m.series[k]
		labels := fmt.Sprintf("method=%q,route=%q,status=%q", k.method, k.route, k.status)
		for i, le := range durationBuckets {
			fmt.Fprintf(w, "%s_bucket{%s,le=\"%s\"} %d\n", name, labels, strconv.FormatFloat(le, 'g', -1, 64), h.buckets[i])
		}
		fmt.Fprintf(w, "%s_bucket{%s,le=\"+Inf\"} %d\n", name, labels, h.count)
		fmt.Fprintf(w, "%s_sum{%s} %g\n%s_count{%s} %d\n", name, labels, h.sum, name, labels, h.count)
	}
}

func (m *httpMetrics) handler(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	m.write(w)
}

// middleware must wrap the mux directly: ServeMux sets r.Pattern on the request it receives.
func (m *httpMetrics) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusResponseWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r)
		route := r.Pattern // route template, never the real path (bounded cardinality)
		if _, path, ok := strings.Cut(route, " "); ok {
			route = path
		}
		if route == "" {
			route = "unmatched"
		}
		m.observe(seriesKey{r.Method, route, strconv.Itoa(sw.status)}, time.Since(start).Seconds())
	})
}

// startPprof serves profiles on a separate listener, only when PPROF_ADDR is set (local Compose).
func startPprof(addr string) {
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	server := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	if err := server.ListenAndServe(); err != nil {
		logJSON("WARN", "S6-RCN", "", "pprof listener stopped: "+err.Error(), nil)
	}
}
