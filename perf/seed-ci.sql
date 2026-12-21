-- Same as seed.sql; CI differs only in the stub data size (gen_s6_data.py --transfers 10000).
SELECT setseed(0.11);
TRUNCATE reconciliation_jobs, exceptions, exceptions_dedup_archive, correction_proposals,
         reversal_approvals, idempotency_keys, outbox CASCADE;
ANALYZE;
