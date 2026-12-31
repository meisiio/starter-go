package clients

import (
	"bytes"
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

// DefaultS2BaseURL is the default location of the S2 Ledger service.
const DefaultS2BaseURL = "http://localhost:8082"

// S2ClientConfig holds configuration for the S2 Ledger client.
type S2ClientConfig struct {
	BaseURL string
	Timeout time.Duration
	// ReverseTimeout is longer: S2 calls S6 back to consume the approval. Zero means Timeout.
	ReverseTimeout time.Duration
	Retry          RetryPolicy
	ReadToken      string // Bearer token with ledger.read scope for GET endpoints
	ReverseToken   string // Bearer token with ledger.reverse scope for POST /reverse
}

// LoadS2Config loads S2 client settings from environment variables.
func LoadS2Config() S2ClientConfig {
	baseURL := os.Getenv("NEIGHBOR_BASE_URL")
	if baseURL == "" {
		baseURL = os.Getenv("S2_LEDGER_BASE_URL")
	}
	if baseURL == "" {
		baseURL = DefaultS2BaseURL
	}
	readToken := os.Getenv("S6_TO_S2_SERVICE_TOKEN")
	if readToken == "" {
		readToken = os.Getenv("S2_SERVICE_TOKEN")
	}
	if readToken == "" {
		readToken = os.Getenv("S2_READ_TOKEN")
	}
	reverseToken := os.Getenv("S2_REVERSE_TOKEN")
	if reverseToken == "" {
		reverseToken = readToken
	}
	if readToken == "" {
		readToken = reverseToken
	}
	return S2ClientConfig{
		BaseURL:      strings.TrimRight(baseURL, "/"),
		Timeout:      ParseTimeoutEnv("LEDGER_TIMEOUT_MS", DefaultUpstreamTimeoutMs),
		Retry:        DefaultRetryPolicy(),
		ReadToken:    readToken,
		ReverseToken: reverseToken,
	}
}

// S2Client communicates with Service 2 (Ledger & Balance - S2-LDG).
type S2Client struct {
	baseURL      string
	httpClient   *http.Client
	reverseHTTP  *http.Client
	retry        RetryPolicy
	readToken    string
	reverseToken string
}

// NewS2Client initializes a new S2Client with connection pooling, timeout, retry, and auth tokens.
func NewS2Client(cfg S2ClientConfig) *S2Client {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = ParseTimeoutEnv("LEDGER_TIMEOUT_MS", DefaultUpstreamTimeoutMs)
	}
	readToken := cfg.ReadToken
	reverseToken := cfg.ReverseToken
	if readToken == "" {
		readToken = reverseToken
	}
	if reverseToken == "" {
		reverseToken = readToken
	}
	reverseTimeout := cfg.ReverseTimeout
	if reverseTimeout <= 0 {
		reverseTimeout = timeout
	}
	return &S2Client{
		reverseHTTP:  NewPooledHTTPClient(reverseTimeout),
		baseURL:      strings.TrimRight(cfg.BaseURL, "/"),
		httpClient:   NewPooledHTTPClient(timeout),
		retry:        normalizeRetryPolicy(cfg.Retry),
		readToken:    readToken,
		reverseToken: reverseToken,
	}
}

// JournalLineDto represents a single debit/credit line of a ledger entry.
type JournalLineDto struct {
	LineNo       int    `json:"line_no"`
	AccountID    string `json:"account_id"`
	Direction    string `json:"direction"` // DEBIT | CREDIT
	Amount       int64  `json:"amount"`
	BalanceAfter int64  `json:"balance_after"`
}

// JournalEntryDto represents an official ledger journal entry.
type JournalEntryDto struct {
	ID              string           `json:"id"`
	EntryNumber     int64            `json:"entry_number"`
	EntryType       string           `json:"entry_type"`
	ReferenceID     *string          `json:"reference_id,omitempty"`
	TotalAmount     int64            `json:"total_amount"`
	PostedAt        time.Time        `json:"posted_at"`
	BusinessDate    string           `json:"business_date"`
	CorrelationID   string           `json:"correlation_id,omitempty"`
	ReversesEntryID *string          `json:"reverses_entry_id,omitempty"`
	IsReversed      bool             `json:"is_reversed,omitempty"`
	Lines           []JournalLineDto `json:"lines"`
}

