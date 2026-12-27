package main

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// Test tokens are generated at run time: no key appears in the repository.
var testTokens sync.Map

func testTokenFor(name string) string {
	v, _ := testTokens.LoadOrStore(name, rand.Text())
	return v.(string)
}

func testOperators(names ...string) string {
	s := ""
	for _, n := range names {
		s += n + ":" + hashToken(testTokenFor(n)) + ","
	}
	return s
}

// testAuth lets the tests written before session 12 run unchanged: a request without an
// Authorization header is sent with the real token of the operator named in its body
// (default "ali"). It still passes through the production authorize middleware.
// The attack tests (security_test.go) do not use it.
func testAuth(srv *Server, h http.Handler) http.Handler {
	names := []string{"ali", "sara", "reza", "a", "auditor_stale"}
	for i := 0; i <= 20; i++ {
		names = append(names, fmt.Sprintf("auditor_%02d", i), fmt.Sprintf("auditor_inst_%02d", i))
	}
	cfg := srv.cfg
	cfg.Operators = testOperators(names...)
	a, err := newAuthenticator(cfg)
	if err != nil {
		panic(err)
	}
	srv.auth = a

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Service-only routes get nothing added: the older tests use them to check 401.
		serviceRoute := strings.HasPrefix(r.URL.Path, "/api/v1/approvals/") &&
			(r.Method == http.MethodGet || strings.HasSuffix(r.URL.Path, "/consume"))
		if r.Header.Get("Authorization") == "" && !serviceRoute {
			who := "ali"
			if r.Body != nil {
				raw, _ := io.ReadAll(r.Body)
				r.Body = io.NopCloser(bytes.NewReader(raw))
				var b struct {
					Operator string `json:"operator_username"`
				}
				if json.Unmarshal(raw, &b) == nil && b.Operator != "" {
					who = b.Operator
				}
			}
			r.Header.Set("Authorization", "Bearer "+testTokenFor(who))
		}
		h.ServeHTTP(w, r)
	})
}

func jsonField(t *testing.T, rec *httptest.ResponseRecorder, name string) string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode: %v (%s)", err, rec.Body)
	}
	v, _ := m[name].(string)
	if v == "" {
		t.Fatalf("field %s missing: %s", name, rec.Body)
	}
	return v
}
