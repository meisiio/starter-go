# گزارش جلسه ۹ — سرویس تطبیق و مغایرت‌ها (S6-RCN)

## ۱. سیاست ارتباط

لینک: [docs/resilience.md](../resilience.md)

## ۲. دو سناریوی خرابی

### سناریو ۱: S5 خاموش است
- **اجرا:**
  ```bash
  docker compose stop s5-stub
  curl -i -s -X POST http://localhost:8086/api/v1/reconciliation-runs \
    -H 'Content-Type: application/json' \
    -H 'X-Correlation-ID: s09-scenario1-s5-down' \
    -H 'Idempotency-Key: s09-idem-scenario1-001' \
    -d '{"from_time":"2026-12-06T00:00:00Z","to_time":"2026-12-06T23:59:59Z","scope":"ALL"}'
  docker compose logs --no-log-prefix --since 1m rcn | grep s09-scenario1-s5-down
  docker compose start s5-stub
  ```
- **انتظار:** طبق جدول بخش ۵ و قاعده‌ی `RCN-NFR-03`، وقتی S5 در دسترس نیست اجرای تطبیق شکست نمی‌خورد و با وضعیت `PARTIAL` ثبت می‌شود.
- **مشاهده:**
  پاسخ HTTP:
  ```http
  HTTP/1.1 201 Created
  Content-Type: application/json
  X-Correlation-Id: s09-scenario1-s5-down

  {"id":"d3f1ebbd-9a19-4bf8-8a33-f30dbee7d1a8","status":"PARTIAL","from_time":"2026-12-06T00:00:00Z","to_time":"2026-12-06T23:59:59Z","matched_count":2,"discrepancy_count":0,"total_amount_reconciled":{"amount":35000000,"currency":"IRR"},"created_at":"2026-12-06T21:00:22.896463496Z","completed_at":"2026-12-06T21:00:23.884880665Z","error_message":"Partial reconciliation: unavailable upstream(s): S5-STL"}
  ```
  لاگ‌های سرویس با `X-Correlation-ID`:
  ```json
  {"attempt":1,"correlation_id":"s09-scenario1-s5-down","destination":"S2-LDG","duration_ms":1,"level":"INFO","message":"upstream HTTP attempt succeeded","method":"GET","result":"status_200","service":"S6-RCN","timestamp":"2026-12-06T21:00:22Z"}
  {"attempt":1,"correlation_id":"s09-scenario1-s5-down","destination":"S3-PAY","duration_ms":0,"level":"INFO","message":"upstream HTTP attempt succeeded","method":"GET","result":"status_200","service":"S6-RCN","timestamp":"2026-12-06T21:00:22Z"}
  {"attempt":1,"correlation_id":"s09-scenario1-s5-down","destination":"S5-STL","duration_ms":137,"level":"WARN","message":"upstream HTTP attempt failed","method":"GET","result":"connection_error","service":"S6-RCN","timestamp":"2026-12-06T21:00:23Z"}
  {"attempt":2,"correlation_id":"s09-scenario1-s5-down","destination":"S5-STL","duration_ms":12,"level":"WARN","message":"upstream HTTP attempt failed","method":"GET","result":"connection_error","service":"S6-RCN","timestamp":"2026-12-06T21:00:23Z"}
  {"attempt":3,"correlation_id":"s09-scenario1-s5-down","destination":"S5-STL","duration_ms":10,"level":"WARN","message":"upstream HTTP attempt failed","method":"GET","result":"connection_error","service":"S6-RCN","timestamp":"2026-12-06T21:00:23Z"}
  {"correlation_id":"s09-scenario1-s5-down","level":"WARN","message":"reconciliation source S5 unavailable; continuing with PARTIAL status","service":"S6-RCN","timestamp":"2026-12-06T21:00:23Z"}
  {"correlation_id":"s09-scenario1-s5-down","discrepancy_count":0,"job_id":"d3f1ebbd-9a19-4bf8-8a33-f30dbee7d1a8","level":"INFO","matched_count":2,"message":"reconciliation run committed","outbox_events_sent":0,"service":"S6-RCN","status":"PARTIAL","timestamp":"2026-12-06T21:00:23Z"}
  {"correlation_id":"s09-scenario1-s5-down","duration_ms":995,"level":"INFO","message":"HTTP Request completed","method":"POST","path":"/api/v1/reconciliation-runs","service":"S6-RCN","status":201,"timestamp":"2026-12-06T21:00:23Z"}
  ```