// UnmarshalJSON accepts both real S2 MoneyDto ({"amount": 2500, "currency": "IRR"})
// and legacy integer total_amount formats.
func (e *JournalEntryDto) UnmarshalJSON(data []byte) error {
	var raw struct {
		ID              string           `json:"id"`
		EntryID         string           `json:"entry_id"`
		EntryNumber     int64            `json:"entry_number"`
		EntryType       string           `json:"entry_type"`
		ReferenceID     *string          `json:"reference_id,omitempty"`
		TotalAmount     json.RawMessage  `json:"total_amount"`
		PostedAt        time.Time        `json:"posted_at"`
		BusinessDate    string           `json:"business_date"`
		CorrelationID   string           `json:"correlation_id,omitempty"`
		ReversesEntryID *string          `json:"reverses_entry_id,omitempty"`
		IsReversed      bool             `json:"is_reversed,omitempty"`
		Lines           []JournalLineDto `json:"lines"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	id := raw.ID
	if id == "" {
		id = raw.EntryID
	}
	var totalAmt int64
	if len(bytes.TrimSpace(raw.TotalAmount)) > 0 && !bytes.Equal(bytes.TrimSpace(raw.TotalAmount), []byte("null")) {
		parsed, err := parseFlexibleMoney(raw.TotalAmount, "IRR")
		if err != nil {
			return fmt.Errorf("journal entry total_amount: %w", err)
		}
		totalAmt = parsed.Amount
	}
	*e = JournalEntryDto{
		ID:              id,
		EntryNumber:     raw.EntryNumber,
		EntryType:       raw.EntryType,
		ReferenceID:     raw.ReferenceID,
		TotalAmount:     totalAmt,
		PostedAt:        raw.PostedAt,
		BusinessDate:    raw.BusinessDate,
		CorrelationID:   raw.CorrelationID,
		ReversesEntryID: raw.ReversesEntryID,
		IsReversed:      raw.IsReversed,
		Lines:           raw.Lines,
	}
	if e.TotalAmount == 0 && len(e.Lines) > 0 {
		e.TotalAmount = e.DebitTotal()
	}
	return nil
}

// DebitTotal is the sum of the DEBIT lines of an entry.
func (e JournalEntryDto) DebitTotal() int64 {
	var sum int64
	for _, l := range e.Lines {
		if l.Direction == "DEBIT" {
			sum += l.Amount
		}
	}
	return sum
}

// JournalEntryQuery specifies query parameters for fetching journal entries.
type JournalEntryQuery struct {
	From        *time.Time
	To          *time.Time
	Limit       int
	Cursor      string
	AccountID   string
	ReferenceID string
}

// PagedJournalEntries represents a paginated response from S2.
type PagedJournalEntries struct {
	Items      []JournalEntryDto `json:"items"`
	NextCursor *string           `json:"next_cursor"`
}

// TrialBalanceAccountDto represents debit/credit summary for an account.
type TrialBalanceAccountDto struct {
	AccountID    string `json:"account_id"`
	TotalDebits  int64  `json:"total_debits"`
	TotalCredits int64  `json:"total_credits"`
	Balance      int64  `json:"balance"`
}

// UnmarshalJSON accepts both S2's singular (total_debit/total_credit) and plural field names.
func (a *TrialBalanceAccountDto) UnmarshalJSON(data []byte) error {
	var raw struct {
		AccountID    string `json:"account_id"`
		TotalDebit   *int64 `json:"total_debit"`
		TotalDebits  *int64 `json:"total_debits"`
		TotalCredit  *int64 `json:"total_credit"`
		TotalCredits *int64 `json:"total_credits"`
		Balance      int64  `json:"balance"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	a.AccountID = raw.AccountID
	a.Balance = raw.Balance
	if raw.TotalDebit != nil {
		a.TotalDebits = *raw.TotalDebit
	} else if raw.TotalDebits != nil {
		a.TotalDebits = *raw.TotalDebits
	}
	if raw.TotalCredit != nil {
		a.TotalCredits = *raw.TotalCredit
	} else if raw.TotalCredits != nil {
		a.TotalCredits = *raw.TotalCredits
	}
	return nil
}

// TrialBalanceResponse represents the trial balance integrity report from S2.
type TrialBalanceResponse struct {
	AsOfDate    string                   `json:"as_of_date"`
	TotalDebit  int64                    `json:"total_debit"`
	TotalCredit int64                    `json:"total_credit"`
	IsBalanced  bool                     `json:"is_balanced"`
	Accounts    []TrialBalanceAccountDto `json:"accounts"`
}

// ReverseRequest is the body S6 sends to S2 to reverse an entry after human approval.
type ReverseRequest struct {
	Reason     string `json:"reason"`
	CaseID     string `json:"case_id"`
	ApprovalID string `json:"approval_id"`
	EntryID    string `json:"entry_id"`
	Amount     Money  `json:"amount"`
}

func (c *S2Client) setAuth(req *http.Request, token string) {
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
}

// FetchJournalEntries queries GET /api/v1/journal-entries with Authorization: Bearer.
func (c *S2Client) FetchJournalEntries(ctx context.Context, query JournalEntryQuery) (*PagedJournalEntries, error) {
	endpoint := fmt.Sprintf("%s/api/v1/journal-entries", c.baseURL)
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
	if query.AccountID != "" {
		params.Set("account_id", query.AccountID)
	}
	if query.ReferenceID != "" {
		params.Set("reference_id", query.ReferenceID)
	}
	if len(params) > 0 {
		endpoint = fmt.Sprintf("%s?%s", endpoint, params.Encode())
	}

	_, bodyBytes, err := ResilientDo(ctx, c.httpClient, "S2-LDG", c.retry, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		c.setAuth(req, c.readToken)
		return req, nil
	})
	if err != nil {
		return nil, err
	}

	var result PagedJournalEntries
	if err := json.Unmarshal(bodyBytes, &result); err != nil {
		return nil, fmt.Errorf("unmarshal paged journal entries: %w", err)
	}
	return &result, nil
}

