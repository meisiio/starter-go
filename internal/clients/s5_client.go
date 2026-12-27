package clients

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
	Token   string // Optional Bearer token if S5 enables auth
}

// LoadS5Config loads S5 client settings from environment variables.
func LoadS5Config() S5ClientConfig {
	baseURL := os.Getenv("S5_SETTLEMENT_BASE_URL")
	if baseURL == "" {
		baseURL = DefaultS5BaseURL
	}
	token := os.Getenv("S6_TO_S5_SERVICE_TOKEN")
	if token == "" {
		token = os.Getenv("S5_SERVICE_TOKEN")
	}
	return S5ClientConfig{
		BaseURL: strings.TrimRight(baseURL, "/"),
		Timeout: ParseTimeoutEnv("SETTLEMENT_TIMEOUT_MS", DefaultUpstreamTimeoutMs),
		Retry:   DefaultRetryPolicy(),
		Token:   token,
	}
}

// S5Client communicates with Service 5 (Clearing & Settlement Gateway - S5-STL).
type S5Client struct {
	baseURL    string
	httpClient *http.Client
	retry      RetryPolicy
	token      string
}

// NewS5Client initializes a new S5Client with connection pooling, timeout, and retry policy.
func NewS5Client(cfg S5ClientConfig) *S5Client {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = ParseTimeoutEnv("SETTLEMENT_TIMEOUT_MS", DefaultUpstreamTimeoutMs)
	}
	return &S5Client{
		baseURL:    strings.TrimRight(cfg.BaseURL, "/"),
		httpClient: NewPooledHTTPClient(timeout),
		retry:      normalizeRetryPolicy(cfg.Retry),
		token:      cfg.Token,
	}
}

// SettlementTransactionItem represents a single transaction inside an S5 daily report.
type SettlementTransactionItem struct {
	TransactionReference string    `json:"transaction_reference"`
	TransferID           string    `json:"transfer_id"`
	AccountID            string    `json:"account_id"`
	Amount               Money     `json:"amount"`
	SourceBank           string    `json:"source_bank"`
	DestinationBank      string    `json:"destination_bank"`
	Channel              string    `json:"channel"`
	Status               string    `json:"status"`
	SettledAt            time.Time `json:"settled_at"`
}

