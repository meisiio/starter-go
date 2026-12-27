package store

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// Cursor encodes keyset pagination position as base64url JSON.
type Cursor struct {
	CreatedAt time.Time `json:"created_at"`
	ID        string    `json:"id"`
}

// Encode serializes the cursor into an opaque URL-safe string.
func (c Cursor) Encode() string {
	raw, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(raw)
}

// DecodeCursor validates and parses an opaque cursor token.
func DecodeCursor(token string) (Cursor, error) {
	var c Cursor
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return c, fmt.Errorf("not valid base64url")
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return c, fmt.Errorf("not valid JSON")
	}
	if c.CreatedAt.IsZero() {
		return c, fmt.Errorf("created_at is missing")
	}
	if _, err := uuid.Parse(c.ID); err != nil {
		return c, fmt.Errorf("id is not a UUID")
	}
	return c, nil
}
