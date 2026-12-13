# بخش‌های بحرانی — S6-RCN (Reconciliation & Exceptions Service)

## بخش بحرانی ۱: اجرای تکراری تطبیق بدون ایجاد پرونده‌ی تکراری

**قاعده‌ی سند پروژه:** `RCN-FR-05` — «اجرای مجدد تطبیق برای همان بازه بدون ایجاد پرونده‌ی تکراری.» (و `RCN-NFR-02`: ثبت یکتای پرونده‌ها و رخداد `ExceptionOpened`.)

**منبع مشترک:** جدول `exceptions` (ردیف‌های با زوج `(reference_id, discrepancy_type)`) و جدول `outbox` (رخداد `reconciliation.ExceptionOpened`).

**Invariant به زبان پایگاه‌داده:** در هر لحظه برای هر زوج `(reference_id, discrepancy_type)` حداکثر یک ردیف در جدول `exceptions` وجود دارد:
`SELECT COUNT(*) FROM (SELECT reference_id, discrepancy_type FROM exceptions GROUP BY reference_id, discrepancy_type HAVING COUNT(*) > 1) d` همواره برابر `0` است؛ و در سناریوی ۱۰ مغایرت، `SELECT COUNT(*) FROM exceptions` دقیقاً `10` و تعداد رخدادهای `reconciliation.ExceptionOpened` در `outbox` دقیقاً `10` است.

**سناریوی Race:** دو درخواست تطبیق هم‌زمان (A و B، هر کدام با `Idempotency-Key` متفاوت) برای بازه‌ی یکسان در نبود قید `UNIQUE` و با الگوی Check-then-Insert:

| زمان | درخواست A | درخواست B |
|---|---|---|
| t1 | مغایرت‌های S2/S3/S5 را می‌خواند و `SELECT EXISTS(...)` برای `(ref1, AMOUNT_MISMATCH)` اجرا می‌کند ← `false` | |
| t2 | | مغایرت‌های همان بازه را می‌خواند و `SELECT EXISTS(...)` برای `(ref1, AMOUNT_MISMATCH)` اجرا می‌کند ← `false` (چون A هنوز Commit نکرده) |
| t3 | ردیف جدید `(excA, ref1, AMOUNT_MISMATCH)` را در `exceptions` و رخداد `ExceptionOpened` را در `outbox` درج و Commit می‌کند | |
| t4 | | ردیف تکراری `(excB, ref1, AMOUNT_MISMATCH)` را در `exceptions` و رخداد دوم را در `outbox` درج و Commit می‌کند ← **نقض RCN-FR-05** (در اجرای قرمز ۴۶ ردیف به‌جای ۱۰ ثبت شد) |

**تست:** `TestConcurrentReconciliationRuns_NoDuplicateExceptions` در `concurrency_test.go`؛ ۵ درخواست هم‌زمان روی بازه‌ی دارای ۱۰ مغایرت از Stubهای S2/S3/S5؛ ۱۰ تکرار در CI (`-count=10 -race`) و ۲۰ تکرار روی لپ‌تاپ (`-count=20 -race`)؛ نتیجه‌ی مورد انتظار: ۵ پاسخ `201`، دقیقاً ۱۰ ردیف در `exceptions`، صفر زوج تکراری و ۱۰ رخداد در `outbox`.

**اجرای قرمز پیش از رفع:** https://github.com/meisiio/starter-go/actions/runs/49151610863 (با الگوی Check-then-Insert بدون قید یکتا: `exceptions count = 46, want exactly 10`).

**سازوکار رفع:** قید `UNIQUE` روی `(reference_id, discrepancy_type)` به‌همراه `INSERT INTO exceptions (...) ON CONFLICT (reference_id, discrepancy_type) DO NOTHING RETURNING id::text`، مرتب‌سازی قطعی آرایه‌ی `outcome.Discrepancies` پیش از تراکنش با `sort.Slice` (جهت جلوگیری از Deadlock در درج موازی چند ردیف) و تکرار محدود تراکنش (`withTxRetry`, حداکثر ۳ بار برای `40001`/`40P01`) در `reconciliation.go` (`TriggerJobHandler`) و `db_concurrency.go`.

**قید پایگاه‌داده (خط آخر دفاع):** `CREATE UNIQUE INDEX IF NOT EXISTS idx_exceptions_ref_type ON exceptions(reference_id, discrepancy_type)` در `scripts/schema_and_seed.sql` و `initDB()` در `main.go`؛ پیش از ایجاد ایندکس یکتا، پاک‌سازی قطعی با `ROW_NUMBER()` اولویت‌دار (`RESOLVED > DISMISSED > UNDER_REVIEW > OPEN`، داشتن `resolved_by`/`resolution_notes`، بالاترین `version` و تازه‌ترین `updated_at`) انجام می‌شود و ردیف‌های تکراری حذف‌شده جهت حفظ کامل تاریخچه‌ی ممیزی در جدول افزودنی `exceptions_dedup_archive` بایگانی می‌گردند (`TestMigrationDeduplicationPreservesResolvedHistory`).