- **اصلاح:** در نسخه‌ی جلسه‌ی قبل، `TriggerJobHandler` داده‌ی ثابت برمی‌گرداند و کلاینت S5 و وضعیت `PARTIAL` در قید `CHECK` جدول `reconciliation_jobs` و OpenAPI وجود نداشت. کلاینت مقاوم `S5Client` (با `SETTLEMENT_TIMEOUT_MS` و ۳ تلاش با Backoff نمایی و Jitter)، وضعیت `PARTIAL` در پایگاه‌داده و OpenAPI، و منطق ادامه اجرا هنگام قطع یکی از منابع اضافه شد.

### سناریو ۲: RabbitMQ خاموش است
- **اجرا:**
  ```bash
  docker compose stop rabbitmq
  curl -i -s -X POST http://localhost:8086/api/v1/reconciliation-runs \
    -H 'Content-Type: application/json' \
    -H 'X-Correlation-ID: s09-scenario2-rmq-down' \
    -H 'Idempotency-Key: s09-idem-scenario2-001' \
    -d '{"from_time":"2026-12-06T00:00:00Z","to_time":"2026-12-06T23:59:59Z","scope":"ALL"}'
  docker compose exec -T postgres psql -U admin -d labbank_reconciliation \
    -c "SELECT id, event_id, routing_key, published_at FROM outbox;"
  docker compose start rabbitmq
  # پس از بالا آمدن RabbitMQ و گذشت ۲ ثانیه:
  docker compose exec -T postgres psql -U admin -d labbank_reconciliation \
    -c "SELECT id, event_id, routing_key, published_at FROM outbox;"
  ```
- **انتظار:** اجرای تطبیق با موفقیت کامل می‌شود، ردیف رخداد `ExceptionOpened` با `published_at IS NULL` در جدول `outbox` می‌ماند، و پس از روشن شدن RabbitMQ توسط حلقه‌ی Relay منتشر شده و به صف می‌رسد.
- **مشاهده:**
  پاسخ HTTP هنگام خاموش بودن RabbitMQ:
  ```http
  HTTP/1.1 201 Created
  Content-Type: application/json
  X-Correlation-Id: s09-scenario2-rmq-down

  {"id":"ba94b915-dd73-43f6-a56f-e284483b3126","status":"COMPLETED","from_time":"2026-12-06T00:00:00Z","to_time":"2026-12-06T23:59:59Z","matched_count":1,"discrepancy_count":1,"total_amount_reconciled":{"amount":10000000,"currency":"IRR"},"created_at":"2026-12-06T21:00:36.950154096Z","completed_at":"2026-12-06T21:00:36.951618177Z"}
  ```
  وضعیت جدول `outbox` قبل و بعد از روشن شدن RabbitMQ:
  - قبل: `id=1 | event_id=9d0fc696-007e-48e6-a70b-12fc07c135ae | routing_key=reconciliation.ExceptionOpened | published_at=NULL`
  - بعد: `id=1 | event_id=9d0fc696-007e-48e6-a70b-12fc07c135ae | routing_key=reconciliation.ExceptionOpened | published_at=2026-12-06 21:00:40.008343+00`

  لاگ‌های سرویس با `X-Correlation-ID`:
  ```json
  {"correlation_id":"s09-scenario2-rmq-down","discrepancy_count":1,"job_id":"ba94b915-dd73-43f6-a56f-e284483b3126","level":"INFO","matched_count":1,"message":"reconciliation run committed","outbox_events_sent":1,"service":"S6-RCN","status":"COMPLETED","timestamp":"2026-12-06T21:00:36Z"}
  {"correlation_id":"s09-scenario2-rmq-down","duration_ms":4,"level":"INFO","message":"HTTP Request completed","method":"POST","path":"/api/v1/reconciliation-runs","service":"S6-RCN","status":201,"timestamp":"2026-12-06T21:00:36Z"}
  {"correlation_id":"","error":"dial rabbitmq: dial tcp 192.168.117.6:5672: connect: connection refused","level":"WARN","message":"outbox relay publish batch deferred","service":"S6-RCN","timestamp":"2026-12-06T21:00:38Z"}
  {"correlation_id":"s09-scenario2-rmq-down","event_id":"9d0fc696-007e-48e6-a70b-12fc07c135ae","level":"INFO","message":"outbox event published","outbox_id":1,"routing_key":"reconciliation.ExceptionOpened","service":"S6-RCN","timestamp":"2026-12-06T21:00:40Z"}
  ```
