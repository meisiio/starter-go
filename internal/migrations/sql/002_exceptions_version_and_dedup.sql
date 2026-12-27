-- Migration 002: Ensure versioned optimistic locking columns, archive table, and one-time dedup

ALTER TABLE reconciliation_jobs ADD COLUMN IF NOT EXISTS total_amount BIGINT NOT NULL DEFAULT 0;
ALTER TABLE reconciliation_jobs ADD COLUMN IF NOT EXISTS from_time TIMESTAMPTZ;
ALTER TABLE reconciliation_jobs ADD COLUMN IF NOT EXISTS to_time TIMESTAMPTZ;
ALTER TABLE reconciliation_jobs DROP CONSTRAINT IF EXISTS reconciliation_jobs_status_check;
ALTER TABLE reconciliation_jobs ADD CONSTRAINT reconciliation_jobs_status_check
    CHECK (status IN ('PENDING', 'IN_PROGRESS', 'RUNNING', 'COMPLETED', 'PARTIAL', 'FAILED'));

ALTER TABLE exceptions ADD COLUMN IF NOT EXISTS resolved_by VARCHAR(100);
ALTER TABLE exceptions ADD COLUMN IF NOT EXISTS version INT NOT NULL DEFAULT 1;
DO $$ BEGIN
    ALTER TABLE exceptions ADD CONSTRAINT exceptions_version_positive CHECK (version >= 1);
EXCEPTION WHEN duplicate_object THEN NULL;
END $$;

CREATE TABLE IF NOT EXISTS exceptions_dedup_archive (
    id UUID PRIMARY KEY,
    kept_exception_id UUID NOT NULL,
    job_id UUID,
    account_id UUID,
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

-- One-time deterministic deduplication preserving the most progressed / resolved record.
-- Because migrations are versioned, this runs at most ONCE per database.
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