// FetchAllJournalEntries follows cursor pagination across all journal entries in the query window.
func (c *S2Client) FetchAllJournalEntries(ctx context.Context, query JournalEntryQuery) ([]JournalEntryDto, error) {
	var allEntries []JournalEntryDto
	current := query
	for {
		page, err := c.FetchJournalEntries(ctx, current)
		if err != nil {
			return nil, err
		}
		allEntries = append(allEntries, page.Items...)
		if page.NextCursor == nil || *page.NextCursor == "" {
			break
		}
		current.Cursor = *page.NextCursor
	}
	return allEntries, nil
}

// FetchTrialBalance queries GET /api/v1/reports/trial-balance with Authorization: Bearer.
func (c *S2Client) FetchTrialBalance(ctx context.Context) (*TrialBalanceResponse, error) {
	endpoint := fmt.Sprintf("%s/api/v1/reports/trial-balance", c.baseURL)
	_, bodyBytes, err := ResilientDo(ctx, c.httpClient, "S2-LDG", c.retry, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		c.setAuth(req, c.readToken)
		return req, nil
	})
	if err != nil {
		return nil, err
	}

	var tb TrialBalanceResponse
	if err := json.Unmarshal(bodyBytes, &tb); err != nil {
		return nil, fmt.Errorf("unmarshal trial balance: %w", err)
	}
	if !tb.IsBalanced || tb.TotalDebit != tb.TotalCredit {
		return &tb, fmt.Errorf("%w: total_debit=%d total_credit=%d is_balanced=%t",
			ErrTrialBalanceFailed, tb.TotalDebit, tb.TotalCredit, tb.IsBalanced)
	}
	return &tb, nil
}

// FetchJournalEntry queries GET /api/v1/journal-entries/{id} with Authorization: Bearer.
func (c *S2Client) FetchJournalEntry(ctx context.Context, id string) (*JournalEntryDto, error) {
	endpoint := fmt.Sprintf("%s/api/v1/journal-entries/%s", c.baseURL, url.PathEscape(id))
	_, body, err := ResilientDo(ctx, c.httpClient, "S2-LDG", c.retry, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		c.setAuth(req, c.readToken)
		return req, nil
	})
	if err != nil {
		return nil, err
	}
	var e JournalEntryDto
	if err := json.Unmarshal(body, &e); err != nil {
		return nil, fmt.Errorf("unmarshal journal entry: %w", err)
	}
	return &e, nil
}

// ReverseEntry calls POST /api/v1/journal-entries/{id}/reverse with Authorization: Bearer.
func (c *S2Client) ReverseEntry(ctx context.Context, idempotencyKey, entryID string, body ReverseRequest) (int, []byte, error) {
	endpoint := fmt.Sprintf("%s/api/v1/journal-entries/%s/reverse", c.baseURL, url.PathEscape(entryID))
	payload, err := json.Marshal(body)
	if err != nil {
		return 0, nil, err
	}
	return ResilientDo(ctx, c.reverseHTTP, "S2-LDG", c.retry, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", idempotencyKey)
		c.setAuth(req, c.reverseToken)
		return req, nil
	})
}
