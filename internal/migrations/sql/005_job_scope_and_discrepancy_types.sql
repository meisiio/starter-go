-- Migration 005: Reconciliation job scope column and extended discrepancy types

ALTER TABLE reconciliation_jobs ADD COLUMN IF NOT EXISTS scope VARCHAR(20) NOT NULL DEFAULT 'ALL';

ALTER TABLE exceptions DROP CONSTRAINT IF EXISTS exceptions_discrepancy_type_check;
ALTER TABLE exceptions ADD CONSTRAINT exceptions_discrepancy_type_check
    CHECK (discrepancy_type IN (
        'AMOUNT_MISMATCH',
        'MISSING_IN_LEDGER',
        'MISSING_IN_SETTLEMENT',
        'MISSING_IN_PAYMENT',
        'STATUS_CONFLICT',
        'DUPLICATE_ENTRY',
        'STALE_TRANSFER'
    ));