// UnmarshalJSON accepts both real S5 camelCase/flat-amount JSON and OpenAPI snake_case/Money JSON.
func (s *SettlementTransactionItem) UnmarshalJSON(data []byte) error {
	var raw struct {
		TransactionReference string          `json:"transaction_reference"`
		TransferID           string          `json:"transfer_id"`
		TransactionIDCamel   string          `json:"transactionId"`
		TransactionIDSnake   string          `json:"transaction_id"`
		AccountID            string          `json:"account_id"`
		Amount               json.RawMessage `json:"amount"`
		Currency             string          `json:"currency"`
		SourceBank           string          `json:"source_bank"`
		DestinationBank      string          `json:"destination_bank"`
		SourceIban           string          `json:"sourceIban"`
		DestinationIban      string          `json:"destinationIban"`
		Channel              string          `json:"channel"`
		SettlementTypeCamel  string          `json:"settlementType"`
		SettlementTypeSnake  string          `json:"settlement_type"`
		Status               string          `json:"status"`
		SettledAtSnake       *time.Time      `json:"settled_at"`
		SettledAtCamel       *time.Time      `json:"settledAt"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	amt, err := parseFlexibleMoney(raw.Amount, raw.Currency)
	if err != nil {
		return fmt.Errorf("settlement item amount: %w", err)
	}
	transferID := firstNonEmpty(raw.TransferID, raw.TransactionIDCamel, raw.TransactionIDSnake, raw.TransactionReference)
	txRef := firstNonEmpty(raw.TransactionReference, raw.TransactionIDCamel, raw.TransactionIDSnake, raw.TransferID)
	channel := strings.ToUpper(firstNonEmpty(raw.Channel, raw.SettlementTypeCamel, raw.SettlementTypeSnake))
	var settledAt time.Time
	if raw.SettledAtSnake != nil {
		settledAt = *raw.SettledAtSnake
	} else if raw.SettledAtCamel != nil {
		settledAt = *raw.SettledAtCamel
	}
	*s = SettlementTransactionItem{
		TransactionReference: txRef,
		TransferID:           transferID,
		AccountID:            strings.TrimSpace(raw.AccountID),
		Amount:               amt,
		SourceBank:           firstNonEmpty(raw.SourceBank, raw.SourceIban),
		DestinationBank:      firstNonEmpty(raw.DestinationBank, raw.DestinationIban),
		Channel:              channel,
		Status:               strings.ToUpper(strings.TrimSpace(raw.Status)),
		SettledAt:            settledAt,
	}
	return nil
}

// SettlementReportResponse represents the daily settlement report from S5.
type SettlementReportResponse struct {
	ReportID     string                      `json:"report_id"`
	BusinessDate string                      `json:"business_date"`
	TotalRecords int                         `json:"total_records"`
	TotalAmount  Money                       `json:"total_amount"`
	GeneratedAt  time.Time                   `json:"generated_at"`
	Transactions []SettlementTransactionItem `json:"transactions"`
}

// UnmarshalJSON accepts both real S5 ReportData (with summary object) and OpenAPI snake_case shape.
func (r *SettlementReportResponse) UnmarshalJSON(data []byte) error {
	var raw struct {
		ReportID     string                      `json:"report_id"`
		BusinessDate string                      `json:"business_date"`
		TotalRecords *int                        `json:"total_records"`
		TotalAmount  json.RawMessage             `json:"total_amount"`
		GeneratedAt  *time.Time                  `json:"generated_at"`
		Transactions []SettlementTransactionItem `json:"transactions"`
		Summary      *struct {
			TotalCount  int64           `json:"totalCount"`
			TotalAmount json.RawMessage `json:"totalAmount"`
		} `json:"summary"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	var totalAmt Money
	totalAmt.Currency = "IRR"
	if len(raw.TotalAmount) > 0 && string(raw.TotalAmount) != "null" {
		parsed, err := parseFlexibleMoney(raw.TotalAmount, "IRR")
		if err != nil {
			return fmt.Errorf("settlement report total_amount: %w", err)
		}
		totalAmt = parsed
	} else if raw.Summary != nil && len(raw.Summary.TotalAmount) > 0 && string(raw.Summary.TotalAmount) != "null" {
		parsed, err := parseFlexibleMoney(raw.Summary.TotalAmount, "IRR")
		if err != nil {
			return fmt.Errorf("settlement report summary.totalAmount: %w", err)
		}
		totalAmt = parsed
	}
	totalRecords := len(raw.Transactions)
	if raw.TotalRecords != nil {
		totalRecords = *raw.TotalRecords
	} else if raw.Summary != nil {
		totalRecords = int(raw.Summary.TotalCount)
	}
	var generatedAt time.Time
	if raw.GeneratedAt != nil {
		generatedAt = *raw.GeneratedAt
	}
	*r = SettlementReportResponse{
		ReportID:     raw.ReportID,
		BusinessDate: raw.BusinessDate,
		TotalRecords: totalRecords,
		TotalAmount:  totalAmt,
		GeneratedAt:  generatedAt,
		Transactions: raw.Transactions,
	}
	return nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// FetchSettlementReport queries GET /api/v1/settlement-reports?date=YYYY-MM-DD.
func (c *S5Client) FetchSettlementReport(ctx context.Context, businessDate string) (*SettlementReportResponse, error) {
	params := url.Values{}
	params.Set("date", businessDate)
	endpoint := fmt.Sprintf("%s/api/v1/settlement-reports?%s", c.baseURL, params.Encode())

	_, bodyBytes, err := ResilientDo(ctx, c.httpClient, "S5-STL", c.retry, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		if c.token != "" {
			req.Header.Set("Authorization", "Bearer "+c.token)
		}
		return req, nil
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
