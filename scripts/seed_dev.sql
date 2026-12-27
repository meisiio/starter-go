-- Manual development seed data ONLY (never executed automatically on startup or in staging/production).
-- Run explicitly with: psql "$DATABASE_URL" -f scripts/seed_dev.sql

INSERT INTO bank_accounts (account_id, account_number, iban, created_at)
VALUES
    ('a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11', 'AC-1001-2026', 'IR120120000000000000000001', NOW() - INTERVAL '30 days'),
    ('b1ffcd00-0d1c-4fe9-cc7e-7cc0ce491b22', 'AC-1002-2026', 'IR120120000000000000000002', NOW() - INTERVAL '30 days')
ON CONFLICT (account_id) DO NOTHING;

INSERT INTO reconciliation_jobs (id, business_date, status, scope, total_checked, matched_count, discrepancy_count, started_at, completed_at, error_message)
VALUES
    ('0192a7e4-6b1d-7c3e-9a41-2f5d8e0b7c11', '2026-10-31', 'COMPLETED', 'ALL', 1422, 1420, 2, NOW() - INTERVAL '2 hours', NOW() - INTERVAL '1 hour', NULL)
ON CONFLICT (id) DO NOTHING;

INSERT INTO exceptions (
    id, job_id, account_id, reference_id, entry_id, discrepancy_type,
    expected_amount, actual_amount, difference_amount, currency, status, resolution_notes, version, created_at, updated_at
)
VALUES
    (
        'e1111111-1111-1111-1111-111111111111',
        '0192a7e4-6b1d-7c3e-9a41-2f5d8e0b7c11',
        'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11',
        'f1111111-1111-1111-1111-111111111111',
        '0192a7e4-6b1d-7c3e-9a41-2f5d8e0b7c11',
        'AMOUNT_MISMATCH',
        25000000, 24500000, 500000, 'IRR', 'OPEN',
        'Settlement fee calculation discrepancy between S2 ledger (25,000,000 IRR) and S5 gateway settlement report (24,500,000 IRR)',
        1, NOW() - INTERVAL '90 minutes', NOW() - INTERVAL '90 minutes'
    ),
    (
        'e2222222-2222-2222-2222-222222222222',
        '0192a7e4-6b1d-7c3e-9a41-2f5d8e0b7c11',
        'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11',
        'f2222222-2222-2222-2222-222222222222',
        '0192a7e4-6b1d-7c3e-9a41-2f5d8e0b7c22',
        'MISSING_IN_SETTLEMENT',
        10000000, 0, 10000000, 'IRR', 'UNDER_REVIEW',
        'Transfer recorded in S2 ledger but missing in external S5 clearing report',
        1, NOW() - INTERVAL '60 minutes', NOW() - INTERVAL '60 minutes'
    )
ON CONFLICT (id) DO NOTHING;
