-- Migration 004: Nullable account_id (no placeholder UUID) and reopenable exceptions

ALTER TABLE exceptions ALTER COLUMN account_id DROP NOT NULL;
ALTER TABLE exceptions_dedup_archive ALTER COLUMN account_id DROP NOT NULL;

DROP INDEX IF EXISTS idx_exceptions_ref_type;
CREATE UNIQUE INDEX IF NOT EXISTS idx_exceptions_active_ref_type
    ON exceptions (reference_id, discrepancy_type)
    WHERE status IN ('OPEN', 'UNDER_REVIEW');
