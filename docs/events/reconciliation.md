# Events published by reconciliation (S6)

> Copy this file to `labbank-contracts/events/reconciliation.md` when opening your PR to `labbank-contracts`.

## ExceptionOpened

| Item | Value |
|---|---|
| Routing key | `reconciliation.ExceptionOpened` |
| Published when | A reconciliation run commits a newly discovered financial discrepancy into the `exceptions` table (written atomically to the `outbox` table in the same PostgreSQL transaction; re-running the same time window does not emit duplicate events per RCN-NFR-02). |
| aggregate_id | `exception_id` (UUID of the opened discrepancy exception) |
| event_version | `1` |
| Known consumers | Back-office audit / alerting consumers; S1 account review workflows (optional) |

### data fields

| Field | Type | Required | Meaning |
|---|---|---|---|
| `exception_id` | string (UUID) | yes | Unique identifier of the opened discrepancy exception in S6 |
| `job_id` | string (UUID) | yes | Identifier of the reconciliation run that discovered the discrepancy |
| `account_id` | string (UUID) | yes | Bank account UUID associated with the discrepancy |
| `reference_id` | string (UUID) | yes | Transfer / transaction reference UUID being reconciled |
| `discrepancy_type` | string enum | yes | One of `AMOUNT_MISMATCH`, `MISSING_IN_LEDGER`, `MISSING_IN_SETTLEMENT`, `STATUS_CONFLICT` |
| `expected_amount` | Money (`{amount: int64, currency: string}`) | yes | Expected monetary amount in smallest currency unit (IRR, GEN-03) |
| `actual_amount` | Money (`{amount: int64, currency: string}`) | yes | Actual observed monetary amount in smallest currency unit (IRR, GEN-03) |
| `difference_amount` | Money (`{amount: int64, currency: string}`) | yes | Signed difference (`expected_amount - actual_amount`) in IRR |
| `status` | string | yes | Initial status of the exception (`OPEN`) |
| `description` | string | yes | Human-readable summary of the mismatch between sources |

### Example

```json
{
  "event_id": "9d0fc696-007e-48e6-a70b-12fc07c135ae",
  "event_type": "ExceptionOpened",
  "event_version": 1,
  "occurred_at": "2026-12-06T21:00:36.951618177Z",
  "producer": "reconciliation",
  "correlation_id": "s09-scenario2-rmq-down",
  "aggregate_id": "54c97b66-7c14-4794-8ed5-3978840cbf26",
  "data": {
    "exception_id": "54c97b66-7c14-4794-8ed5-3978840cbf26",
    "job_id": "ba94b915-dd73-43f6-a56f-e284483b3126",
    "account_id": "a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11",
    "reference_id": "22222222-2222-4222-8222-222222222222",
    "discrepancy_type": "AMOUNT_MISMATCH",
    "expected_amount": { "amount": 25000000, "currency": "IRR" },
    "actual_amount": { "amount": 24500000, "currency": "IRR" },
    "difference_amount": { "amount": 500000, "currency": "IRR" },
    "status": "OPEN",
    "description": "Amount mismatch for 22222222-2222-4222-8222-222222222222: S2 ledger=25000000 IRR vs S5 settlement=24500000 IRR"
  }
}
```

---

## `reconciliation.CorrectionApproved` (v1)

Published through the same transactional outbox and `labbank.events` topic exchange, in the same
transaction that marks a correction proposal `APPROVED`. For `LEDGER_ADJUSTMENT` and
`SETTLEMENT_FOLLOW_UP` the exception becomes `RESOLVED` in the same transaction. For `LEDGER_REVERSAL`
it stays `UNDER_REVIEW` until S2 has consumed the approval (see the README, "Reversal approvals").

S6 does not move money. This event tells the owner of the data (normally S2-LDG) that a second
operator approved the correction; posting the reversal or adjustment is up to the consumer.

Envelope: same as `ExceptionOpened`, with `event_type = "CorrectionApproved"` and
`aggregate_id = exception_id`. `data`:

| Field | Type | Description |
| --- | --- | --- |
| `proposal_id` | UUID | Approved proposal |
| `exception_id` | UUID | Resolved exception |
| `account_id` | UUID | Affected account |
| `reference_id` | UUID | Reference of the reconciled transfer |
| `action_type` | string | `LEDGER_ADJUSTMENT`, `LEDGER_REVERSAL` or `SETTLEMENT_FOLLOW_UP` |
| `amount` | Money | `{"amount": 500000, "currency": "IRR"}` |
| `reason` | string | Reason given by the proposer |
| `proposed_by` | string | Operator who proposed it |
| `approved_by` | string | Operator who approved it |
| `approval_id` | UUID | Only for `LEDGER_REVERSAL`: the approval S2 has to consume |
| `entry_id` | UUID | Only for `LEDGER_REVERSAL`: the ledger entry to reverse |
