package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"example.com/softwarelab/starter/docs"
	"example.com/softwarelab/starter/internal/auth"
	"example.com/softwarelab/starter/internal/clients"
	"example.com/softwarelab/starter/internal/config"
	"example.com/softwarelab/starter/internal/logging"
	"example.com/softwarelab/starter/internal/metrics"
	"example.com/softwarelab/starter/openapi"
	"github.com/google/uuid"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

// Server holds HTTP handler dependencies for S6-RCN.
type Server struct {
	Cfg      config.Config
	DB       *sql.DB
	S2Client *clients.S2Client
	S3Client *clients.S3Client
	S5Client *clients.S5Client
	Auth     *auth.Authenticator

	authOnce sync.Once
}

// HealthResponse represents process liveness status.
type HealthResponse struct {
	Status    string `json:"status"`
	Service   string `json:"service"`
	Version   string `json:"version"`
	Timestamp string `json:"timestamp"`
}

// ReadyResponse represents readiness of dependencies such as PostgreSQL.
type ReadyResponse struct {
	Status    string `json:"status"`
	Service   string `json:"service"`
	Database  string `json:"database"`
	Timestamp string `json:"timestamp"`
}

// NewServer constructs a configured Server instance.
func NewServer(cfg config.Config, db *sql.DB, s2 *clients.S2Client, s3 *clients.S3Client, s5 *clients.S5Client, a *auth.Authenticator) *Server {
	return &Server{
		Cfg:      cfg,
		DB:       db,
		S2Client: s2,
		S3Client: s3,
		S5Client: s5,
		Auth:     a,
	}
}

func (s *Server) serviceName() string {
	if s.Cfg.ServiceName != "" {
		return s.Cfg.ServiceName
	}
	return "S6-RCN"
}

func (s *Server) authenticator() *auth.Authenticator {
	s.authOnce.Do(func() {
		if s.Auth != nil {
			return
		}
		a, err := auth.NewAuthenticator(s.Cfg)
		if err != nil {
			logging.LogJSON("ERROR", s.serviceName(), "", "invalid credential configuration", map[string]any{"error": err.Error()})
			a = &auth.Authenticator{}
		}
		s.Auth = a
	})
	return s.Auth
}

func (s *Server) authorize(next http.HandlerFunc, allowed ...auth.Role) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		who, ok := s.authenticator().Authenticate(r.Header.Get("Authorization"))
		if !ok {
			reason := "unknown token"
			if r.Header.Get("Authorization") == "" {
				reason = "no Authorization header"
			}
			logging.LogJSONContext(r.Context(), "WARN", s.serviceName(), correlationID(r), "authentication failed",
				map[string]any{"reason": reason, "method": r.Method, "path": r.URL.Path})
			w.Header().Set("WWW-Authenticate", "Bearer")
			WriteProblem(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "Unauthorized", "Valid credentials are required")
			return
		}
		auth.SetRequestActor(r.Context(), who.Name)
		if !slices.Contains(allowed, who.Role) {
			WriteProblem(w, r, http.StatusForbidden, "FORBIDDEN", "Forbidden", "This caller may not use this endpoint")
			return
		}
		if r.ContentLength > auth.MaxBodyBytes {
			writeTooLarge(w, r)
			return
		}
		if len(r.Header.Get("Idempotency-Key")) > auth.MaxIdempotencyKeyLen {
			WriteProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid Idempotency-Key",
				"Idempotency-Key is at most 200 characters")
			return
		}
		next(w, r.WithContext(auth.WithPrincipal(r.Context(), who)))
	}
}

func (s *Server) correlationMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cid := r.Header.Get("X-Correlation-ID")
		if !logging.CorrelationIDPattern.MatchString(cid) {
			cid = uuid.NewString()
		}
		w.Header().Set("X-Correlation-ID", cid)
		ctx := logging.WithCorrelationID(r.Context(), cid)
		ctx, info := auth.NewRequestInfoContext(ctx)

		start := time.Now()
		rw := &metrics.StatusResponseWriter{ResponseWriter: w, Status: http.StatusOK}
		next.ServeHTTP(rw, r.WithContext(ctx))

		logging.LogJSONContext(ctx, "INFO", s.serviceName(), cid, "HTTP Request completed", map[string]any{
			"method":      r.Method,
			"path":        r.URL.Path,
			"status":      rw.Status,
			"duration_ms": time.Since(start).Milliseconds(),
			"actor":       info.Actor,
		})
	})
}