**رفتار در Conflict:** در درج مغایرت، تداخل با `ON CONFLICT DO NOTHING` به شکل Idempotent نادیده گرفته می‌شود (و رخداد Outbox تکراری ثبت نمی‌شود). در صورت رخداد خطای `40001` یا `40P01` کل تراکنش حداکثر ۳ بار با مکث تصادفی کوتاه تکرار می‌شود و در صورت تداوم یا وقوع `23505`/`55P03` پاسخ `409 CONFLICT` (قالب RFC 9457 Problem Details، هرگز `500`) برگردانده می‌شود.

**ترتیب قفل‌ها:** پیش از شروع تراکنش، همه‌ی مغایرت‌ها به‌صورت صعودی بر اساس `(ReferenceID, DiscrepancyType)` مرتب می‌شوند تا تمام تراکنش‌های هم‌زمان قفل‌های ایندکس یکتا را با ترتیب ثابت بگیرند و Deadlock رخ ندهد.

**تماس بیرونی داخل تراکنش:** ندارد. تمامی فراخوانی‌های HTTP به S2، S3 و S5 پیش از `s.db.BeginTx` انجام می‌شوند و ارسال به RabbitMQ از طریق جدول `outbox` پس از Commit انجام می‌گیرد.

**اجرای سبز پس از رفع:** https://github.com/meisiio/starter-go/actions/runs/49156690238 (۱۰ تکرار در CI با `-count=10 -race`، به علاوه ۲۰ تکرار محلی با `-count=20 -race`: `ok example.com/softwarelab/starter 5.647s`).

**نتیجه با دو نمونه از سرویس:** هم در تست خودکار یکپارچگی دو نمونه (`TestConcurrentTwoInstances_ReconciliationRuns_NoDuplicateExceptions` با دو `Server` و دو Connection Pool مستقل) و هم با اجرای واقعی روی Compose (`scripts/fire.sh -n 10 -u /api/v1/reconciliation-runs -d rcn_body.json -k unique` روی پورت‌های پیش‌فرض `8086,9086`): ۱۰ پاسخ `201` (۵ روی `8086` و ۵ روی `9086`)؛ نتیجه‌ی پایگاه‌داده: `total_exceptions = 10`، `unique_pairs = 10`، `duplicate_pairs = 0`، `outbox_events = 10`.

---

## بخش بحرانی ۲: تغییر وضعیت و ثبت راه‌حل هم‌زمان روی یک پرونده‌ی مغایرت

**قاعده‌ی سند پروژه:** `RCN-FR-04` — «فهرست، مشاهده و تغییر وضعیت پرونده‌ها و ثبت راه‌حل.» (هر پرونده‌ی `OPEN`/`UNDER_REVIEW` حداکثر یک‌بار بدون گم‌شدن تغییر (Lost Update) به وضعیت نهایی `RESOLVED`/`DISMISSED` منتقل می‌شود.)

**منبع مشترک:** یک ردیف خاص در جدول `exceptions` با کلید `id`.

**Invariant به زبان پایگاه‌داده:** روی یک پرونده‌ی `OPEN` با `version = 1`، تحت ۱۰ درخواست هم‌زمان `PATCH /api/v1/exceptions/{id}/resolve` با راه‌حل‌های متفاوت، دقیقاً یک درخواست موفق (`200`) و ۹ درخواست `409 CONFLICT` می‌گیرند؛ در پایان `SELECT status, version, resolved_by, resolution_notes FROM exceptions WHERE id = X` دارای `status = 'RESOLVED'`، `version = 2` و دقیقاً همان `resolution_notes` و `resolved_by` مربوط به تنها درخواست موفق است.

**سناریوی Race:** دو اپراتور (A و B) پرونده‌ی `OPEN` را می‌بینند و هم‌زمان راه‌حل‌های متفاوت ثبت می‌کنند (در کد اولیه‌ی Check-then-Act):

| زمان | درخواست A (`auditor_01`) | درخواست B (`auditor_02`) |
|---|---|---|
| t1 | `SELECT status FROM exceptions WHERE id = X` ← `'OPEN'` | |
| t2 | | `SELECT status FROM exceptions WHERE id = X` ← `'OPEN'` |
| t3 | `UPDATE exceptions SET status='RESOLVED', resolution_notes='راه‌حل A' WHERE id = X` ← پاسخ `200` | |
| t4 | | `UPDATE exceptions SET status='RESOLVED', resolution_notes='راه‌حل B' WHERE id = X` ← پاسخ `200` و **بازنویسی بی‌صدای راه‌حل A (Lost Update)** |

