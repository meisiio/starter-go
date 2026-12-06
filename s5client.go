package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// DefaultS5BaseURL is the default location of the S5 Settlement service.
const DefaultS5BaseURL = "http://localhost:8085"

// S5ClientConfig holds configuration for the S5 Settlement client.
type S5ClientConfig struct {
	BaseURL string
	Timeout time.Duration
	Retry   RetryPolicy
}

// LoadS5Config loads S5 client settings from environment variables.
func LoadS5Config() S5ClientConfig {
	baseURL := os.Getenv("S5_SETTLEMENT_BASE_URL")
	if baseURL == "" {
		baseURL = DefaultS5BaseURL
	}
	return S5ClientConfig{
		BaseURL: strings.TrimRight(baseURL, "/"),
		Timeout: parseTimeoutEnv("SETTLEMENT_TIMEOUT_MS", defaultUpstreamTimeoutMs),
		Retry:   DefaultRetryPolicy(),
	}
}

// S5Client communicates with Service 5 (Clearing & Settlement Gateway - S5-STL).
type S5Client struct {
	baseURL    string
	httpClient *http.Client
	retry      RetryPolicy
}

// NewS5Client initializes a new S5Client with connection pooling, per-attempt timeout, and retry policy.
func NewS5Client(cfg S5ClientConfig) *S5Client {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = parseTimeoutEnv("SETTLEMENT_TIMEOUT_MS", defaultUpstreamTimeoutMs)
	}
	return &S5Client{
		baseURL:    strings.TrimRight(cfg.BaseURL, "/"),
		httpClient: newPooledHTTPClient(timeout),
		retry:      normalizeRetryPolicy(cfg.Retry),
	}
}

// SettlementTransactionItem matches openapi/settlement.yaml SettlementTransactionItem.
type SettlementTransactionItem struct {
	TransactionReference string    `json:"transaction_reference"`
	TransferID           string    `json:"transfer_id"`
	AccountID            string    `json:"account_id"`
	Amount               Money     `json:"amount"`
	SourceBank           string    `json:"source_bank"`
	DestinationBank      string    `json:"destination_bank"`
	Channel              string    `json:"channel"`
	Status               string    `json:"status"` // SETTLED | REJECTED | RETURNED
	SettledAt            time.Time `json:"settled_at"`
}

// SettlementReportResponse matches openapi/settlement.yaml SettlementReportResponse.
type SettlementReportResponse struct {
	ReportID     string                      `json:"report_id"`
	BusinessDate string                      `json:"business_date"`
	TotalRecords int                         `json:"total_records"`
	TotalAmount  Money                       `json:"total_amount"`
	GeneratedAt  time.Time                   `json:"generated_at"`
	Transactions []SettlementTransactionItem `json:"transactions"`
}

// FetchSettlementReport queries S5 for the daily settlement report.
// Target: GET /api/v1/settlement-reports?date=YYYY-MM-DD
func (c *S5Client) FetchSettlementReport(ctx context.Context, businessDate string) (*SettlementReportResponse, error) {
	params := url.Values{}
	params.Set("date", businessDate)
	endpoint := fmt.Sprintf("%s/api/v1/settlement-reports?%s", c.baseURL, params.Encode())

	_, bodyBytes, err := resilientDo(ctx, c.httpClient, "S5-STL", c.retry, func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	})
	if err != nil {
		return nil, err
	}

	var report SettlementReportResponse
	if err := json.Unmarshal(bodyBytes, &report); err != nil {
		return nil, fmt.Errorf("unmarshal settlement report: %w", err)
	}
	return &report, nil
}