- **اصلاح:** در نسخه‌ی اولیه الگوی Outbox و اتصال RabbitMQ وجود نداشت؛ جدول `outbox`، درج تراکنشی هم‌زمان با `exceptions` و حلقه‌ی `OutboxRelay` با اتصال مجدد خودکار و Publisher Confirms اضافه شد.

## ۳. رخداد

- **نام رخداد و Routing key:** `ExceptionOpened` با Routing key برابر `reconciliation.ExceptionOpened` روی Exchange پایدار `labbank.events` (نوع `topic`)؛ پیام با `delivery_mode=2` (persistent)، `content_type=application/json` و `message_id=event_id` منتشر می‌شود.
- **یک پیام واقعی** (دریافت‌شده از صف آزمایشی `s09.audit-inspector` متصل به `reconciliation.ExceptionOpened` در RabbitMQ):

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

- **آزمون مخصوص تیم S6:** در آزمون دستی سناریو ۲، RabbitMQ خاموش شد و اجرای تطبیق روی بازه `2026-12-06` یک مغایرت `AMOUNT_MISMATCH` را به همراه ردیف `outbox` (`published_at IS NULL`) ثبت کرد؛ پس از روشن شدن RabbitMQ، پیام دقیقاً به صف `s09.audit-inspector` رسید و `published_at` پر شد. سپس اجرای تطبیق برای همان بازه دوباره با `Idempotency-Key` جدید (`s09-idem-scenario2-002`) اجرا شد و به لطف ایندکس یکتای `(reference_id, discrepancy_type)` و `ON CONFLICT DO NOTHING` تعداد کل ردیف‌های `outbox` همچنان `1` باقی ماند و هیچ رخداد تکراری ساخته نشد (`RCN-NFR-02`). همچنین تست‌های خودکار `TestOutboxExceptionAndOutboxCommitAtomicallyAndRollbackTogether` و `TestOutboxRerunSameWindowEmitsOnlyOneEventPerDiscrepancy` این رفتار را در CI تایید می‌کنند.

## ۴. طراحی Idempotency

