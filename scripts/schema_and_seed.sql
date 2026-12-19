-- ============================================================================
-- LabBank Service 6 (S6-RCN) - PostgreSQL Schema & Seed Migration Script
-- Jira Task: KAN-10 (Design PostgreSQL Schema and Seed Data for Reconciliation & Exceptions)
-- ============================================================================

-- 1. Table: reconciliation_jobs
CREATE TABLE IF NOT EXISTS reconciliation_jobs (
    id UUID PRIMARY KEY,
    business_date DATE NOT NULL,
    status VARCHAR(20) NOT NULL CHECK (status IN ('PENDING', 'IN_PROGRESS', 'RUNNING', 'COMPLETED', 'PARTIAL', 'FAILED')),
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

-- 2. Table: bank_accounts (known bank accounts for validation & consumer query verification)
CREATE TABLE IF NOT EXISTS bank_accounts (
    account_id UUID PRIMARY KEY,
    account_number VARCHAR(50) NOT NULL UNIQUE,
    iban VARCHAR(34) NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- 3. Table: exceptions
CREATE TABLE IF NOT EXISTS exceptions (
    id UUID PRIMARY KEY,
    job_id UUID REFERENCES reconciliation_jobs(id) ON DELETE SET NULL,
    account_id UUID NOT NULL,
    reference_id UUID NOT NULL,
    entry_id UUID,
    discrepancy_type VARCHAR(40) NOT NULL CHECK (discrepancy_type IN ('AMOUNT_MISMATCH', 'MISSING_IN_LEDGER', 'MISSING_IN_SETTLEMENT', 'STATUS_CONFLICT')),
    expected_amount BIGINT NOT NULL,
    actual_amount BIGINT NOT NULL,
    difference_amount BIGINT NOT NULL,
    currency CHAR(3) NOT NULL DEFAULT 'IRR',
    status VARCHAR(20) NOT NULL DEFAULT 'OPEN' CHECK (status IN ('OPEN', 'UNDER_REVIEW', 'RESOLVED', 'DISMISSED')),
    resolution_notes TEXT,
    resolved_by VARCHAR(100),
    version INT NOT NULL DEFAULT 1 CHECK (version >= 1),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- Session 10 additive Expand-only migrations (backward-compatible with v0.9.0)
ALTER TABLE exceptions ADD COLUMN IF NOT EXISTS resolved_by VARCHAR(100);
ALTER TABLE exceptions ADD COLUMN IF NOT EXISTS version INT NOT NULL DEFAULT 1;
DO $$ BEGIN
    ALTER TABLE exceptions ADD CONSTRAINT exceptions_version_positive CHECK (version >= 1);
EXCEPTION WHEN duplicate_object THEN NULL;
END $$;

-- Additive audit archive table preserving any legacy duplicate exception rows before enforcing UNIQUE index.
CREATE TABLE IF NOT EXISTS exceptions_dedup_archive (
    id UUID PRIMARY KEY,
    kept_exception_id UUID NOT NULL,
    job_id UUID,
    account_id UUID NOT NULL,
    reference_id UUID NOT NULL,
    entry_id UUID,
    discrepancy_type VARCHAR(40) NOT NULL,
    expected_amount BIGINT NOT NULL,
    actual_amount BIGINT NOT NULL,
    difference_amount BIGINT NOT NULL,
    currency CHAR(3) NOT NULL,
    status VARCHAR(20) NOT NULL,
    resolution_notes TEXT,
    resolved_by VARCHAR(100),
    version INT NOT NULL DEFAULT 1,
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL,
    archived_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- Deterministic deduplication preserving the most progressed / resolved audit record
-- (RESOLVED > DISMISSED > UNDER_REVIEW > OPEN, non-empty resolved_by/notes, highest version,
-- latest updated_at, earliest created_at, deterministic id) and archiving removed rows.
WITH ranked AS (
    SELECT e.*,
           ROW_NUMBER() OVER (
               PARTITION BY e.reference_id, e.discrepancy_type
               ORDER BY
                   CASE e.status
                       WHEN 'RESOLVED'     THEN 4
                       WHEN 'DISMISSED'    THEN 3
                       WHEN 'UNDER_REVIEW' THEN 2
                       ELSE 1
                   END DESC,
                   (e.resolved_by IS NOT NULL AND e.resolved_by <> '') DESC,
                   (e.resolution_notes IS NOT NULL AND e.resolution_notes <> '') DESC,
                   e.version DESC,
                   e.updated_at DESC,
                   e.created_at ASC,
                   e.id ASC
           ) AS rn,
           FIRST_VALUE(e.id) OVER (
               PARTITION BY e.reference_id, e.discrepancy_type
               ORDER BY
                   CASE e.status
                       WHEN 'RESOLVED'     THEN 4
                       WHEN 'DISMISSED'    THEN 3
                       WHEN 'UNDER_REVIEW' THEN 2
                       ELSE 1
                   END DESC,
                   (e.resolved_by IS NOT NULL AND e.resolved_by <> '') DESC,
                   (e.resolution_notes IS NOT NULL AND e.resolution_notes <> '') DESC,
                   e.version DESC,
                   e.updated_at DESC,
                   e.created_at ASC,
                   e.id ASC
           ) AS kept_id
    FROM exceptions e
),
archived AS (
    INSERT INTO exceptions_dedup_archive (
        id, kept_exception_id, job_id, account_id, reference_id, entry_id,
        discrepancy_type, expected_amount, actual_amount, difference_amount,
        currency, status, resolution_notes, resolved_by, version, created_at, updated_at
    )
    SELECT
        id, kept_id, job_id, account_id, reference_id, entry_id,
        discrepancy_type, expected_amount, actual_amount, difference_amount,
        currency, status, resolution_notes, resolved_by, version, created_at, updated_at
    FROM ranked
    WHERE rn > 1
    ON CONFLICT (id) DO NOTHING
    RETURNING id
)
DELETE FROM exceptions
WHERE id IN (SELECT id FROM ranked WHERE rn > 1);

ALTER TABLE exceptions DROP CONSTRAINT IF EXISTS exceptions_discrepancy_type_check;
ALTER TABLE exceptions ADD CONSTRAINT exceptions_discrepancy_type_check
    CHECK (discrepancy_type IN ('AMOUNT_MISMATCH', 'MISSING_IN_LEDGER', 'MISSING_IN_SETTLEMENT', 'STATUS_CONFLICT', 'DUPLICATE_ENTRY'));

-- Correction proposals: a second human must approve before a case is closed by a correction.
CREATE TABLE IF NOT EXISTS correction_proposals (
    id             UUID         PRIMARY KEY,
    exception_id   UUID         NOT NULL REFERENCES exceptions(id),
    action_type    VARCHAR(40)  NOT NULL CHECK (action_type IN ('LEDGER_ADJUSTMENT', 'LEDGER_REVERSAL', 'SETTLEMENT_FOLLOW_UP')),
    amount         BIGINT       NOT NULL CHECK (amount >= 0),
    currency       CHAR(3)      NOT NULL DEFAULT 'IRR',
    reason         TEXT         NOT NULL,
    status         VARCHAR(20)  NOT NULL DEFAULT 'PENDING' CHECK (status IN ('PENDING', 'APPROVED', 'REJECTED')),
    proposed_by    VARCHAR(100) NOT NULL,
    decided_by     VARCHAR(100),
    decision_notes TEXT,
    created_at     TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    decided_at     TIMESTAMPTZ
);
CREATE UNIQUE INDEX IF NOT EXISTS correction_proposals_one_pending
    ON correction_proposals (exception_id) WHERE status = 'PENDING';
CREATE INDEX IF NOT EXISTS correction_proposals_by_exception
    ON correction_proposals (exception_id, created_at, id);

ALTER TABLE correction_proposals ADD COLUMN IF NOT EXISTS entry_id UUID;

-- Approval evidence for ledger reversals. Issued when a second operator approves a
-- LEDGER_REVERSAL proposal; S2 consumes it exactly once before posting the reversal.
CREATE TABLE IF NOT EXISTS reversal_approvals (
	approval_id      UUID         PRIMARY KEY,
	case_id          UUID         NOT NULL REFERENCES exceptions(id),
	proposal_id      UUID         NOT NULL UNIQUE REFERENCES correction_proposals(id),
	entry_id         UUID         NOT NULL,
	amount           BIGINT       NOT NULL CHECK (amount >= 0),
	currency         CHAR(3)      NOT NULL DEFAULT 'IRR',
	status           VARCHAR(20)  NOT NULL DEFAULT 'APPROVED' CHECK (status IN ('APPROVED', 'CONSUMED', 'REVOKED')),
	approved_by      VARCHAR(100) NOT NULL,
	approved_at      TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
	expires_at       TIMESTAMPTZ  NOT NULL,
	revoked_by       VARCHAR(100),
	revoked_at       TIMESTAMPTZ,
	consume_key      TEXT,
	consume_hash     TEXT,
	consume_response JSONB,
	consumed_at      TIMESTAMPTZ
);
CREATE UNIQUE INDEX IF NOT EXISTS reversal_approvals_consume_key
	ON reversal_approvals (consume_key) WHERE consume_key IS NOT NULL;
-- An S2 entry can be reversed through S6 only once.
CREATE UNIQUE INDEX IF NOT EXISTS reversal_approvals_one_consumed_per_entry
	ON reversal_approvals (entry_id) WHERE status = 'CONSUMED';

-- 4. Indexes & Constraints (Fast account lookups, cursor pagination, and RCN-FR-05 / RCN-NFR-02 dedup)
CREATE INDEX IF NOT EXISTS idx_exceptions_account_id ON exceptions(account_id);
CREATE INDEX IF NOT EXISTS idx_exceptions_status_created ON exceptions(status, created_at DESC);
CREATE UNIQUE INDEX IF NOT EXISTS idx_exceptions_ref_type ON exceptions(reference_id, discrepancy_type);

-- 5. Session 9: Idempotency-Key store (GEN-07)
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

-- 6. Session 9: Transactional Outbox for RabbitMQ domain events
CREATE TABLE IF NOT EXISTS outbox (
    id            BIGSERIAL   PRIMARY KEY,
    event_id      UUID        NOT NULL UNIQUE,
    routing_key   TEXT        NOT NULL,
    payload       JSONB       NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    published_at  TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS outbox_unpublished ON outbox (id) WHERE published_at IS NULL;

-- ============================================================================
-- Seed Data for Team 1 (Account - Consumer) automated verification
-- ============================================================================

-- Known test bank accounts
INSERT INTO bank_accounts (account_id, account_number, iban, created_at)
VALUES 
    ('a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11', 'AC-1001-2026', 'IR120120000000000000000001', NOW() - INTERVAL '30 days'),
    ('b1ffcd00-0d1c-4fe9-cc7e-7cc0ce491b22', 'AC-1002-2026', 'IR120120000000000000000002', NOW() - INTERVAL '30 days')
ON CONFLICT (account_id) DO NOTHING;

-- Initial reconciliation audit run
INSERT INTO reconciliation_jobs (id, business_date, status, total_checked, matched_count, discrepancy_count, started_at, completed_at, error_message)
VALUES 
    ('0192a7e4-6b1d-7c3e-9a41-2f5d8e0b7c11', '2026-10-31', 'COMPLETED', 1422, 1420, 2, NOW() - INTERVAL '2 hours', NOW() - INTERVAL '1 hour', NULL)
ON CONFLICT (id) DO NOTHING;

-- Sample discrepancy exceptions associated with Account a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11
INSERT INTO exceptions (
    id,
    job_id,
    account_id,
    reference_id,
    entry_id,
    discrepancy_type,
    expected_amount,
    actual_amount,
    difference_amount,
    currency,
    status,
    resolution_notes,
    created_at,
    updated_at
)
VALUES 
    (
        'e1111111-1111-1111-1111-111111111111',
        '0192a7e4-6b1d-7c3e-9a41-2f5d8e0b7c11',
        'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11',
        'f1111111-1111-1111-1111-111111111111',
        '0192a7e4-6b1d-7c3e-9a41-2f5d8e0b7c11',
        'AMOUNT_MISMATCH',
        25000000,
        24500000,
        500000,
        'IRR',
        'OPEN',
        'Settlement fee calculation discrepancy between S2 ledger (25,000,000 IRR) and S5 gateway settlement report (24,500,000 IRR)',
        NOW() - INTERVAL '90 minutes',
        NOW() - INTERVAL '90 minutes'
    ),
    (
        'e2222222-2222-2222-2222-222222222222',
        '0192a7e4-6b1d-7c3e-9a41-2f5d8e0b7c11',
        'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11',
        'f2222222-2222-2222-2222-222222222222',
        '0192a7e4-6b1d-7c3e-9a41-2f5d8e0b7c22',
        'MISSING_IN_SETTLEMENT',
        10000000,
        0,
        10000000,
        'IRR',
        'UNDER_REVIEW',
        'Transfer recorded in S2 ledger but missing in external S5 clearing report',
        NOW() - INTERVAL '60 minutes',
        NOW() - INTERVAL '60 minutes'
    )
ON CONFLICT (id) DO NOTHING;