**تست:** `TestConcurrentResolveException_OnlyOneWins` در `concurrency_test.go`؛ ۱۰ درخواست هم‌زمان `PATCH /api/v1/exceptions/{id}/resolve` با `version = 1` و ۱۰ متن راه‌حل متفاوت؛ ۱۰ تکرار در CI (`-count=10 -race`) و ۲۰ تکرار روی لپ‌تاپ (`-count=20 -race`)؛ نتیجه‌ی مورد انتظار: دقیقاً ۱ × `200`، ۹ × `409 CONFLICT`، و تطابق دقیق مقدار پایگاه‌داده با برنده‌ی `200`.

**اجرای قرمز پیش از رفع:** https://github.com/meisiio/starter-go/actions/runs/49151610863 (در کد Check-then-Act چند درخواست هم‌زمان `200` گرفتند و راه‌حل یکدیگر را بازنویسی کردند: `want exactly 1 OK and 9 Conflict, got 2 OK and 8 Conflict`).

**سازوکار رفع:** `UPDATE` شرطی اتمیک همراه با قفل خوش‌بینانه (`version`) در یک دستور SQL در `exceptions.go` (`ResolveExceptionHandler`):
`UPDATE exceptions SET status = $2, resolution_notes = $3, resolved_by = $4, version = version + 1, updated_at = NOW() WHERE id = $1 AND status IN ('OPEN', 'UNDER_REVIEW') AND version = $5 RETURNING ...`
(و در نبود فیلد اختیاری `version`، شرط `AND status IN ('OPEN', 'UNDER_REVIEW')`). در صورت `sql.ErrNoRows` وجود ردیف بررسی می‌شود: نبودن ردیف ← `404 NOT_FOUND`، وجود ردیف با وضعیت یا نسخه‌ی دیگر ← `409 CONFLICT` همراه با وضعیت و نسخه‌ی فعلی در `detail`.

**قید پایگاه‌داده (خط آخر دفاع):** ستون افزودنی `version INT NOT NULL DEFAULT 1 CHECK (version >= 1)` و ستون `resolved_by VARCHAR(100)` به جدول `exceptions` اضافه شد (سازگار با نسخه‌ی قبلی `v0.9.0` برای Rollback امن) و قید `CHECK (status IN ('OPEN', 'UNDER_REVIEW', 'RESOLVED', 'DISMISSED'))` صحت مقادیر وضعیت را تضمین می‌کند.

**رفتار در Conflict:** وقتی `UPDATE` صفر ردیف برگرداند، پاسخ `409 CONFLICT` در قالب RFC 9457 Problem Details با متن خوانا (`Exception <id> was already updated by <operator> (current status: RESOLVED, version: 2). Reload to view the latest state.`) برگردانده می‌شود. خطاهای `40001`/`40P01` تا ۳ بار تکرار شده و سایر خطاهای PostgreSQL (`23505`, `23514`, `55P03`) از طریق `writeDBError` به `409`/`422` نگاشت می‌شوند و هیچ خطایی به `500` نمی‌رسد.

**ترتیب قفل‌ها:** یک ردیف (`WHERE id = $1` روی کلید اصلی `exceptions`).

**تماس بیرونی داخل تراکنش:** ندارد.

**اجرای سبز پس از رفع:** https://github.com/meisiio/starter-go/actions/runs/49156690238 (۱۰ تکرار در CI با `-count=10 -race`، به علاوه ۲۰ تکرار محلی با `-count=20 -race`: `ok example.com/softwarelab/starter 5.647s`).

**نتیجه با دو نمونه از سرویس:** هم در تست خودکار یکپارچگی دو نمونه (`TestConcurrentTwoInstances_ResolveException_OnlyOneWins` با دو `Server` و دو Connection Pool مستقل) و هم با اجرای واقعی روی Compose (`scripts/fire.sh -n 10 -X PATCH -u /api/v1/exceptions/<id>/resolve -d resolve_body.json -k none` روی پورت‌های پیش‌فرض `8086,9086`): دقیقاً ۱ پاسخ `200` (روی پورت `9086`) و ۹ پاسخ `409` (۵ روی `8086` و ۴ روی `9086`)؛ نتیجه‌ی پایگاه‌داده: `status = RESOLVED`، `version = 2`، `resolved_by = auditor_1`، `resolution_notes = Two-instance concurrent resolution #1` (منطبق با پاسخ `200`).
