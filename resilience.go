package main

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
	"time"

	"github.com/cenkalti/backoff/v4"
)

const (
	defaultUpstreamTimeoutMs   = 800
	defaultRetryMaxAttempts    = 3
	defaultRetryInitialBackoff = 200 * time.Millisecond
	defaultRetryMaxBackoff     = 1 * time.Second
)

// RetryPolicy configures bounded exponential backoff with jitter for transient HTTP errors.
type RetryPolicy struct {
	MaxAttempts         int
	InitialInterval     time.Duration
	MaxInterval         time.Duration
	RandomizationFactor float64
	Multiplier          float64
}

// DefaultRetryPolicy returns the Session 9 standard policy:
// max 3 attempts (1 initial + 2 retries), exponential backoff from 200ms with jitter.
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

// parseTimeoutEnv reads an integer millisecond timeout from envKey, falling back to defaultMs.
func parseTimeoutEnv(envKey string, defaultMs int) time.Duration {
	if raw := os.Getenv(envKey); raw != "" {
		if ms, err := strconv.Atoi(raw); err == nil && ms > 0 {
			return time.Duration(ms) * time.Millisecond
		}
	}
	return time.Duration(defaultMs) * time.Millisecond
}

// newPooledHTTPClient creates an HTTP client with explicit dial and total attempt timeouts.
func newPooledHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = time.Duration(defaultUpstreamTimeoutMs) * time.Millisecond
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
		Transport: transport,
		Timeout:   timeout,
	}
}

// isTransientStatus returns true only for HTTP statuses that are safe to retry per Session 9:
// 429 (Too Many Requests), 502 (Bad Gateway), 503 (Service Unavailable), 504 (Gateway Timeout).
// Other 4xx errors are never retried.
func isTransientStatus(statusCode int) bool {
	return statusCode == http.StatusTooManyRequests ||
		statusCode == http.StatusBadGateway ||
		statusCode == http.StatusServiceUnavailable ||
		statusCode == http.StatusGatewayTimeout
}

// canRetryMethod returns true if the HTTP method is idempotent or carries an Idempotency-Key.
func canRetryMethod(method string, headers http.Header) bool {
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

func parseUpstreamProblemError(destination string, statusCode int, bodyBytes []byte) *S2ProblemError {
	var prob ProblemDetails
	if err := json.Unmarshal(bodyBytes, &prob); err == nil && (prob.Title != "" || prob.Code != "") {
		code := prob.Code
		if code == "" {
			code = "UPSTREAM_ERROR"
		}
		return &S2ProblemError{
			StatusCode: statusCode,
			Code:       code,
			Title:      prob.Title,
			Detail:     prob.Detail,
			Problem:    prob,
		}
	}
	code := "UPSTREAM_ERROR"
	if statusCode == http.StatusGatewayTimeout {
		code = "UPSTREAM_TIMEOUT"
	} else if statusCode == http.StatusServiceUnavailable || statusCode == http.StatusBadGateway {
		code = "SERVICE_UNAVAILABLE"
	}
	return &S2ProblemError{
		StatusCode: statusCode,
		Code:       code,
		Title:      fmt.Sprintf("Upstream %s Error", destination),
		Detail:     string(bodyBytes),
	}
}

// resilientDo executes an outbound HTTP call with per-attempt timeout, bounded exponential backoff
// with jitter on transient errors only, X-Correlation-ID propagation, and per-attempt structured logging.
func resilientDo(
	ctx context.Context,
	client *http.Client,
	destination string,
	policy RetryPolicy,
	buildReq func() (*http.Request, error),
) (int, []byte, error) {
	policy = normalizeRetryPolicy(policy)
	cid, _ := ctx.Value(correlationKey).(string)

	b := backoff.NewExponentialBackOff()
	b.InitialInterval = policy.InitialInterval
	b.MaxInterval = policy.MaxInterval
	b.RandomizationFactor = policy.RandomizationFactor
	b.Multiplier = policy.Multiplier
	b.MaxElapsedTime = 0 // bounded by MaxAttempts and ctx deadline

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

		retryAllowed := canRetryMethod(req.Method, req.Header)

		resp, err := client.Do(req)
		if err != nil {
			resultLabel, wrapped := classifyTransportError(destination, err)
			logJSON("WARN", "S6-RCN", cid, "upstream HTTP attempt failed", map[string]any{
				"destination": destination,
				"method":      req.Method,
				"url":         req.URL.String(),
				"attempt":     attempt,
				"result":      resultLabel,
				"duration_ms": time.Since(start).Milliseconds(),
				"error":       err.Error(),
			})
			// Do not retry if the caller's own context has already been canceled/expired.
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
			logJSON("WARN", "S6-RCN", cid, "upstream HTTP read failed", map[string]any{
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
			logJSON("INFO", "S6-RCN", cid, "upstream HTTP attempt succeeded", map[string]any{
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
		logJSON("WARN", "S6-RCN", cid, "upstream HTTP attempt returned error status", map[string]any{
			"destination": destination,
			"method":      req.Method,
			"url":         req.URL.String(),
			"attempt":     attempt,
			"result":      fmt.Sprintf("status_%d", statusCode),
			"duration_ms": time.Since(start).Milliseconds(),
		})

		if isTransientStatus(statusCode) && retryAllowed {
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

// writeUpstreamError maps upstream timeout / unavailability errors to RFC 9457 Problem Details:
// 504 UPSTREAM_TIMEOUT or 503 SERVICE_UNAVAILABLE.
func writeUpstreamError(w http.ResponseWriter, r *http.Request, upstream string, err error) {
	// err contains internal URLs: it goes to the log only.
	logJSON("WARN", "S6-RCN", correlationID(r), "upstream request failed",
		map[string]any{"destination": upstream, "error": err.Error()})
	if errors.Is(err, ErrUpstreamTimeout) {
		writeProblem(w, r, http.StatusGatewayTimeout, "UPSTREAM_TIMEOUT", "Upstream Timeout",
			fmt.Sprintf("Upstream dependency %s did not respond in time", upstream))
		return
	}
	writeProblem(w, r, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Service Unavailable",
		fmt.Sprintf("Upstream dependency %s is unavailable", upstream))
}
