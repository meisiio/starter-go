package store

import (
	"encoding/base64"
	"testing"
	"time"
)

func TestCursorRoundTripAndValidation(t *testing.T) {
	want := Cursor{
		CreatedAt: time.Date(2026, 12, 27, 10, 30, 0, 123456000, time.UTC),
		ID:        "0192a7e4-6b1d-7c3e-9a41-2f5d8e0b7c11",
	}
	got, err := DecodeCursor(want.Encode())
	if err != nil {
		t.Fatalf("DecodeCursor: %v", err)
	}
	if !got.CreatedAt.Equal(want.CreatedAt) || got.ID != want.ID {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	enc := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	for _, bad := range []string{"%%%", enc("not json"), enc("{}"), enc(`{"id":"0192a7e4-6b1d-7c3e-9a41-2f5d8e0b7c11"}`), enc(`{"created_at":"2026-11-01T10:30:00Z","id":"abc"}`)} {
		if _, err := DecodeCursor(bad); err == nil {
			t.Errorf("expected error for cursor %q", bad)
		}
	}
}

func TestCanonicalRequestHash(t *testing.T) {
	h1 := CanonicalRequestHash([]byte(`{"b":2, "a":1}`))
	h2 := CanonicalRequestHash([]byte(`{"a":1,"b":2}`))
	h3 := CanonicalRequestHash([]byte(`{"a":1,"b":3}`))
	if h1 != h2 {
		t.Fatalf("canonical hash must ignore key order and whitespace: %s vs %s", h1, h2)
	}
	if h1 == h3 {
		t.Fatalf("different payload must produce different hash")
	}
}
