package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"example.com/softwarelab/starter/internal/clients"
	"example.com/softwarelab/starter/internal/logging"
	"github.com/google/uuid"
	"github.com/lib/pq"
	amqp "github.com/rabbitmq/amqp091-go"
)

const (
	LabBankEventsExchange        = "labbank.events"
	ProducerReconciliation       = "reconciliation"
	EventTypeExceptionOpened     = "ExceptionOpened"
	RoutingKeyExceptionOpened    = "reconciliation.ExceptionOpened"
	EventTypeCorrectionApproved  = "CorrectionApproved"
	RoutingKeyCorrectionApproved = "reconciliation.CorrectionApproved"
)

// EventEnvelope strictly conforms to labbank-contracts/events/event-envelope.schema.json.
type EventEnvelope struct {
	EventID       string `json:"event_id"`
	EventType     string `json:"event_type"`
	EventVersion  int    `json:"event_version"`
	OccurredAt    string `json:"occurred_at"`
	Producer      string `json:"producer"`
	CorrelationID string `json:"correlation_id,omitempty"`
	AggregateID   string `json:"aggregate_id,omitempty"`
	Data          any    `json:"data"`
}

// ExceptionOpenedData is the domain payload for reconciliation.ExceptionOpened.
type ExceptionOpenedData struct {
	ExceptionID      string        `json:"exception_id"`
	JobID            string        `json:"job_id"`
	AccountID        *string       `json:"account_id,omitempty"`
	ReferenceID      string        `json:"reference_id"`
	DiscrepancyType  string        `json:"discrepancy_type"`
	ExpectedAmount   clients.Money `json:"expected_amount"`
	ActualAmount     clients.Money `json:"actual_amount"`
	DifferenceAmount clients.Money `json:"difference_amount"`
	Status           string        `json:"status"`
	Description      string        `json:"description"`
}

// BuildExceptionOpenedEnvelope constructs a schema-compliant ExceptionOpened event envelope.
func BuildExceptionOpenedEnvelope(cid string, occurredAt time.Time, data ExceptionOpenedData) EventEnvelope {
	return EventEnvelope{
		EventID:       uuid.NewString(),
		EventType:     EventTypeExceptionOpened,
		EventVersion:  1,
		OccurredAt:    occurredAt.UTC().Format(time.RFC3339Nano),
		Producer:      ProducerReconciliation,
		CorrelationID: cid,
		AggregateID:   data.ExceptionID,
		Data:          data,
	}
}

