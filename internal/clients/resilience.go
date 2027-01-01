package clients

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"example.com/softwarelab/starter/internal/logging"
	"github.com/cenkalti/backoff/v4"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

const (
	DefaultUpstreamTimeoutMs   = 800
	defaultRetryMaxAttempts    = 3
	defaultRetryInitialBackoff = 200 * time.Millisecond
	defaultRetryMaxBackoff     = 1 * time.Second
)

// Client error categories.
var (
	ErrUpstreamTimeout    = errors.New("UPSTREAM_TIMEOUT: upstream service request timed out")
	ErrServiceUnavailable = errors.New("SERVICE_UNAVAILABLE: upstream service is unreachable")
	ErrTrialBalanceFailed = errors.New("TRIAL_BALANCE_UNBALANCED: S2 ledger total debits do not equal total credits")
)

// ProblemDetails mirrors RFC 9457 error responses returned by upstream services.
type ProblemDetails struct {
	Type          string `json:"type"`
	Title         string `json:"title"`
	Status        int    `json:"status"`
	Code          string `json:"code"`
	Detail        string `json:"detail"`
	CorrelationID string `json:"correlation_id,omitempty"`
}

// ProblemError represents an RFC 9457 error returned by an upstream service.
type ProblemError struct {
	Destination string
	StatusCode  int
	Code        string
	Title       string
	Detail      string
	Problem     ProblemDetails
}

func (e *ProblemError) Error() string {
	dest := strings.ToLower(e.Destination)
	if dest == "" {
		dest = "upstream"
	}
	return fmt.Sprintf("%s error (status %d, code %s): %s - %s", dest, e.StatusCode, e.Code, e.Title, e.Detail)
}

// Unwrap lets callers check errors.Is(err, ErrUpstreamTimeout) / ErrServiceUnavailable.
func (e *ProblemError) Unwrap() error {
	switch e.StatusCode {
	case http.StatusGatewayTimeout:
		return ErrUpstreamTimeout
	case http.StatusServiceUnavailable, http.StatusBadGateway, http.StatusTooManyRequests:
		return ErrServiceUnavailable
	default:
		return nil
	}
}

// S2ProblemError is an alias preserved for readability in S2 callers.
type S2ProblemError = ProblemError

// RetryPolicy configures bounded exponential backoff with jitter for transient HTTP errors.
type RetryPolicy struct {
	MaxAttempts         int
	InitialInterval     time.Duration
	MaxInterval         time.Duration
	RandomizationFactor float64
	Multiplier          float64
}

// DefaultRetryPolicy returns the standard policy: 3 attempts, 200ms initial backoff, jitter.
func DefaultRetryPolicy() RetryPolicy {
	return RetryPolicy{
		MaxAttempts:         defaultRetryMaxAttempts,
		InitialInterval:     defaultRetryInitialBackoff,
		MaxInterval:         defaultRetryMaxBackoff,
		RandomizationFactor: 0.5,
		Multiplier:          2.0,
	}
}

func normalizeRetryPolicy(p RetryPolicy) RetryPolicy {
	def := DefaultRetryPolicy()
	if p.MaxAttempts <= 0 {
		p.MaxAttempts = def.MaxAttempts
	}
	if p.InitialInterval <= 0 {
		p.InitialInterval = def.InitialInterval
	}
	if p.MaxInterval <= 0 {
		p.MaxInterval = def.MaxInterval
	}
	if p.RandomizationFactor <= 0 {
		p.RandomizationFactor = def.RandomizationFactor
	}
	if p.Multiplier <= 0 {
		p.Multiplier = def.Multiplier
	}
	return p
}

// ParseTimeoutEnv reads a positive millisecond timeout from envKey or returns defaultMs.
func ParseTimeoutEnv(envKey string, defaultMs int) time.Duration {
	if raw := os.Getenv(envKey); raw != "" {
		if ms, err := strconv.Atoi(raw); err == nil && ms > 0 {
			return time.Duration(ms) * time.Millisecond
		}
	}
	return time.Duration(defaultMs) * time.Millisecond
}

// NewPooledHTTPClient creates a pooled HTTP client with explicit dial and total attempt timeouts.
func NewPooledHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = time.Duration(DefaultUpstreamTimeoutMs) * time.Millisecond
	}
	dialTimeout := timeout
	if dialTimeout > 3*time.Second {
		dialTimeout = 3 * time.Second
	}
	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   dialTimeout,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 20,
		IdleConnTimeout:     90 * time.Second,
	}
	return &http.Client{
		Transport: otelhttp.NewTransport(transport),
		Timeout:   timeout,
	}
}

func IsTransientStatus(statusCode int) bool {
	return statusCode == http.StatusTooManyRequests ||
		statusCode == http.StatusBadGateway ||
		statusCode == http.StatusServiceUnavailable ||
		statusCode == http.StatusGatewayTimeout
}

func CanRetryMethod(method string, headers http.Header) bool {
	if method == http.MethodPost {
		return headers != nil && headers.Get("Idempotency-Key") != ""
	}
	return true
}

func classifyTransportError(destination string, err error) (string, error) {
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "timeout", fmt.Errorf("%w (%s): %v", ErrUpstreamTimeout, destination, err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout", fmt.Errorf("%w (%s): %v", ErrUpstreamTimeout, destination, err)
	}
	return "connection_error", fmt.Errorf("%w (%s): %v", ErrServiceUnavailable, destination, err)
}

