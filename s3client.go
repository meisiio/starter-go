package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// DefaultS3BaseURL is the default location of the S3 Payment service.
const DefaultS3BaseURL = "http://localhost:8083"

// S3ClientConfig holds configuration for the S3 Payment client.
type S3ClientConfig struct {
	BaseURL string
	Timeout time.Duration
	Retry   RetryPolicy
}

// LoadS3Config loads S3 client settings from environment variables.
func LoadS3Config() S3ClientConfig {
	baseURL := os.Getenv("S3_PAYMENT_BASE_URL")
	if baseURL == "" {
		baseURL = DefaultS3BaseURL
	}
	return S3ClientConfig{
		BaseURL: strings.TrimRight(baseURL, "/"),
		Timeout: parseTimeoutEnv("PAYMENT_TIMEOUT_MS", defaultUpstreamTimeoutMs),
		Retry:   DefaultRetryPolicy(),
	}
}

// S3Client communicates with Service 3 (Payment Orchestrator - S3-PAY).
type S3Client struct {
	baseURL    string
	httpClient *http.Client
	retry      RetryPolicy
}

// NewS3Client initializes a new S3Client with connection pooling, per-attempt timeout, and retry policy.
func NewS3Client(cfg S3ClientConfig) *S3Client {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = parseTimeoutEnv("PAYMENT_TIMEOUT_MS", defaultUpstreamTimeoutMs)
	}
	return &S3Client{
		baseURL:    strings.TrimRight(cfg.BaseURL, "/"),
		httpClient: newPooledHTTPClient(timeout),
		retry:      normalizeRetryPolicy(cfg.Retry),
	}
}

// TransferDto represents a transfer returned by S3 Payment for a reconciliation time window.
type TransferDto struct {
	ID              string    `json:"id"`
	SourceAccountID string    `json:"source_account_id"`
	DestAccountID   string    `json:"destination_account_id,omitempty"`
	Amount          Money     `json:"amount"`
	Type            string    `json:"type"`   // INTERNAL | EXTERNAL
	Status          string    `json:"status"` // COMPLETED | FAILED | REJECTED | CLEARING | ...
	CreatedAt       time.Time `json:"created_at"`
}

// PagedTransfers represents a paginated list of transfers returned by S3.
type PagedTransfers struct {
	Items      []TransferDto `json:"items"`
	NextCursor *string       `json:"next_cursor"`
}

// TransferQuery specifies query parameters for fetching transfers in a time range.
type TransferQuery struct {
	From   *time.Time
	To     *time.Time
	Limit  int
	Cursor string
}

// FetchTransfers queries S3 for transfers within a time range.
// Target: GET /api/v1/transfers
func (c *S3Client) FetchTransfers(ctx context.Context, query TransferQuery) (*PagedTransfers, error) {
	endpoint := fmt.Sprintf("%s/api/v1/transfers", c.baseURL)

	params := url.Values{}
	if query.From != nil {
		params.Set("from", query.From.UTC().Format(time.RFC3339))
	}
	if query.To != nil {
		params.Set("to", query.To.UTC().Format(time.RFC3339))
	}
	limit := query.Limit
	if limit <= 0 {
		limit = 50
	} else if limit > 200 {
		limit = 200
	}
	params.Set("limit", strconv.Itoa(limit))
	if query.Cursor != "" {
		params.Set("cursor", query.Cursor)
	}

	endpoint = fmt.Sprintf("%s?%s", endpoint, params.Encode())

	_, bodyBytes, err := resilientDo(ctx, c.httpClient, "S3-PAY", c.retry, func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	})
	if err != nil {
		return nil, err
	}

	var result PagedTransfers
	if err := json.Unmarshal(bodyBytes, &result); err != nil {
		return nil, fmt.Errorf("unmarshal paged transfers: %w", err)
	}
	return &result, nil
}

// FetchAllTransfers collects all transfers in a date range by following cursor pagination.
func (c *S3Client) FetchAllTransfers(ctx context.Context, query TransferQuery) ([]TransferDto, error) {
	var all []TransferDto
	current := query
	for {
		page, err := c.FetchTransfers(ctx, current)
		if err != nil {
			return nil, err
		}
		all = append(all, page.Items...)
		if page.NextCursor == nil || *page.NextCursor == "" {
			break
		}
		current.Cursor = *page.NextCursor
	}
	return all, nil
}
