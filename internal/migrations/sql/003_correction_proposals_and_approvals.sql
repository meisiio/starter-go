-- Migration 003: Reversal approval evidence table (CSTAR-31)

ALTER TABLE correction_proposals ADD COLUMN IF NOT EXISTS entry_id UUID;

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
CREATE UNIQUE INDEX IF NOT EXISTS reversal_approvals_one_consumed_per_entry
    ON reversal_approvals (entry_id) WHERE status = 'CONSUMED';