- **کدام Endpointها `Idempotency-Key` می‌پذیرند:** `POST /api/v1/reconciliation-runs` (و مسیر سازگار با نسخه‌های قبل `POST /api/v1/reconciliations/jobs` که هر دو به عملیات واحد `POST /api/v1/reconciliation-runs` نگاشت می‌شوند).
- **کلید کجا ذخیره می‌شود و تا کی نگه داشته می‌شود:** در جدول PostgreSQL به نام `idempotency_keys` با ستون‌های `key`، `operation`، `request_hash` (هش SHA-256 بدنه‌ی کانُنیکال JSON)، `status_code`، `response_body` (`JSONB`) و `created_at` با کلید اصلی مرکب `(key, operation)` و ایندکس روی `created_at`. پاسخ‌ها حداقل **۲۴ ساعت** نگهداری می‌شوند و یک Goroutine پس‌زمینه در `startIdempotencyCleanup` (`reconciliation.go:150`) هر یک ساعت ردیف‌های قدیمی‌تر از ۲۴ ساعت را پاک می‌کند.
- **اگر دو درخواست با یک کلید هم‌زمان برسند چه می‌شود و کدام خط کد جلوی اثر دوم را می‌گیرد:** هر دو درخواست پس از عبور از بررسی سریع اولیه، وارد یک تراکنش پایگاه‌داده می‌شوند و تابع `claimIdempotencyTx` (`reconciliation.go:121-147`) دستور زیر را اجرا می‌کند:
  ```sql
  INSERT INTO idempotency_keys (key, operation, request_hash)
  VALUES ($1, $2, $3)
  ON CONFLICT (key, operation) DO NOTHING
  ```
  PostgreSQL روی کلید اصلی `(key, operation)` قفل ردیفی ایجاد می‌کند؛ بنابراین درخواست دوم صبر می‌کند تا تراکنش درخواست اول (شامل درج `reconciliation_jobs`، `exceptions`، `outbox` و `UPDATE idempotency_keys`) `COMMIT` شود. پس از باز شدن قفل، درخواست دوم مقدار `RowsAffected() == 0` دریافت می‌کند، `checkStoredIdempotency` را صدا می‌زند و بدون ایجاد هیچ ردیف دومی، اگر `request_hash` یکسان بود همان پاسخ `201` ذخیره‌شده را برمی‌گرداند و اگر بدنه متفاوت بود `409 IDEMPOTENCY_KEY_REUSED` برمی‌گرداند (اثبات‌شده با ۵ درخواست هم‌زمان در `TestIdempotencyConcurrentRequestsCreateOnlyOneEffect`).

## ۵. جایی که Timeout یعنی «نمی‌دانم»

- **کدام فراخوانی:** فراخوانی `GET /api/v1/settlement-reports?date=YYYY-MM-DD` از S6 به S5 در طول اجرای تطبیق (`s5client.go:82` و `reconciliation.go:530`). (همچنین در سمت فرانت‌اند، فراخوانی `POST /api/v1/reconciliation-runs` هنگام دریافت `504`/`503`.)
- **بعد از Timeout چه وضعیتی ذخیره می‌کنید:** وقتی S5 بعد از `SETTLEMENT_TIMEOUT_MS` (`800 ms`) و ۳ تلاش همچنان Timeout بدهد، S6 نمی‌داند آیا تراکنش‌های خارجی در S5 تسویه شده‌اند و سرویس فقط کند است یا اصلاً تسویه نشده‌اند. بنابراین S6 **هرگز** اسناد S2 را به اشتباه به عنوان `MISSING_IN_SETTLEMENT` یا مغایرت ثبت نمی‌کند و اجرای تطبیق را هم `FAILED` نمی‌کند؛ بلکه اجرا را در `reconciliation_jobs` با وضعیت **`PARTIAL`** ذخیره می‌کند و `S5-STL` را در `error_message` ثبت می‌نماید.
- **چه چیزی بعداً تکلیف را روشن می‌کند:** اجرای بعدی تطبیق برای همان بازه‌ی زمانی پس از بازگشت S5، داده‌های S2 و S5 را به شکل کامل مقایسه می‌کند، تنها مغایرت‌های واقعی را ثبت کرده و برای هر مغایرت تازه یک بار رخداد `ExceptionOpened` منتشر می‌کند (بدون ایجاد تکراری به کمک قید `(reference_id, discrepancy_type)`). در فرانت‌اند نیز هنگام `503`/`504` به کاربر اعلام می‌شود «نتیجه هنوز معلوم نیست» و دکمه‌ی بررسی وضعیت (`GET /api/v1/reconciliation-runs`) یا ارسال مجدد امن با همان `Idempotency-Key` تکلیف را روشن می‌کند.
