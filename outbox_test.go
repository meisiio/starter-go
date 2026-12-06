package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

type publishedMsg struct {
	RoutingKey string
	EventID    string
	Payload    []byte
}

type mockEventPublisher struct {
	mu       sync.Mutex
	failNext bool
	messages []publishedMsg
}

func (m *mockEventPublisher) Publish(_ context.Context, routingKey, eventID string, payload []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failNext {
		return errors.New("simulated rabbitmq down")
	}
	cp := make([]byte, len(payload))
	copy(cp, payload)
	m.messages = append(m.messages, publishedMsg{
		RoutingKey: routingKey,
		EventID:    eventID,
		Payload:    cp,
	})
	return nil
}

func (m *mockEventPublisher) Close() error { return nil }

// Section 4 Test 1 (Atomicity): Exception and outbox row are written in one DB transaction;
// if the transaction rolls back, neither row remains.
func TestOutboxExceptionAndOutboxCommitAtomicallyAndRollbackTogether(t *testing.T) {
	srv, _ := lab5SeededServer(t)
	ctx := context.Background()

	beforeExc := lab5CountRows(t, srv.db, "exceptions")
	beforeOut := lab5CountRows(t, srv.db, "outbox")

	// 1. Rolled-back transaction must leave neither exception nor outbox row.
	tx, err := srv.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	excID := uuid.NewString()
	refID := uuid.NewString()
	acctID := "a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11"
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO exceptions
			(id, account_id, reference_id, discrepancy_type, expected_amount, actual_amount, difference_amount, currency, status)
		VALUES ($1, $2, $3, 'AMOUNT_MISMATCH', 500000, 400000, 100000, 'IRR', 'OPEN')
	`, excID, acctID, refID); err != nil {
		t.Fatalf("insert exception: %v", err)
	}
	env := BuildExceptionOpenedEnvelope("corr-rollback-test", time.Now().UTC(), ExceptionOpenedData{
		ExceptionID:      excID,
		AccountID:        acctID,
		ReferenceID:      refID,
		DiscrepancyType:  "AMOUNT_MISMATCH",
		ExpectedAmount:   Money{Amount: 500000, Currency: "IRR"},
		ActualAmount:     Money{Amount: 400000, Currency: "IRR"},
		DifferenceAmount: Money{Amount: 100000, Currency: "IRR"},
		Status:           "OPEN",
		Description:      "rollback test",
	})
	if err := insertOutboxEventTx(ctx, tx, RoutingKeyExceptionOpened, env); err != nil {
		t.Fatalf("insert outbox: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback tx: %v", err)
	}

	if got := lab5CountRows(t, srv.db, "exceptions"); got != beforeExc {
		t.Errorf("exceptions after rollback = %d, want %d", got, beforeExc)
	}
	if got := lab5CountRows(t, srv.db, "outbox"); got != beforeOut {
		t.Errorf("outbox after rollback = %d, want %d", got, beforeOut)
	}

	// 2. Committed transaction writes both atomically.
	tx2, err := srv.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin tx2: %v", err)
	}
	if _, err := tx2.ExecContext(ctx, `
		INSERT INTO exceptions
			(id, account_id, reference_id, discrepancy_type, expected_amount, actual_amount, difference_amount, currency, status)
		VALUES ($1, $2, $3, 'AMOUNT_MISMATCH', 500000, 400000, 100000, 'IRR', 'OPEN')
	`, excID, acctID, refID); err != nil {
		t.Fatalf("insert exception tx2: %v", err)
	}
	if err := insertOutboxEventTx(ctx, tx2, RoutingKeyExceptionOpened, env); err != nil {
		t.Fatalf("insert outbox tx2: %v", err)
	}
	if err := tx2.Commit(); err != nil {
		t.Fatalf("commit tx2: %v", err)
	}

	if got := lab5CountRows(t, srv.db, "exceptions"); got != beforeExc+1 {
		t.Errorf("exceptions after commit = %d, want %d", got, beforeExc+1)
	}
	if got := lab5CountRows(t, srv.db, "outbox"); got != beforeOut+1 {
		t.Errorf("outbox after commit = %d, want %d", got, beforeOut+1)
	}
}

// Section 4 Test 2 (RCN-NFR-02): Running reconciliation twice on the exact same window
// (even with different Idempotency-Keys) emits only ONE ExceptionOpened event per discrepancy.
func TestOutboxRerunSameWindowEmitsOnlyOneEventPerDiscrepancy(t *testing.T) {
	srv, _ := lab5SeededServer(t)

	refMatch := uuid.NewString()
	refMismatch := uuid.NewString()
	acctID := "a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11"

	s2Stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(PagedJournalEntries{
			Items: []JournalEntryDto{
				{
					ID:           uuid.NewString(),
					EntryNumber:  101,
					EntryType:    "TRANSFER_EXTERNAL",
					ReferenceID:  &refMatch,
					TotalAmount:  1000000,
					PostedAt:     time.Now().UTC(),
					BusinessDate: "2026-12-06",
					Lines:        []JournalLineDto{{LineNo: 1, AccountID: acctID, Direction: "DEBIT", Amount: 1000000}},
				},
				{
					ID:           uuid.NewString(),
					EntryNumber:  102,
					EntryType:    "TRANSFER_EXTERNAL",
					ReferenceID:  &refMismatch,
					TotalAmount:  5000000,
					PostedAt:     time.Now().UTC(),
					BusinessDate: "2026-12-06",
					Lines:        []JournalLineDto{{LineNo: 1, AccountID: acctID, Direction: "DEBIT", Amount: 5000000}},
				},
			},
		})
	}))
	defer s2Stub.Close()

	s5Stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(SettlementReportResponse{
			ReportID:     uuid.NewString(),
			BusinessDate: "2026-12-06",
			TotalRecords: 2,
			TotalAmount:  Money{Amount: 5800000, Currency: "IRR"},
			GeneratedAt:  time.Now().UTC(),
			Transactions: []SettlementTransactionItem{
				{
					TransactionReference: "TX-MATCH",
					TransferID:           refMatch,
					AccountID:            acctID,
					Amount:               Money{Amount: 1000000, Currency: "IRR"},
					SourceBank:           "099",
					DestinationBank:      "012",
					Channel:              "PAYA",
					Status:               "SETTLED",
					SettledAt:            time.Now().UTC(),
				},
				{
					TransactionReference: "TX-MISMATCH",
					TransferID:           refMismatch,
					AccountID:            acctID,
					Amount:               Money{Amount: 4800000, Currency: "IRR"}, // 200,000 IRR diff!
					SourceBank:           "099",
					DestinationBank:      "012",
					Channel:              "PAYA",
					Status:               "SETTLED",
					SettledAt:            time.Now().UTC(),
				},
			},
		})
	}))
	defer s5Stub.Close()

	srv.s2Client = NewS2Client(S2ClientConfig{BaseURL: s2Stub.URL, Timeout: time.Second})
	srv.s5Client = NewS5Client(S5ClientConfig{BaseURL: s5Stub.URL, Timeout: time.Second})
	router := lab5Router(srv)

	beforeExc := lab5CountRows(t, srv.db, "exceptions")
	beforeOut := lab5CountRows(t, srv.db, "outbox")

	reqBody := `{"from_time":"2026-12-06T00:00:00Z","to_time":"2026-12-06T23:59:59Z","scope":"ALL"}`

	// Run 1
	rec1 := doJSONPost(router, "/api/v1/reconciliation-runs", reqBody, map[string]string{
		"Idempotency-Key":  uuid.NewString(),
		"X-Correlation-ID": "rerun-cid-1",
	})
	if rec1.Code != http.StatusCreated {
		t.Fatalf("run 1 status = %d, want 201 (body: %s)", rec1.Code, rec1.Body.String())
	}
	var job1 ReconciliationJob
	_ = json.Unmarshal(rec1.Body.Bytes(), &job1)
	if job1.Status != "COMPLETED" || job1.MatchedCount != 1 || job1.DiscrepancyCount != 1 {
		t.Errorf("run 1 unexpected job: %+v", job1)
	}

	// Run 2 on the exact same window with a DIFFERENT Idempotency-Key
	rec2 := doJSONPost(router, "/api/v1/reconciliation-runs", reqBody, map[string]string{
		"Idempotency-Key":  uuid.NewString(),
		"X-Correlation-ID": "rerun-cid-2",
	})
	if rec2.Code != http.StatusCreated {
		t.Fatalf("run 2 status = %d, want 201 (body: %s)", rec2.Code, rec2.Body.String())
	}

	// Still strictly 1 new exception and 1 ExceptionOpened outbox event (RCN-NFR-02)!
	if got := lab5CountRows(t, srv.db, "exceptions"); got != beforeExc+1 {
		t.Errorf("exceptions after 2 runs = %d, want %d", got, beforeExc+1)
	}
	if got := lab5CountRows(t, srv.db, "outbox"); got != beforeOut+1 {
		t.Errorf("outbox rows after 2 runs = %d, want %d (duplicate event emitted!)", got, beforeOut+1)
	}

	// Verify relay defers while broker is down and publishes once broker returns.
	pub := &mockEventPublisher{failNext: true}
	relay := NewOutboxRelay(srv.db, pub, 50*time.Millisecond, "S6-RCN")

	if published, err := relay.PublishBatchOnce(context.Background()); err == nil || published != 0 {
		t.Errorf("expected deferred publish while broker down, got published=%d err=%v", published, err)
	}

	pub.failNext = false
	published, err := relay.PublishBatchOnce(context.Background())
	if err != nil {
		t.Fatalf("relay publish failed after broker recovery: %v", err)
	}
	if published != 1 || len(pub.messages) != 1 {
		t.Fatalf("published = %d (msgs=%d), want 1", published, len(pub.messages))
	}
	if pub.messages[0].RoutingKey != RoutingKeyExceptionOpened {
		t.Errorf("routing_key = %q, want %q", pub.messages[0].RoutingKey, RoutingKeyExceptionOpened)
	}

	// Subsequent poll publishes 0 rows because published_at is now set.
	if published2, err := relay.PublishBatchOnce(context.Background()); err != nil || published2 != 0 {
		t.Errorf("second relay poll published = %d, err = %v; want 0, nil", published2, err)
	}
}

// Section 5 Scenario 1 (Automated check): When S5 is unavailable while S2 succeeds,
// reconciliation finishes with status PARTIAL and returns 201 (RCN-NFR-03).
func TestReconciliationPartialStatusWhenS5Unavailable(t *testing.T) {
	srv, _ := lab5SeededServer(t)

	ref1 := uuid.NewString()
	s2Stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(PagedJournalEntries{
			Items: []JournalEntryDto{
				{
					ID:           uuid.NewString(),
					EntryNumber:  201,
					EntryType:    "TRANSFER_INTERNAL",
					ReferenceID:  &ref1,
					TotalAmount:  750000,
					PostedAt:     time.Now().UTC(),
					BusinessDate: "2026-12-06",
				},
			},
		})
	}))
	defer s2Stub.Close()

	s5Down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	s5Down.Close() // closed port: connection refused

	srv.s2Client = NewS2Client(S2ClientConfig{BaseURL: s2Stub.URL, Timeout: time.Second})
	srv.s5Client = NewS5Client(S5ClientConfig{
		BaseURL: s5Down.URL,
		Timeout: 200 * time.Millisecond,
		Retry:   RetryPolicy{MaxAttempts: 3, InitialInterval: 20 * time.Millisecond},
	})
	router := lab5Router(srv)

	rec := doJSONPost(router, "/api/v1/reconciliation-runs",
		`{"from_time":"2026-12-06T00:00:00Z","to_time":"2026-12-06T23:59:59Z","scope":"ALL"}`,
		map[string]string{"Idempotency-Key": uuid.NewString(), "X-Correlation-ID": "partial-s5-down"},
	)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 PARTIAL (body: %s)", rec.Code, rec.Body.String())
	}
	var job ReconciliationJob
	if err := json.Unmarshal(rec.Body.Bytes(), &job); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if job.Status != "PARTIAL" {
		t.Errorf("job.Status = %q, want PARTIAL", job.Status)
	}
	if job.MatchedCount != 1 {
		t.Errorf("job.MatchedCount = %d, want 1", job.MatchedCount)
	}
}

// Section 4: Verify EventEnvelope conforms strictly to event-envelope.schema.json (no extra properties).
func TestUnitEventEnvelopeMatchesLabBankSchema(t *testing.T) {
	excID := uuid.NewString()
	env := BuildExceptionOpenedEnvelope("cid-schema-check", time.Now().UTC(), ExceptionOpenedData{
		ExceptionID:      excID,
		JobID:            uuid.NewString(),
		AccountID:        uuid.NewString(),
		ReferenceID:      uuid.NewString(),
		DiscrepancyType:  "AMOUNT_MISMATCH",
		ExpectedAmount:   Money{Amount: 25000000, Currency: "IRR"},
		ActualAmount:     Money{Amount: 24500000, Currency: "IRR"},
		DifferenceAmount: Money{Amount: 500000, Currency: "IRR"},
		Status:           "OPEN",
		Description:      "test mismatch",
	})

	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}

	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}

	allowed := map[string]bool{
		"event_id":       true,
		"event_type":     true,
		"event_version":  true,
		"occurred_at":    true,
		"producer":       true,
		"correlation_id": true,
		"aggregate_id":   true,
		"data":           true,
	}
	for k := range obj {
		if !allowed[k] {
			t.Errorf("unexpected top-level field %q (schema sets additionalProperties: false)", k)
		}
	}
	for _, req := range []string{"event_id", "event_type", "event_version", "occurred_at", "producer", "data"} {
		if _, ok := obj[req]; !ok {
			t.Errorf("missing required envelope field %q", req)
		}
	}
	if obj["producer"] != "reconciliation" {
		t.Errorf("producer = %v, want reconciliation", obj["producer"])
	}
	if obj["event_type"] != "ExceptionOpened" {
		t.Errorf("event_type = %v, want ExceptionOpened", obj["event_type"])
	}
	if _, err := uuid.Parse(obj["event_id"].(string)); err != nil {
		t.Errorf("event_id is not a valid UUID: %v", err)
	}
	if _, err := uuid.Parse(obj["aggregate_id"].(string)); err != nil {
		t.Errorf("aggregate_id is not a valid UUID: %v", err)
	}
	if _, err := time.Parse(time.RFC3339Nano, obj["occurred_at"].(string)); err != nil {
		t.Errorf("occurred_at is not RFC3339: %v", err)
	}
}
