# LabBank S6-RCN: Reconciliation & Exceptions Service

Service 6 of the LabBank project. It compares the records of the ledger (S2), payment
orchestration (S3) and settlement gateway (S5), opens a case for every discrepancy and manages
the case until a human closes it. It is not on the real-time transfer path.

## Run

Everything (PostgreSQL, RabbitMQ, S2/S3/S5 stubs and two S6 instances):

```bash
docker compose up --build
```

Or only the service, against the compose database:

```bash
docker compose up -d postgres s2-stub s3-stub s5-stub
DB_USER=admin DB_PASSWORD=password DB_NAME=labbank_reconciliation go run .
```

- API: `http://localhost:8086` (second instance: `http://localhost:9086`)
- Swagger UI: `http://localhost:8086/swagger/`
- Contract: [`openapi/reconciliation.yaml`](openapi/reconciliation.yaml)
- Configuration: environment variables, see [`.env.example`](.env.example)

## What it detects

| Type | Condition |
| --- | --- |
| `AMOUNT_MISMATCH` | Ledger amount differs from the S5 settlement amount or the S3 transfer amount |
| `MISSING_IN_SETTLEMENT` (`MISSING_IN_GATEWAY` in the API) | External transfer posted in the ledger but absent from the S5 report |
| `MISSING_IN_LEDGER` | Completed in S3 or settled in S5, but not posted in the ledger |
| `STATUS_CONFLICT` (`STATUS_MISMATCH` in the API) | Posted in the ledger, but failed in S3 or rejected/returned in S5 |
| `DUPLICATE_ENTRY` | The same reference posted more than once with the same entry type |

Settlement reports are requested for every `Asia/Tehran` calendar day the window touches (max 31).
If a source is unavailable the run is stored as `PARTIAL`.

## API

| Method and path | Purpose |
| --- | --- |
| `POST /api/v1/reconciliation-runs` | Run reconciliation for `from_time`..`to_time` |
| `GET /api/v1/reconciliation-runs` | List runs (`limit`, `cursor`) |
| `GET /api/v1/reconciliation-runs/{id}` | One run |
| `GET /api/v1/exceptions` | List cases (`status`, `limit`, `cursor`) |
| `GET /api/v1/exceptions/{id}` | One case |
| `POST /api/v1/exceptions/{id}/review` | `OPEN` -> `UNDER_REVIEW` |
| `PATCH /api/v1/exceptions/{id}/resolve` | Resolve or dismiss directly (blocked while a proposal is pending) |
| `POST /api/v1/exceptions/{id}/correction-proposals` | Propose a correction |
| `GET /api/v1/exceptions/{id}/correction-proposals` | Proposal history (`limit`, `cursor`) |
| `GET /api/v1/correction-proposals/{id}` | One proposal |
| `POST /api/v1/correction-proposals/{id}/approve` | Approve (must be a different operator), resolves the case |
| `POST /api/v1/correction-proposals/{id}/reject` | Reject, the case stays `UNDER_REVIEW` |
| `GET /api/v1/approvals/{id}` | Read a reversal approval (S2, service token) |
| `POST /api/v1/approvals/{id}/consume` | Consume it exactly once (S2, service token, `Idempotency-Key`) |
| `POST /api/v1/approvals/{id}/revoke` | Revoke an unconsumed approval |
| `POST /api/v1/approvals/{id}/execute` | Ask S2 to post the reversal (`Idempotency-Key`) |
| `GET /api/v1/accounts/{id}/exceptions` | Cases of one account (consumed by S1) |
| `GET /api/v1/ledger/trial-balance` | Trial balance check against S2 |
| `GET /health`, `GET /ready` | Liveness, readiness |

Errors are RFC 9457 `application/problem+json`. Mutating case endpoints accept `Idempotency-Key`.

## Case lifecycle

```
OPEN ---review / propose---> UNDER_REVIEW ---approve (2nd operator)---> RESOLVED
  |                            |  ^     |
  |                            |  +-----+ reject proposal
  +---------- resolve / dismiss ---------> RESOLVED | DISMISSED
```

An approved correction is published as `reconciliation.CorrectionApproved`
(see [`docs/events/reconciliation.md`](docs/events/reconciliation.md)). S6 never posts to the ledger itself.

## Reversal approvals (CSTAR-31)

S6 owns the human approval for reversing a ledger entry. S2 must not post a reversal without it.

1. An operator proposes `LEDGER_REVERSAL` for an entry; a second operator approves.
   S6 first reads the entry from S2: the amount must equal the **sum of its DEBIT lines** (full
   reversal only). If it differs, the entry is missing or S2 is unreachable, no approval is issued.
2. The approval (`approval_id`, valid `APPROVAL_TTL_MINUTES`, default 30) is bound to one `case_id`,
   `entry_id`, amount and currency. The case stays `UNDER_REVIEW`.
3. `POST /approvals/{id}/execute` asks S2 to reverse, sending the `Idempotency-Key`, `reason`, `case_id`,
   `approval_id`, `entry_id` and a nested `amount` `{amount, currency}` (full debit total). The `reason` is the proposer's reason; the approver's notes stay in S6.
4. S2 calls `POST /approvals/{id}/consume` inside its transaction, right before commit, with the
   **same `Idempotency-Key`** and flat body `{case_id, entry_id, amount, currency}`. The answer
   contains `approved_by` and `approved_at` for S2's audit.

| Situation | Result |
| --- | --- |
| Unknown approval / bad token | `404` / `401` |
| case, entry, amount or currency differ | `403 FORBIDDEN` |
| Revoked, expired, or consumed by another key | `409` |
| Same key, other body | `409 IDEMPOTENCY_KEY_REUSED` |
| Same key, same body (also if the first answer was lost) | `200`, the first answer again |
| S6 unreachable or timeout | S2 treats the result as unknown, does not commit and repeats with the same key |

A successful consume is never undone and there is no `release` in this version. If S2 consumed but
never committed and cannot retry, the approval stays `CONSUMED` and needs manual follow-up.
An S2 entry can be consumed through S6 only once. Service authentication is a static Bearer token
(`APPROVALS_CONSUME_TOKEN` for S2 to S6, `S2_REVERSE_TOKEN` for S6 to S2); an empty token rejects all calls.

## Test

Requires Go 1.26. Database tests run when `TEST_DATABASE_URL` is set and are skipped otherwise.

```bash
export TEST_DATABASE_URL='postgres://admin:password@localhost:5432/labbank_reconciliation?sslmode=disable'
go test -race ./...
go test -tags openapi -run OpenAPI -v .   # responses vs. the OpenAPI contract
```

## Authentication (session 12)

Every `/api/v1` endpoint needs `Authorization: Bearer <token>`. Create operator tokens with
`bash scripts/new_operator_token.sh <name>` and put the printed hash lines in `RCN_OPERATORS`.
S2 and S1 each have their own service key; the variable names are listed in `.env.example`.
The dashboard is served with security headers on http://localhost:8096.
See `docs/threat-model.md` and `docs/security.md`.
