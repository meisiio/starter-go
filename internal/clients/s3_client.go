package clients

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
	Token   string // Bearer token sent to S3 endpoints
}

// LoadS3Config loads S3 client settings from environment variables.
func LoadS3Config() S3ClientConfig {
	baseURL := os.Getenv("S3_PAYMENT_BASE_URL")
	if baseURL == "" {
		baseURL = DefaultS3BaseURL
	}
	token := os.Getenv("S6_TO_S3_SERVICE_TOKEN")
	if token == "" {
		token = os.Getenv("S3_SERVICE_TOKEN")
	}
	if token == "" {
		token = os.Getenv("S3_NEIGHBOR_STATUS_BEARER_TOKEN")
	}
	return S3ClientConfig{
		BaseURL: strings.TrimRight(baseURL, "/"),
		Timeout: ParseTimeoutEnv("PAYMENT_TIMEOUT_MS", DefaultUpstreamTimeoutMs),
		Retry:   DefaultRetryPolicy(),
		Token:   token,
	}
}

// S3Client communicates with Service 3 (Payment Orchestrator - S3-PAY).
type S3Client struct {
	baseURL    string
	httpClient *http.Client
	retry      RetryPolicy
	token      string
}

// NewS3Client initializes a new S3Client with connection pooling, timeout, retry, and auth token.
func NewS3Client(cfg S3ClientConfig) *S3Client {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = ParseTimeoutEnv("PAYMENT_TIMEOUT_MS", DefaultUpstreamTimeoutMs)
	}
	return &S3Client{
		baseURL:    strings.TrimRight(cfg.BaseURL, "/"),
		httpClient: NewPooledHTTPClient(timeout),
		retry:      normalizeRetryPolicy(cfg.Retry),
		token:      cfg.Token,
	}
}

// TransferDto represents a transfer returned by S3 Payment.
type TransferDto struct {
	ID              string    `json:"id"`
	SourceAccountID string    `json:"source_account_id"`
	DestAccountID   string    `json:"destination_account_id,omitempty"`
	Amount          Money     `json:"amount"`
	Type            string    `json:"type"`              // INTERNAL | EXTERNAL
	Channel         string    `json:"channel,omitempty"` // SATNA | PAYA | RTGS | ACH
	IsInternal      bool      `json:"is_internal,omitempty"`
	Status          string    `json:"status"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at,omitempty"`
}

