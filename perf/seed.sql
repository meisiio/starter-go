-- Session 11, S6-RCN. S6 owns no source data: the 100,000 transfers live in the stub
-- (stub/gen_s6_data.py, fixed random seed). Before EVERY run the case and run tables are emptied,
-- otherwise ON CONFLICT DO NOTHING would skip all inserts and the run would look faster.
-- Start the service once first: it creates the tables.
SELECT setseed(0.11);
TRUNCATE reconciliation_jobs, exceptions, exceptions_dedup_archive, correction_proposals,
         reversal_approvals, idempotency_keys, outbox CASCADE;
ANALYZE;