func (s *Server) corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if origin := r.Header.Get("Origin"); origin != "" && slices.Contains(s.Cfg.CORSOrigins, origin) {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PATCH, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Correlation-ID, Idempotency-Key")
		}
		if len(s.Cfg.CORSOrigins) > 0 {
			w.Header().Add("Vary", "Origin")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		if !strings.HasPrefix(r.URL.Path, "/swagger/") {
			h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
		}
		next.ServeHTTP(w, r)
	})
}

func serveBytes(data []byte, contentType string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", contentType)
		_, _ = w.Write(data)
	}
}

// HealthCheckHandler serves GET /health (GEN-10).
func (s *Server) HealthCheckHandler(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(HealthResponse{
		Status:    "ok",
		Service:   s.serviceName(),
		Version:   "1.0.0",
		Timestamp: time.Now().UTC().Format(time.RFC3339),
	})
}

// ReadinessCheckHandler serves GET /ready (GEN-10).
func (s *Server) ReadinessCheckHandler(w http.ResponseWriter, r *http.Request) {
	if s.DB == nil {
		WriteProblem(w, r, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Database Unavailable", "PostgreSQL is not reachable")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.DB.PingContext(ctx); err != nil {
		WriteProblem(w, r, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Database Unavailable", "PostgreSQL is not reachable")
		logging.LogJSONContext(r.Context(), "WARN", s.serviceName(), correlationID(r), "database ping failed", map[string]any{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(ReadyResponse{
		Status:    "ready",
		Service:   s.serviceName(),
		Database:  "connected",
		Timestamp: time.Now().UTC().Format(time.RFC3339),
	})
}

// Routes builds the complete HTTP handler for S6-RCN.
func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /health", s.HealthCheckHandler)
	mux.HandleFunc("GET /ready", s.ReadinessCheckHandler)

	mux.HandleFunc("GET /api/v1/exceptions", s.authorize(s.ListExceptionsHandler, auth.RoleOperator))
	mux.HandleFunc("GET /api/v1/exceptions/{id}", s.authorize(s.GetExceptionHandler, auth.RoleOperator))
	mux.HandleFunc("PATCH /api/v1/exceptions/{id}/resolve", s.authorize(s.ResolveExceptionHandler, auth.RoleOperator))
	mux.HandleFunc("GET /api/v1/accounts/{id}/exceptions", s.authorize(s.GetAccountExceptionsHandler, auth.RoleOperator, auth.RoleExceptionsRO))

	mux.HandleFunc("POST /api/v1/reconciliation-runs", s.authorize(s.TriggerJobHandler, auth.RoleOperator))
	mux.HandleFunc("GET /api/v1/reconciliation-runs", s.authorize(s.ListReconciliationJobsHandler, auth.RoleOperator))
	mux.HandleFunc("GET /api/v1/reconciliation-runs/{id}", s.authorize(s.GetReconciliationJobHandler, auth.RoleOperator))
	mux.HandleFunc("POST /api/v1/reconciliations/jobs", s.authorize(s.TriggerJobHandler, auth.RoleOperator))
	mux.HandleFunc("GET /api/v1/reconciliations/jobs", s.authorize(s.ListReconciliationJobsHandler, auth.RoleOperator))
	mux.HandleFunc("GET /api/v1/reconciliations/jobs/{id}", s.authorize(s.GetReconciliationJobHandler, auth.RoleOperator))

	mux.HandleFunc("GET /api/v1/ledger/trial-balance", s.authorize(s.GetTrialBalanceHandler, auth.RoleOperator))

	mux.HandleFunc("POST /api/v1/exceptions/{id}/review", s.authorize(s.StartReviewHandler, auth.RoleOperator))
	mux.HandleFunc("POST /api/v1/exceptions/{id}/correction-proposals", s.authorize(s.CreateProposalHandler, auth.RoleOperator))
	mux.HandleFunc("GET /api/v1/exceptions/{id}/correction-proposals", s.authorize(s.ListProposalsHandler, auth.RoleOperator))
	mux.HandleFunc("GET /api/v1/correction-proposals/{id}", s.authorize(s.GetProposalHandler, auth.RoleOperator))
	mux.HandleFunc("POST /api/v1/correction-proposals/{id}/approve", s.authorize(s.ApproveProposalHandler, auth.RoleOperator))
	mux.HandleFunc("POST /api/v1/correction-proposals/{id}/reject", s.authorize(s.RejectProposalHandler, auth.RoleOperator))

	mux.HandleFunc("GET /api/v1/approvals/{id}", s.authorize(s.GetApprovalHandler, auth.RoleApprovals))
	mux.HandleFunc("POST /api/v1/approvals/{id}/consume", s.authorize(s.ConsumeApprovalHandler, auth.RoleApprovals))
	mux.HandleFunc("POST /api/v1/approvals/{id}/revoke", s.authorize(s.RevokeApprovalHandler, auth.RoleOperator))
	mux.HandleFunc("POST /api/v1/approvals/{id}/execute", s.authorize(s.ExecuteApprovalHandler, auth.RoleOperator))

	mux.HandleFunc("GET /docs/openapi.yaml", serveBytes(openapi.ReconciliationYAML, "text/yaml; charset=utf-8"))
	mux.HandleFunc("GET /docs/swagger.yaml", serveBytes(docs.SwaggerYAML, "text/yaml; charset=utf-8"))
	mux.HandleFunc("GET /docs/swagger.json", serveBytes(docs.SwaggerJSON, "application/json; charset=utf-8"))
	mux.HandleFunc("GET /swagger/", serveSwaggerUI)

	m := metrics.NewHTTPMetrics()
	mux.HandleFunc("GET /metrics", m.Handler)

	handler := s.correlationMiddleware(securityHeaders(s.corsMiddleware(m.Middleware(problemFallback(mux)))))
	return otelhttp.NewHandler(handler, "S6-RCN",
		otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string {
			return r.Method + " " + r.URL.Path
		}),
	)
}

func serveSwaggerUI(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(`<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="UTF-8">
  <title>LabBank S6-RCN Swagger UI</title>
  <link rel="stylesheet" href="https://unpkg.com/swagger-ui-dist@5/swagger-ui.css" />
  <style>body { margin: 0; background: #fafafa; }</style>
</head>
<body>
  <div id="swagger-ui"></div>
  <script src="https://unpkg.com/swagger-ui-dist@5/swagger-ui-bundle.js"></script>
  <script src="https://unpkg.com/swagger-ui-dist@5/swagger-ui-standalone-preset.js"></script>
  <script>
    window.onload = function() {
      SwaggerUIBundle({
        url: "/docs/openapi.yaml",
        urls: [
          { url: "/docs/openapi.yaml", name: "OpenAPI 3.0 (Contract-First)" },
          { url: "/docs/swagger.json", name: "Swagger 2.0 (Swag Generated)" }
        ],
        dom_id: '#swagger-ui',
        deepLinking: true,
        presets: [SwaggerUIBundle.presets.apis, SwaggerUIStandalonePreset],
        plugins: [SwaggerUIBundle.plugins.DownloadUrl],
        layout: "StandaloneLayout"
      });
    };
  </script>
</body>
</html>`))
}

func problemFallback(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h, pattern := mux.Handler(r)
		if pattern != "" {
			mux.ServeHTTP(w, r)
			return
		}
		probe := &headerProbe{header: http.Header{}}
		h.ServeHTTP(probe, r)
		switch probe.status {
		case http.StatusNotFound:
			WriteProblem(w, r, http.StatusNotFound, "NOT_FOUND", "Resource not found", "No route matches the request path")
		case http.StatusMethodNotAllowed:
			w.Header().Set("Allow", probe.header.Get("Allow"))
			WriteProblem(w, r, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "Method not allowed", "The method is not allowed for this path")
		default:
			mux.ServeHTTP(w, r)
		}
	})
}

type headerProbe struct {
	header http.Header
	status int
}

func (p *headerProbe) Header() http.Header         { return p.header }
func (p *headerProbe) Write(b []byte) (int, error) { return len(b), nil }
func (p *headerProbe) WriteHeader(code int)        { p.status = code }
