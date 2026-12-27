package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"example.com/softwarelab/starter/internal/clients"
	"example.com/softwarelab/starter/internal/migrations"
	"github.com/google/uuid"
	"github.com/lib/pq"
)

type mockEventPublisher struct {
	mu       sync.Mutex
	failNext bool
	messages []struct {
		RoutingKey string
		EventID    string
		Payload    []byte
	}
}

func (m *mockEventPublisher) Publish(_ context.Context, routingKey, eventID string, payload []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failNext {
		return errors.New("simulated rabbitmq down")
	}
	cp := make([]byte, len(payload))
	copy(cp, payload)
	m.messages = append(m.messages, struct {
		RoutingKey string
		EventID    string
		Payload    []byte
	}{RoutingKey: routingKey, EventID: eventID, Payload: cp})
	return nil
}

func (m *mockEventPublisher) Close() error { return nil }

func isolatedStoreDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		dsn = os.Getenv("DATABASE_URL")
	}
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	admin, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := "store_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec("DROP SCHEMA " + schema + " CASCADE")
		admin.Close()
	})
	u, _ := url.Parse(dsn)
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	db, err := sql.Open("postgres", u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := migrations.Run(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestOutboxExceptionAndOutboxCommitAtomicallyAndRollbackTogether(t *testing.T) {
	db := isolatedStoreDB(t)
	ctx := context.Background()

	count := func(tbl string) int {
		var n int
		if err := db.QueryRow("SELECT COUNT(*) FROM " + tbl).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	excID, refID, acctID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	env := BuildExceptionOpenedEnvelope("corr-rollback-test", time.Now().UTC(), ExceptionOpenedData{
		ExceptionID:      excID,
		AccountID:        &acctID,
		ReferenceID:      refID,
		DiscrepancyType:  "AMOUNT_MISMATCH",
		ExpectedAmount:   clients.Money{Amount: 500000, Currency: "IRR"},
		ActualAmount:     clients.Money{Amount: 400000, Currency: "IRR"},
		DifferenceAmount: clients.Money{Amount: 100000, Currency: "IRR"},
		Status:           "OPEN",
		Description:      "rollback test",
	})

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO exceptions (id, account_id, reference_id, discrepancy_type, expected_amount, actual_amount, difference_amount, currency, status)
		VALUES ($1, $2, $3, 'AMOUNT_MISMATCH', 500000, 400000, 100000, 'IRR', 'OPEN')
	`, excID, acctID, refID); err != nil {
		t.Fatal(err)
	}
	if err := InsertOutboxEventTx(ctx, tx, RoutingKeyExceptionOpened, env); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if count("exceptions") != 0 || count("outbox") != 0 {
		t.Fatalf("rollback leaked rows: exceptions=%d outbox=%d", count("exceptions"), count("outbox"))
	}

	tx2, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx2.ExecContext(ctx, `
		INSERT INTO exceptions (id, account_id, reference_id, discrepancy_type, expected_amount, actual_amount, difference_amount, currency, status)
		VALUES ($1, $2, $3, 'AMOUNT_MISMATCH', 500000, 400000, 100000, 'IRR', 'OPEN')
	`, excID, acctID, refID); err != nil {
		t.Fatal(err)
	}
	if err := InsertOutboxEventTx(ctx, tx2, RoutingKeyExceptionOpened, env); err != nil {
		t.Fatal(err)
	}
	if err := tx2.Commit(); err != nil {
		t.Fatal(err)
	}
	if count("exceptions") != 1 || count("outbox") != 1 {
		t.Fatalf("commit did not write both atomically: exceptions=%d outbox=%d", count("exceptions"), count("outbox"))
	}

	// Verify relay defers while broker is down and publishes once recovered.
	pub := &mockEventPublisher{failNext: true}
	relay := NewOutboxRelay(db, pub, 50*time.Millisecond, "S6-RCN")
	if published, err := relay.PublishBatchOnce(ctx); err == nil || published != 0 {
		t.Errorf("expected deferred publish while broker down, got published=%d err=%v", published, err)
	}
	pub.failNext = false
	if published, err := relay.PublishBatchOnce(ctx); err != nil || published != 1 || len(pub.messages) != 1 {
		t.Fatalf("relay publish failed: published=%d msgs=%d err=%v", published, len(pub.messages), err)
	}
	if published2, err := relay.PublishBatchOnce(ctx); err != nil || published2 != 0 {
		t.Errorf("second relay poll published=%d err=%v; want 0, nil", published2, err)
	}
}

func TestUnitEventEnvelopeMatchesLabBankSchema(t *testing.T) {
	acct := uuid.NewString()
	env := BuildExceptionOpenedEnvelope("cid-schema-check", time.Now().UTC(), ExceptionOpenedData{
		ExceptionID:      uuid.NewString(),
		JobID:            uuid.NewString(),
		AccountID:        &acct,
		ReferenceID:      uuid.NewString(),
		DiscrepancyType:  "AMOUNT_MISMATCH",
		ExpectedAmount:   clients.Money{Amount: 25000000, Currency: "IRR"},
		ActualAmount:     clients.Money{Amount: 24500000, Currency: "IRR"},
		DifferenceAmount: clients.Money{Amount: 500000, Currency: "IRR"},
		Status:           "OPEN",
		Description:      "test mismatch",
	})
	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{
		"event_id": true, "event_type": true, "event_version": true, "occurred_at": true,
		"producer": true, "correlation_id": true, "aggregate_id": true, "data": true,
	}
	for k := range obj {
		if !allowed[k] {
			t.Errorf("unexpected top-level field %q", k)
		}
	}
	for _, req := range []string{"event_id", "event_type", "event_version", "occurred_at", "producer", "data"} {
		if _, ok := obj[req]; !ok {
			t.Errorf("missing required field %q", req)
		}
	}
	if obj["producer"] != "reconciliation" || obj["event_type"] != "ExceptionOpened" {
		t.Errorf("unexpected producer/event_type: %v / %v", obj["producer"], obj["event_type"])
	}
}

func TestWithTxRetryRetriesUpToThreeTimesAndReturnsErrConflict(t *testing.T) {
	var attempts int
	err := WithTxRetry(context.Background(), 3, func(ctx context.Context) error {
		attempts++
		return &pq.Error{Code: "40001"}
	})
	if attempts != 3 || !errors.Is(err, ErrConflict) {
		t.Fatalf("attempts=%d err=%v, want 3, ErrConflict", attempts, err)
	}
	attempts = 0
	err = WithTxRetry(context.Background(), 3, func(ctx context.Context) error {
		attempts++
		if attempts == 1 {
			return &pq.Error{Code: "40P01"}
		}
		return nil
	})
	if err != nil || attempts != 2 {
		t.Fatalf("want nil on 2nd attempt, got err=%v attempts=%d", err, attempts)
	}
}