func parseUpstreamProblemError(destination string, statusCode int, bodyBytes []byte) *ProblemError {
	var prob ProblemDetails
	if err := json.Unmarshal(bodyBytes, &prob); err == nil && (prob.Title != "" || prob.Code != "") {
		code := prob.Code
		if code == "" {
			code = "UPSTREAM_ERROR"
		}
		return &ProblemError{
			Destination: destination,
			StatusCode:  statusCode,
			Code:        code,
			Title:       prob.Title,
			Detail:      prob.Detail,
			Problem:     prob,
		}
	}
	code := "UPSTREAM_ERROR"
	if statusCode == http.StatusGatewayTimeout {
		code = "UPSTREAM_TIMEOUT"
	} else if statusCode == http.StatusServiceUnavailable || statusCode == http.StatusBadGateway {
		code = "SERVICE_UNAVAILABLE"
	}
	return &ProblemError{
		Destination: destination,
		StatusCode:  statusCode,
		Code:        code,
		Title:       fmt.Sprintf("Upstream %s Error", destination),
		Detail:      string(bodyBytes),
	}
}

// ResilientDo executes an outbound HTTP call with per-attempt timeout, bounded exponential backoff
// with jitter on transient errors only, X-Correlation-ID propagation, and structured logging.
// Authorization headers are never logged.
func ResilientDo(
	ctx context.Context,
	client *http.Client,
	destination string,
	policy RetryPolicy,
	buildReq func() (*http.Request, error),
) (int, []byte, error) {
	policy = normalizeRetryPolicy(policy)
	cid := logging.CorrelationID(ctx)

	b := backoff.NewExponentialBackOff()
	b.InitialInterval = policy.InitialInterval
	b.MaxInterval = policy.MaxInterval
	b.RandomizationFactor = policy.RandomizationFactor
	b.Multiplier = policy.Multiplier
	b.MaxElapsedTime = 0

	var (
		attempt    int
		statusCode int
		bodyBytes  []byte
	)
	maxRetries := uint64(0)
	if policy.MaxAttempts > 1 {
		maxRetries = uint64(policy.MaxAttempts - 1)
	}

	op := func() error {
		attempt++
		start := time.Now()

		req, err := buildReq()
		if err != nil {
			return backoff.Permanent(fmt.Errorf("create request for %s: %w", destination, err))
		}
		if cid != "" {
			req.Header.Set("X-Correlation-ID", cid)
		}
		req.Header.Set("Accept", "application/json, application/problem+json")

		retryAllowed := CanRetryMethod(req.Method, req.Header)
		resp, err := client.Do(req)
		if err != nil {
			resultLabel, wrapped := classifyTransportError(destination, err)
			logging.LogJSONContext(ctx, "WARN", "S6-RCN", cid, "upstream HTTP attempt failed", map[string]any{
				"destination": destination,
				"method":      req.Method,
				"url":         req.URL.String(),
				"attempt":     attempt,
				"result":      resultLabel,
				"duration_ms": time.Since(start).Milliseconds(),
				"error":       err.Error(),
			})
			if ctx.Err() != nil || !retryAllowed {
				return backoff.Permanent(wrapped)
			}
			return wrapped
		}

		statusCode = resp.StatusCode
		bodyBytes, err = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			resultLabel, wrapped := classifyTransportError(destination, err)
			logging.LogJSONContext(ctx, "WARN", "S6-RCN", cid, "upstream HTTP read failed", map[string]any{
				"destination": destination,
				"method":      req.Method,
				"url":         req.URL.String(),
				"attempt":     attempt,
				"result":      resultLabel,
				"duration_ms": time.Since(start).Milliseconds(),
				"error":       err.Error(),
			})
			if ctx.Err() != nil || !retryAllowed {
				return backoff.Permanent(wrapped)
			}
			return wrapped
		}

		if statusCode < 300 {
			logging.LogJSONContext(ctx, "INFO", "S6-RCN", cid, "upstream HTTP attempt succeeded", map[string]any{
				"destination": destination,
				"method":      req.Method,
				"url":         req.URL.String(),
				"attempt":     attempt,
				"result":      fmt.Sprintf("status_%d", statusCode),
				"duration_ms": time.Since(start).Milliseconds(),
			})
			return nil
		}

		probErr := parseUpstreamProblemError(destination, statusCode, bodyBytes)
		logging.LogJSONContext(ctx, "WARN", "S6-RCN", cid, "upstream HTTP attempt returned error status", map[string]any{
			"destination": destination,
			"method":      req.Method,
			"url":         req.URL.String(),
			"attempt":     attempt,
			"result":      fmt.Sprintf("status_%d", statusCode),
			"duration_ms": time.Since(start).Milliseconds(),
		})

		if IsTransientStatus(statusCode) && retryAllowed {
			return probErr
		}
		return backoff.Permanent(probErr)
	}

	retryStrategy := backoff.WithContext(backoff.WithMaxRetries(b, maxRetries), ctx)
	if err := backoff.Retry(op, retryStrategy); err != nil {
		var perm *backoff.PermanentError
		if errors.As(err, &perm) {
			return statusCode, bodyBytes, perm.Err
		}
		return statusCode, bodyBytes, err
	}
	return statusCode, bodyBytes, nil
}
