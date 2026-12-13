# گزارش جلسه ۱۰ — S6-RCN (Reconciliation & Exceptions Service)

## ۱. بخش‌های بحرانی

لینک: [docs/concurrency.md](../concurrency.md)

| بخش بحرانی | قاعده | تست | اجرای قرمز | اجرای سبز (چند تکرار) | سازوکار | ADR |
|---|---|---|---|---|---|---|
| ۱. اجرای تکراری تطبیق | `RCN-FR-05` | `TestConcurrentReconciliationRuns_NoDuplicateExceptions` | [CI Red (6657b17)](https://github.com/meisiio/starter-go/actions/runs/49151610863) | [CI Green (abf98fd)](https://github.com/meisiio/starter-go/actions/runs/49156690238) (۱۰ تکرار در CI، ۲۰ تکرار محلی با `-race`) | `UNIQUE (reference_id, discrepancy_type)` + `INSERT ... ON CONFLICT DO NOTHING` + مرتب‌سازی قطعی + `withTxRetry` | [ADR-0002](../adr/ADR-0002-concurrency-control.md) |
| ۲. تغییر هم‌زمان یک پرونده | `RCN-FR-04` | `TestConcurrentResolveException_OnlyOneWins` | [CI Red (6657b17)](https://github.com/meisiio/starter-go/actions/runs/49151610863) | [CI Green (abf98fd)](https://github.com/meisiio/starter-go/actions/runs/49156690238) (۱۰ تکرار در CI، ۲۰ تکرار محلی با `-race`) | `UPDATE` شرطی اتمیک + قفل خوش‌بینانه (`version`) + نگاشت خطا به `409 CONFLICT` | [ADR-0002](../adr/ADR-0002-concurrency-control.md) |

در بخش بحرانی ۱، چون قید `idx_exceptions_ref_type` و `ON CONFLICT DO NOTHING` از جلسه‌ی ۹ در کد موجود بود، در Commit اول PR برای اثبات کارکرد تست، قید یکتا و `ON CONFLICT` موقتاً برداشته و با Check-then-Insert جایگزین شد تا اجرای قرمز (`exceptions count = 46, want exactly 10`) ثبت شود؛ در بخش بحرانی ۲ نیز ابتدا پیاده‌سازی Check-then-Act برای `PATCH /api/v1/exceptions/{id}/resolve` قرار داده شد (`got 2 OK and 8 Conflict`) و سپس در Commit دوم هر دو با سازوکار پایگاه‌داده رفع شدند.

## ۲. دو نمونه از سرویس

سرویس با دو نمونه‌ی `rcn` (پورت `8086`) و `rcn-2` (پورت `9086`) متصل به یک پایگاه‌داده‌ی مشترک `postgres:16-alpine` اجرا شد و هر دو روی `GET /health` و `GET /ready` پاسخ `200` دادند.

دستورهای اجراشده با `scripts/fire.sh` (پورت‌های پیش‌فرض `8086,9086`)، به‌علاوه‌ی تست‌های خودکار دو نمونه در `concurrency_test.go` (`TestConcurrentTwoInstances_*`):
- بخش بحرانی ۱: `bash scripts/fire.sh -n 10 -u /api/v1/reconciliation-runs -d rcn_body.json -k unique`
- بخش بحرانی ۲: `bash scripts/fire.sh -n 10 -X PATCH -u /api/v1/exceptions/0da885c2-db9d-4f50-bce2-20f892eac4cc/resolve -d resolve_body.json -k none`

| بخش بحرانی | تعداد درخواست | پاسخ‌ها (کد HTTP و تعداد) | پرس‌وجوی بررسی Invariant | نتیجه‌ی پرس‌وجو | درست است؟ |
|---|---|---|---|---|---|
| ۱. اجرای تکراری تطبیق (`RCN-FR-05`) | ۱۰ (۵ به `8086`، ۵ به `9086`) | `5 × 201` روی `8086`، `5 × 201` روی `9086` (کل: `10 × 201`) | `SELECT COUNT(*) AS total_exceptions, COUNT(DISTINCT (reference_id, discrepancy_type)) AS unique_pairs FROM exceptions;` و شمارش تکراری‌ها و `outbox` | `total_exceptions = 10`، `unique_pairs = 10`، `duplicate_pairs = 0`، `outbox_events = 10` | بله |
| ۲. تغییر هم‌زمان پرونده (`RCN-FR-04`) | ۱۰ (۵ به `8086`، ۵ به `9086`) | `5 × 409` روی `8086`، `1 × 200` و `4 × 409` روی `9086` (کل: `1 × 200`، `9 × 409`) | `SELECT status, version, resolved_by, resolution_notes FROM exceptions WHERE id = '0da885c2-db9d-4f50-bce2-20f892eac4cc';` | `status = RESOLVED`، `version = 2`، `resolved_by = auditor_1`، `resolution_notes = Two-instance concurrent resolution #1` (دقیقاً مطابق پاسخ `200`) | بله |

## ۳. خطاهایی که دیدید

| چه دیدیم | کد خطای PostgreSQL | علت | اصلاح |
|---|---|---|---|
| ریسک Deadlock هنگام درج هم‌زمان ۱۰ مغایرت با `INSERT ... ON CONFLICT DO NOTHING` | `40P01` (پیشگیری و محافظت) | پیمایش Mapهای Go در `reconcileRecords` ترتیب تصادفی دارد و دو تراکنش هم‌زمان قفل ایندکس یکتا را با ترتیب متفاوت می‌گیرند. | مرتب‌سازی قطعی `outcome.Discrepancies` بر اساس `(ReferenceID, DiscrepancyType)` پیش از تراکنش + افزودن `withTxRetry` (تکرار حداکثر ۳ بار برای `40001`/`40P01`) و `writeDBError` در `db_concurrency.go`. |
| احتمال Race در DDL هنگام استارت هم‌زمان `rcn` و `rcn-2` روی دیتابیس خالی | `23505` / `40P01` در `pg_type` / `ALTER TABLE` | هر دو نمونه هم‌زمان `initDB()` را در شروع اجرا صدا می‌زدند. | پیچیدن `initDB()` در تراکنش با `SELECT pg_advisory_xact_lock(60102026)` تا فقط یک نمونه Migration را اجرا کند و دومی منتظر بماند. |
| خطای `503` در اولین اجرای `docker compose up` برای دو نمونه | — (شبکه Compose) | متغیر `S2_LEDGER_BASE_URL=http://localhost:8082` در `.env` محلی مقدار پیش‌فرض `http://s2-stub:8082` در `docker-compose.yml` را بازنویسی می‌کرد. | استفاده از متغیرهای اختصاصی `COMPOSE_S2/S3/S5_BASE_URL` با پیش‌فرض نام سرویس‌های Compose (`s2-stub`, `s3-stub`, `s5-stub`). |

## ۴. Idempotency-Key هم‌زمان

- **Endpoint:** `POST /api/v1/reconciliation-runs`
- **نام تست:** `TestConcurrentIdempotencyKey_TenRequestsOneEffect` در `concurrency_test.go` (اجراشده در CI با `-count=10 -race` و روی لپ‌تاپ با `-count=20 -race`، به علاوه اجرای دو نمونه با `fire.sh -n 10 -p 8086,9086 -k same`).
- **نتیجه:** ۱۰ درخواست هم‌زمان با یک کلید و یک بدنه: تمامی ۱۰ پاسخ `201` با یک `job.id` یکسان، صفر خطای `500`، و دقیقاً `1` ردیف جدید در جدول `reconciliation_jobs` (در اجرای دو نمونه: `5 × 201` روی `8086`، `5 × 201` روی `9086`، تغییر جدول `reconciliation_jobs`: `before=11, after=12, delta=1`).
- **کدام خط کد جلوی اثر دوم را می‌گیرد:** تابع `claimIdempotencyTx` در `reconciliation.go` (خطوط ۱۳۱ تا ۱۴۶) که درون همان تراکنش کسب‌وکار، ابتدا `INSERT INTO idempotency_keys (key, operation, request_hash) VALUES ($1, $2, $3) ON CONFLICT (key, operation) DO NOTHING` را اجرا می‌کند و کلید اصلی `(key, operation)` داور هم‌زمانی است.

## ۵. فرانت‌اند

| آزمون | فرم | چه دیدید | چند اثر در پایگاه‌داده |
|---|---|---|---|
| دوبار کلیک سریع | فرم اجرای تطبیق (`POST /api/v1/reconciliation-runs`) و فرم ثبت راه‌حل پرونده (`PATCH /api/v1/exceptions/{id}/resolve`) | کلید `Idempotency-Key` هنگام بازشدن فرم ساخته می‌شود و دکمه‌ی ثبت تا رسیدن پاسخ غیرفعال (`disabled`) است؛ کلیک دوم هیچ درخواست اضافی نمی‌فرستد (تأییدشده در تست کامپوننت `App.test.tsx`). | دقیقاً ۱ اثر در پایگاه‌داده |
| دو تب مرورگر | فرم تغییر وضعیت یک پرونده (`PATCH /api/v1/exceptions/{id}/resolve`) با دو راه‌حل متفاوت روی یک پرونده‌ی `OPEN` (`v1`) | هر دو تب `version: 1` را ارسال می‌کنند؛ تب اول پاسخ `200` گرفته و پرونده به `RESOLVED (v2)` تبدیل می‌شود؛ تب دوم پاسخ `409 CONFLICT` می‌گیرد، لیست پرونده‌ها خودکار Reload شده و راه‌حل واقعی تب اول را نمایش می‌دهد (تأییدشده در تست کامپوننت و اجرای دو نمونه). | دقیقاً ۱ تغییر وضعیت (`version = 2`) |
| پیام ۴۰۹ | فرم تغییر وضعیت پرونده (`ProblemAlert`) | متن پیام: `Exception <id> was already updated by auditor_1 (current status: RESOLVED, version: 2). Reload to view the latest state.` (همراه با `Code: CONFLICT` و `Correlation ID`) | — |
