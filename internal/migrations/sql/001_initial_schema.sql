-- Migration 001: Initial schema for S6-RCN (no fake/demo seed data)

CREATE TABLE IF NOT EXISTS reconciliation_jobs (
    id UUID PRIMARY KEY,
    business_date DATE NOT NULL DEFAULT CURRENT_DATE,
    status VARCHAR(20) NOT NULL DEFAULT 'COMPLETED'
        CHECK (status IN ('PENDING', 'IN_PROGRESS', 'RUNNING', 'COMPLETED', 'PARTIAL', 'FAILED')),
    total_checked INT NOT NULL DEFAULT 0,
    matched_count INT NOT NULL DEFAULT 0,
    discrepancy_count INT NOT NULL DEFAULT 0,
    total_amount BIGINT NOT NULL DEFAULT 0,
    from_time TIMESTAMPTZ,
    to_time TIMESTAMPTZ,
    started_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    completed_at TIMESTAMPTZ,
    error_message TEXT
);

CREATE TABLE IF NOT EXISTS bank_accounts (
    account_id UUID PRIMARY KEY,
    account_number VARCHAR(50) NOT NULL UNIQUE,
    iban VARCHAR(34) NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS exceptions (
    id UUID PRIMARY KEY,
    job_id UUID REFERENCES reconciliation_jobs(id) ON DELETE SET NULL,
    account_id UUID,
    reference_id UUID NOT NULL,
    entry_id UUID,
    discrepancy_type VARCHAR(40) NOT NULL
        CHECK (discrepancy_type IN ('AMOUNT_MISMATCH', 'MISSING_IN_LEDGER', 'MISSING_IN_SETTLEMENT', 'STATUS_CONFLICT')),
    expected_amount BIGINT NOT NULL,
    actual_amount BIGINT NOT NULL,
    difference_amount BIGINT NOT NULL,
    currency CHAR(3) NOT NULL DEFAULT 'IRR',
    status VARCHAR(20) NOT NULL DEFAULT 'OPEN'
        CHECK (status IN ('OPEN', 'UNDER_REVIEW', 'RESOLVED', 'DISMISSED')),
    resolution_notes TEXT,
    resolved_by VARCHAR(100),
    version INT NOT NULL DEFAULT 1 CHECK (version >= 1),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_exceptions_account_id ON exceptions(account_id);
CREATE INDEX IF NOT EXISTS idx_exceptions_status_created ON exceptions(status, created_at DESC);

CREATE TABLE IF NOT EXISTS idempotency_keys (
    key            TEXT        NOT NULL,
    operation      TEXT        NOT NULL,
    request_hash   TEXT        NOT NULL,
    status_code    INTEGER,
    response_body  JSONB,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (key, operation)
);
CREATE INDEX IF NOT EXISTS idempotency_keys_created_at ON idempotency_keys (created_at);

CREATE TABLE IF NOT EXISTS outbox (
    id            BIGSERIAL   PRIMARY KEY,
    event_id      UUID        NOT NULL UNIQUE,
    routing_key   TEXT        NOT NULL,
    payload       JSONB       NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    published_at  TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS outbox_unpublished ON outbox (id) WHERE published_at IS NULL;
