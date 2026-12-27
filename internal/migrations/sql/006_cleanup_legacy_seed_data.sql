-- 006_cleanup_legacy_seed_data.sql
-- Removes unreferenced legacy demo seed records that older startup code inserted
-- into upgraded databases (staging cleanup without touching real data).

DELETE FROM exceptions e
WHERE e.id IN (
    'e1111111-1111-1111-1111-111111111111'::uuid,
    'e2222222-2222-2222-2222-222222222222'::uuid
)
AND NOT EXISTS (
    SELECT 1 FROM correction_proposals cp WHERE cp.exception_id = e.id
)
AND NOT EXISTS (
    SELECT 1 FROM reversal_approvals ra WHERE ra.case_id = e.id
);

DELETE FROM reconciliation_jobs j
WHERE j.id = '0192a7e4-6b1d-7c3e-9a41-2f5d8e0b7c11'::uuid
AND NOT EXISTS (
    SELECT 1 FROM exceptions e WHERE e.job_id = j.id
);

DO $$
BEGIN
    IF to_regclass('bank_accounts') IS NOT NULL THEN
        DELETE FROM bank_accounts b
        WHERE b.account_id IN (
            'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11'::uuid,
            'b1ffcd00-0d1c-4fe9-cc7e-7cc0ce491b22'::uuid
        )
        AND NOT EXISTS (
            SELECT 1 FROM exceptions e WHERE e.account_id = b.account_id
        );
    END IF;
END $$;
