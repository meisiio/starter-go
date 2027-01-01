# AGENTS.md

## What this repository is
LabBank Reconciliation & Exceptions Service (`S6-RCN`), one of six services in a teaching core-banking system.
- **Owns:** reconciliation runs (`reconciliation_jobs`), financial discrepancy cases (`exceptions`), correction proposals (`correction_proposals`), one-time reversal approvals (`reversal_approvals`), transactional outbox (`outbox`), and idempotency records (`idempotency_keys`).
- **Does not own:** customer accounts/balances (S1-ACC), ledger journal entries (S2-LDG), payment transfers (S3-PAY), risk decisions (S4-RSK), or clearing/settlement reports (S5-STL); never mutate or fabricate their state here.
- **API contract:** `openapi/reconciliation.yaml` (embedded and served at `/docs/openapi.yaml`; TypeScript types generated at `frontend/src/api/schema.d.ts`).

## Commands
- **Build:** `go build ./...` (and `cd stubs && go build ./...`)
- **Tests:** `go test -race ./...` (needs PostgreSQL via `TEST_DATABASE_URL` for DB/integration/concurrency tests; DB-less unit tests run without Docker)
- **Contract tests:** `go test -race -tags openapi -run TestOpenAPI ./...` and `go test -race -run TestContract ./...`
- **Concurrency stress:** `go test -race -run TestConcurrent -count=10 ./...`
- **Lint / vet:** `go vet ./...` and `cd frontend && npm run lint`
- **Frontend:** `cd frontend && npm run lint && npx tsc --noEmit -p tsconfig.app.json && npm test && npm run build`
- **Regenerate frontend API types:** `cd frontend && npm run gen:api`
- **Run locally:** `docker compose up -d --build` (app `:8086`, second instance `:9086`, frontend `:8096`, Jaeger `:16686`) or `go run .`

A change is done only when build, vet/lint, and all relevant tests pass locally.

## Project rules
- Money is an integer number of rials (`int64`), never float (GEN-03).
- Business dates use `Asia/Tehran` (`time/tzdata` embedded in binary) and timestamps are UTC RFC 3339 (GEN-05).
- Errors are `application/problem+json` with a `code` and never leak raw DB or internal URLs (GEN-06).
- Every `POST`/`PATCH` that changes data supports `Idempotency-Key` inside the DB transaction (GEN-07); every outbound call has an explicit timeout and bounded retries on transient errors only.
- Pass incoming `X-Correlation-ID` unchanged and include both `correlation_id` and `trace_id` in structured JSON logs via `logging.LogJSONContext` (GEN-08).
- Never log passwords, tokens, authorization headers, or full national codes (GEN-11).
- Configuration comes only from environment variables; inbound auth fails closed (GEN-12).
- Never auto-close an exception on proposal approval; only close after verified reversal execution or verified `posting_reference`.

## Workflow
- Branch and commit names: `feat/...`, `fix/...`, `docs/...` and conventional commits (`fix(s6): ...`, `feat(s13): ...`).
- One bug or story per pull request, targeting ~400 changed lines or fewer when practical.
- Write the failing test first, in its own commit. Never weaken an assertion to make a test pass.

## Never do
- Add, print, or commit secrets, keys, or tokens; never edit or commit `.env`.
- Edit a database migration in `internal/migrations/sql/` that is already merged; always add the next numbered `.sql` file.
- Disable, skip, or delete tests, linters, or CI steps (`CI` and `security` are required checks on `main`).
- Change `openapi/reconciliation.yaml` without regenerating `frontend/src/api/schema.d.ts` and notifying calling teams (S1, S2).
- Run destructive commands (`docker compose down -v`, `git push --force`, dropping tables).

## Where things are
- `main.go`: process wiring (config, DB migrations, clients, tracing, outbox relay, nightly scheduler, HTTP server)
- `internal/httpapi/`: HTTP routes, middleware, handlers, RFC 9457 problem helpers, and API/security/concurrency tests
- `internal/domain/`: reconciliation matching engine, scope filtering, boundary grace/lookback, and discrepancy rules
- `internal/clients/`: resilient HTTP clients for S2, S3, and S5 with OTel transport and flexible money decoding
- `internal/auth/`: constant-time SHA-256 operator and service-key authentication
- `internal/store/` & `internal/migrations/`: PostgreSQL helpers, cursor encoding, transactional outbox, and versioned SQL migrations (`001`–`007`)
- `internal/scheduler/`, `internal/tracing/`, `internal/logging/`, `internal/metrics/`: nightly Tehran scheduler, OpenTelemetry setup, structured JSON logging, and Prometheus metrics
- `frontend/`: React + Vite operator dashboard (`npm run gen:api` syncs `src/api/schema.d.ts` from `openapi/reconciliation.yaml`)
- `docs/adr/`: architecture decisions; read before changing architecture