// UnmarshalJSON accepts both real S3 TransferDto (flat amount, currency, dest_account_id, is_internal)
// and legacy stub format (nested amount object, destination_account_id, type).
func (t *TransferDto) UnmarshalJSON(data []byte) error {
	var raw struct {
		ID                   string          `json:"id"`
		SourceAccountID      string          `json:"source_account_id"`
		DestinationAccountID string          `json:"destination_account_id"`
		DestAccountID        string          `json:"dest_account_id"`
		Amount               json.RawMessage `json:"amount"`
		Currency             string          `json:"currency"`
		Type                 string          `json:"type"`
		Channel              string          `json:"channel"`
		SettlementType       string          `json:"settlement_type"`
		IsInternal           *bool           `json:"is_internal"`
		Status               string          `json:"status"`
		CreatedAt            time.Time       `json:"created_at"`
		UpdatedAt            time.Time       `json:"updated_at"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	amt, err := parseFlexibleMoney(raw.Amount, raw.Currency)
	if err != nil {
		return fmt.Errorf("transfer amount: %w", err)
	}
	dest := raw.DestinationAccountID
	if dest == "" {
		dest = raw.DestAccountID
	}
	typ := strings.ToUpper(strings.TrimSpace(raw.Type))
	isInternal := false
	if raw.IsInternal != nil {
		isInternal = *raw.IsInternal
		if typ == "" {
			if isInternal {
				typ = "INTERNAL"
			} else {
				typ = "EXTERNAL"
			}
		}
	} else if typ == "INTERNAL" {
		isInternal = true
	}
	channel := strings.ToUpper(strings.TrimSpace(raw.Channel))
	if channel == "" {
		channel = strings.ToUpper(strings.TrimSpace(raw.SettlementType))
	}
	*t = TransferDto{
		ID:              raw.ID,
		SourceAccountID: raw.SourceAccountID,
		DestAccountID:   dest,
		Amount:          amt,
		Type:            typ,
		Channel:         channel,
		IsInternal:      isInternal,
		Status:          strings.ToUpper(strings.TrimSpace(raw.Status)),
		CreatedAt:       raw.CreatedAt,
		UpdatedAt:       raw.UpdatedAt,
	}
	return nil
}

// TransferStatusDto matches S3's GET /api/v1/transfers/{id}/status response.
type TransferStatusDto struct {
	ID                string    `json:"id"`
	Status            string    `json:"status"`
	IsInternal        bool      `json:"is_internal"`
	Amount            Money     `json:"amount"`
	ExternalReference string    `json:"external_reference,omitempty"`
	UpdatedAt         time.Time `json:"updated_at,omitempty"`
}

// UnmarshalJSON accepts flat integer or nested Money for amount.
func (s *TransferStatusDto) UnmarshalJSON(data []byte) error {
	var raw struct {
		ID                string          `json:"id"`
		Status            string          `json:"status"`
		IsInternal        bool            `json:"is_internal"`
		Amount            json.RawMessage `json:"amount"`
		Currency          string          `json:"currency"`
		ExternalReference string          `json:"external_reference"`
		UpdatedAt         time.Time       `json:"updated_at"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	amt, err := parseFlexibleMoney(raw.Amount, raw.Currency)
	if err != nil {
		return fmt.Errorf("transfer status amount: %w", err)
	}
	*s = TransferStatusDto{
		ID:                raw.ID,
		Status:            strings.ToUpper(strings.TrimSpace(raw.Status)),
		IsInternal:        raw.IsInternal,
		Amount:            amt,
		ExternalReference: raw.ExternalReference,
		UpdatedAt:         raw.UpdatedAt,
	}
	return nil
}

// PagedTransfers represents a paginated list of transfers returned by S3.
type PagedTransfers struct {
	Items      []TransferDto `json:"items"`
	NextCursor *string       `json:"next_cursor"`
}

// UnmarshalJSON accepts both "items" (OpenAPI/stubs) and "data" (real S3 TransferHistoryPageDto).
func (p *PagedTransfers) UnmarshalJSON(data []byte) error {
	var raw struct {
		Items      []TransferDto `json:"items"`
		Data       []TransferDto `json:"data"`
		NextCursor *string       `json:"next_cursor"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	items := raw.Items
	if items == nil && raw.Data != nil {
		items = raw.Data
	}
	*p = PagedTransfers{Items: items, NextCursor: raw.NextCursor}
	return nil
}

// TransferQuery specifies query parameters for fetching transfers in a time range.
type TransferQuery struct {
	From   *time.Time
	To     *time.Time
	Limit  int
	Cursor string
}

func (c *S3Client) setAuth(req *http.Request) {
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
}

// FetchTransfers queries GET /api/v1/transfers with Authorization: Bearer when configured.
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

	_, bodyBytes, err := ResilientDo(ctx, c.httpClient, "S3-PAY", c.retry, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		c.setAuth(req)
		return req, nil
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

// FetchTransferStatus queries GET /api/v1/transfers/{id}/status using the neighbor Bearer token.
func (c *S3Client) FetchTransferStatus(ctx context.Context, transferID string) (*TransferStatusDto, error) {
	endpoint := fmt.Sprintf("%s/api/v1/transfers/%s/status", c.baseURL, url.PathEscape(transferID))
	_, bodyBytes, err := ResilientDo(ctx, c.httpClient, "S3-PAY", c.retry, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		c.setAuth(req)
		return req, nil
	})
	if err != nil {
		return nil, err
	}
	var st TransferStatusDto
	if err := json.Unmarshal(bodyBytes, &st); err != nil {
		return nil, fmt.Errorf("unmarshal transfer status: %w", err)
	}
	return &st, nil
}