// InsertOutboxEventTx writes a domain event into the outbox table inside an existing DB transaction.
func InsertOutboxEventTx(ctx context.Context, tx *sql.Tx, routingKey string, env EventEnvelope) error {
	payload, err := json.Marshal(env)
	if err != nil {
		return fmt.Errorf("marshal outbox event: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO outbox (event_id, routing_key, payload)
		VALUES ($1, $2, $3::jsonb)
	`, env.EventID, routingKey, string(payload)); err != nil {
		return fmt.Errorf("insert outbox row: %w", err)
	}
	return nil
}

type outboxRow struct {
	ID         int64
	EventID    string
	RoutingKey string
	Payload    []byte
}

// EventPublisher abstracts confirmed event publishing (implemented by RabbitMQPublisher).
type EventPublisher interface {
	Publish(ctx context.Context, routingKey, eventID string, payload []byte) error
	Close() error
}

// RabbitMQPublisher publishes persistent JSON events to labbank.events with publisher confirms.
type RabbitMQPublisher struct {
	url      string
	mu       sync.Mutex
	conn     *amqp.Connection
	ch       *amqp.Channel
	confirms <-chan amqp.Confirmation
}

// NewRabbitMQPublisher creates a lazy-connecting RabbitMQ publisher.
func NewRabbitMQPublisher(amqpURL string) *RabbitMQPublisher {
	return &RabbitMQPublisher{url: amqpURL}
}

func (p *RabbitMQPublisher) ensureChannelLocked() error {
	if p.conn != nil && !p.conn.IsClosed() && p.ch != nil && !p.ch.IsClosed() {
		return nil
	}
	p.resetLocked()

	conn, err := amqp.DialConfig(p.url, amqp.Config{Dial: amqp.DefaultDial(3 * time.Second)})
	if err != nil {
		return fmt.Errorf("dial rabbitmq: %w", err)
	}
	ch, err := conn.Channel()
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("open rabbitmq channel: %w", err)
	}
	if err := ch.ExchangeDeclare(LabBankEventsExchange, "topic", true, false, false, false, nil); err != nil {
		_ = ch.Close()
		_ = conn.Close()
		return fmt.Errorf("declare exchange %s: %w", LabBankEventsExchange, err)
	}
	if err := ch.Confirm(false); err != nil {
		_ = ch.Close()
		_ = conn.Close()
		return fmt.Errorf("enable publisher confirms: %w", err)
	}
	p.conn = conn
	p.ch = ch
	p.confirms = ch.NotifyPublish(make(chan amqp.Confirmation, 100))
	return nil
}

func (p *RabbitMQPublisher) resetLocked() {
	if p.ch != nil {
		_ = p.ch.Close()
		p.ch = nil
	}
	if p.conn != nil {
		_ = p.conn.Close()
		p.conn = nil
	}
	p.confirms = nil
}

// Publish sends one persistent event and waits for broker confirmation.
func (p *RabbitMQPublisher) Publish(ctx context.Context, routingKey, eventID string, payload []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	if err := p.ensureChannelLocked(); err != nil {
		return err
	}
	if err := p.ch.PublishWithContext(
		ctx, LabBankEventsExchange, routingKey, false, false,
		amqp.Publishing{
			DeliveryMode: amqp.Persistent,
			ContentType:  "application/json",
			MessageId:    eventID,
			Timestamp:    time.Now().UTC(),
			Body:         payload,
		},
	); err != nil {
		p.resetLocked()
		return fmt.Errorf("publish %s (%s): %w", routingKey, eventID, err)
	}
	select {
	case conf, ok := <-p.confirms:
		if !ok || !conf.Ack {
			p.resetLocked()
			return fmt.Errorf("rabbitmq nack for event %s", eventID)
		}
		return nil
	case <-time.After(3 * time.Second):
		p.resetLocked()
		return fmt.Errorf("timed out waiting for publisher confirm for event %s", eventID)
	case <-ctx.Done():
		p.resetLocked()
		return ctx.Err()
	}
}

// Close closes the underlying AMQP channel and connection.
func (p *RabbitMQPublisher) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.resetLocked()
	return nil
}

// OutboxRelay polls unpublished outbox rows with FOR UPDATE SKIP LOCKED and publishes them.
type OutboxRelay struct {
	db           *sql.DB
	publisher    EventPublisher
	pollInterval time.Duration
	serviceName  string
}

// NewOutboxRelay constructs a new OutboxRelay.
func NewOutboxRelay(db *sql.DB, publisher EventPublisher, pollInterval time.Duration, serviceName string) *OutboxRelay {
	if pollInterval <= 0 {
		pollInterval = 500 * time.Millisecond
	}
	if serviceName == "" {
		serviceName = "S6-RCN"
	}
	return &OutboxRelay{
		db:           db,
		publisher:    publisher,
		pollInterval: pollInterval,
		serviceName:  serviceName,
	}
}

// Start runs the relay loop until ctx is canceled.
func (r *OutboxRelay) Start(ctx context.Context) {
	ticker := time.NewTicker(r.pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := r.PublishBatchOnce(ctx); err != nil && ctx.Err() == nil {
				logging.LogJSON("WARN", r.serviceName, "", "outbox relay publish batch deferred", map[string]any{
					"error": err.Error(),
				})
			}
		}
	}
}

// PublishBatchOnce locks up to 100 unpublished rows, publishes them, and marks confirmed ones published.
func (r *OutboxRelay) PublishBatchOnce(ctx context.Context) (int, error) {
	if r.db == nil || r.publisher == nil {
		return 0, nil
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin outbox tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `
		SELECT id, event_id::text, routing_key, payload
		FROM outbox
		WHERE published_at IS NULL
		ORDER BY id
		LIMIT 100
		FOR UPDATE SKIP LOCKED
	`)
	if err != nil {
		return 0, fmt.Errorf("select outbox rows: %w", err)
	}
	var batch []outboxRow
	for rows.Next() {
		var row outboxRow
		if err := rows.Scan(&row.ID, &row.EventID, &row.RoutingKey, &row.Payload); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("scan outbox row: %w", err)
		}
		batch = append(batch, row)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("iterate outbox rows: %w", err)
	}
	if len(batch) == 0 {
		return 0, nil
	}

	var publishedIDs []int64
	var firstErr error
	for _, row := range batch {
		if err := r.publisher.Publish(ctx, row.RoutingKey, row.EventID, row.Payload); err != nil {
			firstErr = err
			break
		}
		publishedIDs = append(publishedIDs, row.ID)
		logging.LogJSON("INFO", r.serviceName, extractCorrelationID(row.Payload), "outbox event published", map[string]any{
			"event_id":    row.EventID,
			"routing_key": row.RoutingKey,
			"outbox_id":   row.ID,
		})
	}
	if len(publishedIDs) > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE outbox SET published_at = NOW() WHERE id = ANY($1)`, pq.Array(publishedIDs)); err != nil {
			return 0, fmt.Errorf("mark outbox published: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return 0, fmt.Errorf("commit outbox tx: %w", err)
		}
	}
	return len(publishedIDs), firstErr
}

func extractCorrelationID(payload []byte) string {
	var partial struct {
		CorrelationID string `json:"correlation_id"`
	}
	_ = json.Unmarshal(payload, &partial)
	return partial.CorrelationID
}
