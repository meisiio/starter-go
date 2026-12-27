package clients

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// Money represents a monetary amount in Rials (GEN-03).
type Money struct {
	Amount   int64  `json:"amount"`
	Currency string `json:"currency"`
}

// parseStrictInt64 decodes a JSON integer token (rejecting floats like 1.5).
func parseStrictInt64(raw json.RawMessage) (int64, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0, fmt.Errorf("missing integer amount")
	}
	s := string(trimmed)
	if strings.ContainsAny(s, ".eE\"") {
		return 0, fmt.Errorf("amount must be an integer, got %s", s)
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid integer amount %s: %w", s, err)
	}
	return v, nil
}

// parseFlexibleMoney decodes either a GEN-03 object ({"amount": 2500, "currency": "IRR"})
// or a flat integer (2500) using fallbackCurrency (defaulting to "IRR").
func parseFlexibleMoney(raw json.RawMessage, fallbackCurrency string) (Money, error) {
	trimmed := bytes.TrimSpace(raw)
	if fallbackCurrency == "" {
		fallbackCurrency = "IRR"
	}
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return Money{Amount: 0, Currency: fallbackCurrency}, nil
	}
	if trimmed[0] == '{' {
		var obj struct {
			Amount   json.RawMessage `json:"amount"`
			Currency string          `json:"currency"`
		}
		if err := json.Unmarshal(trimmed, &obj); err != nil {
			return Money{}, fmt.Errorf("invalid money object: %w", err)
		}
		amt, err := parseStrictInt64(obj.Amount)
		if err != nil {
			return Money{}, err
		}
		cur := strings.TrimSpace(obj.Currency)
		if cur == "" {
			cur = fallbackCurrency
		}
		return Money{Amount: amt, Currency: cur}, nil
	}
	amt, err := parseStrictInt64(trimmed)
	if err != nil {
		return Money{}, err
	}
	return Money{Amount: amt, Currency: fallbackCurrency}, nil
}

// FlexibleMoney unmarshals both nested GEN-03 Money objects and flat integer amounts.
type FlexibleMoney Money

// UnmarshalJSON implements json.Unmarshaler.
func (m *FlexibleMoney) UnmarshalJSON(data []byte) error {
	parsed, err := parseFlexibleMoney(data, "IRR")
	if err != nil {
		return err
	}
	*m = FlexibleMoney(parsed)
	return nil
}

// MarshalJSON always emits the GEN-03 object form.
func (m FlexibleMoney) MarshalJSON() ([]byte, error) {
	return json.Marshal(Money(m))
}

// FlexibleInt64 unmarshals either a flat integer (2500) or a MoneyDto object ({"amount": 2500, "currency": "IRR"}).
type FlexibleInt64 int64

// UnmarshalJSON implements json.Unmarshaler.
func (v *FlexibleInt64) UnmarshalJSON(data []byte) error {
	parsed, err := parseFlexibleMoney(data, "IRR")
	if err != nil {
		return err
	}
	*v = FlexibleInt64(parsed.Amount)
	return nil
}
