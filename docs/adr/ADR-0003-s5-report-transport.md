# ADR-0003: Standardize S5 Daily Settlement Report Consumption on REST

- **Status:** Accepted
- **Date:** 2026-12-27
- **Deciders:** S6-RCN Engineering Team (to align with S5-STL)

## Context

S5-STL produces daily settlement reports in two ways:
1. A REST endpoint: `GET /api/v1/settlement-reports?date=YYYY-MM-DD`
2. A Kafka topic: `lab.s5.s6.report.daily.v1`

S6-RCN already uses RabbitMQ (`labbank.events`) for publishing its own domain events (`ExceptionOpened`, `CorrectionApproved`) and pulls reconciliation inputs on demand via REST from S2-LDG, S3-PAY, and S5-STL. Adding a Kafka consumer dependency to S6-RCN solely for daily reports would introduce duplicate transport, a second message broker dependency, and extra failure modes without improving reconciliation correctness (on-demand backfills, retries, and `PARTIAL` runs all require pull semantics).

## Decision

S6-RCN standardizes on the S5-STL REST endpoint `GET /api/v1/settlement-reports?date=YYYY-MM-DD` as the single source of truth for settlement reports.

- S6-RCN's `internal/clients/s5_client.go` parses both S5-STL's actual JSON payload (camelCase `transactionId`, flat integer `amount`, `settlementType`, `summary`) and the OpenAPI snake_case shape (nested `Money`).
- S6-RCN does **not** add a Kafka dependency.
- Scheduled nightly runs (`internal/scheduler`) pull the previous `Asia/Tehran` calendar day automatically via the same REST path.

## Consequences

- **Positive:** Single code path for manual, backfill, and nightly reconciliation; zero extra broker dependency in S6-RCN; clean `PARTIAL` degradation when S5 is down.
- **Follow-up with S5-STL:** Confirm S5-STL retains `GET /api/v1/settlement-reports?date=YYYY-MM-DD` (or paginated `/transactions`) and agree on whether `S6_TO_S5_SERVICE_TOKEN` should be enforced.
