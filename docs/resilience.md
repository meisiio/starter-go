# سیاست ارتباط — سرویس تطبیق و مغایرت‌ها (S6-RCN / reconciliation)

> تمامی عددها و نام‌های این سند دقیقاً مطابق با کد فعلی سرویس هستند (`resilience.go`، `s2client.go`، `s3client.go`، `s5client.go`، `reconciliation.go` و `outbox.go`).

## فراخوانی‌های همگام (HTTP)

| # | مقصد و عملیات | Timeout (متغیر محیطی) | Retry | Idempotent؟ چطور | رفتار در شکست نهایی | محل در کد | تست |
|---|---|---|---|---|---|---|---|
| 1 | S2 `GET /api/v1/journal-entries` (اسناد دفترکل در بازه یا بر اساس `reference_id`) | پیش‌فرض `800 ms` (`LEDGER_TIMEOUT_MS`) | حداکثر ۳ تلاش (۱ + ۲ تکرار)، Backoff نمایی از `200 ms` (ضریب ۲، سقف `1000 ms`) با Jitter (`0.5`)؛ فقط روی Timeout، خطای شبکه، `429`، `502`، `503`، `504` | بله، عملیات خواندنی (`GET`) بدون اثر جانبی | اگر سایر منابع (مثلاً S5) در دسترس باشند، اجرا با وضعیت `PARTIAL` ثبت می‌شود (RCN-NFR-03)؛ اگر همه منابع در دسترس نباشند، پاسخ `504 UPSTREAM_TIMEOUT` یا `503 SERVICE_UNAVAILABLE` (RFC 9457) | `s2client.go:159`, `resilience.go:161` | `TestFaultInjectionSlowUpstreamReturns504WithinDeadline`, `TestStubNeighborSlowResponseIsAnUpstreamTimeout` |
| 2 | S2 `GET /api/v1/reports/trial-balance` (تراز آزمایشی دفترکل) | پیش‌فرض `800 ms` (`LEDGER_TIMEOUT_MS`) | حداکثر ۳ تلاش، Backoff نمایی از `200 ms` با Jitter (`0.5`)؛ فقط روی خطای گذرا | بله، عملیات خواندنی (`GET`) | پاسخ RFC 9457 با `504 UPSTREAM_TIMEOUT` (در Timeout) یا `503 SERVICE_UNAVAILABLE` (در قطع اتصال/`503`) | `s2client.go:230`, `reconciliation.go:817` | `TestFaultInjection503UpstreamReturns503WithinDeadline`, `TestS2Client_FetchTrialBalance` |
| 3 | S3 `GET /api/v1/transfers` (انتقال‌های یک بازه زمانی) | پیش‌فرض `800 ms` (`PAYMENT_TIMEOUT_MS`) | حداکثر ۳ تلاش، Backoff نمایی از `200 ms` با Jitter (`0.5`)؛ فقط روی خطای گذرا | بله، عملیات خواندنی (`GET`) | ثبت هشدار با `X-Correlation-ID` و ادامه اجرا با وضعیت `PARTIAL` (در صورت در دسترس بودن S2/S5)؛ در شکست کل منابع، `504`/`503` | `s3client.go:85`, `resilience.go:161` | `TestUnitUpstreamTimeoutsReadFromEnv`, `TestFaultInjection4xxIsNeverRetried` |
| 4 | S5 `GET /api/v1/settlement-reports?date=YYYY-MM-DD` (گزارش تسویه‌ی روزانه) | پیش‌فرض `800 ms` (`SETTLEMENT_TIMEOUT_MS`) | حداکثر ۳ تلاش، Backoff نمایی از `200 ms` با Jitter (`0.5`)؛ فقط روی Timeout، خطای اتصال، `429`، `502`، `503`، `504` (هرگز روی `400`/`404`) | بله، عملیات خواندنی (`GET`) | ثبت اجرای تطبیق با وضعیت `PARTIAL` و کد `201` بدون شکست (RCN-NFR-03)؛ اگر کل منابع شکست بخورند، `504 UPSTREAM_TIMEOUT` یا `503 SERVICE_UNAVAILABLE` | `s5client.go:82`, `reconciliation.go:530` | `TestReconciliationPartialStatusWhenS5Unavailable`, `TestFaultInjectionTransientRecoveryOnRetry`, `TestFaultInjection4xxIsNeverRetried` |

> **نکته‌ی بودجه‌ی زمانی:** با Timeout پیش‌فرض `800 ms`، ۳ تلاش و دو مکث Backoff (`~200 ms` و `~400 ms`) حداکثر زمان هر همسایه حدود `3.0 s` است که پایین‌تر از مهلت پاسخ سرور (`15 s`) و مهلت فراخوانی‌کننده باقی می‌ماند. برای درخواست‌های `POST` در `resilientDo` (`resilience.go:108`)، تکرار فقط در صورت وجود هدر ثابت `Idempotency-Key` مجاز است (`TestUnitPostRetryRequiresIdempotencyKey`).

## رخدادها و Webhook

| # | رخداد یا Webhook | انتشار، مصرف یا ارسال | Routing key یا مسیر | Outbox، Consumer Idempotent یا Retry ارسال | رفتار در پیام تکراری | تست |
|---|---|---|---|---|---|---|
| 1 | `ExceptionOpened` | انتشار (Publish) روی Exchange `labbank.events` (`topic`, `durable`) | `reconciliation.ExceptionOpened` | **Transactional Outbox** در جدول `outbox` (در همان تراکنش درج مغایرت در `exceptions`) + حلقه‌ی Relay پس‌زمینه هر `500 ms` (`OUTBOX_POLL_INTERVAL_MS`) با `FOR UPDATE SKIP LOCKED` و Publisher Confirms (`amqp091-go`) و `delivery_mode=2`, `message_id=event_id` | در سمت منتشرکننده، قید یکتای `(reference_id, discrepancy_type)` با `ON CONFLICT DO NOTHING` مانع ثبت مغایرت و درج ردیف تکراری Outbox در اجرای مجدد روی همان بازه می‌شود (RCN-NFR-02). در تحویل حداقل‌یک‌بار (At-least-once) هر مصرف‌کننده با `event_id` تکراری‌ها را حذف می‌کند. | `TestOutboxExceptionAndOutboxCommitAtomicallyAndRollbackTogether`, `TestOutboxRerunSameWindowEmitsOnlyOneEventPerDiscrepancy`, `TestUnitEventEnvelopeMatchesLabBankSchema` |

## رفتار سرویس وقتی همسایه از دسترس خارج است

| همسایه | چه چیزی ادامه پیدا می‌کند | چه چیزی متوقف می‌شود | پاسخ یا وضعیتی که برمی‌گردد |
|---|---|---|---|
| **S2 (دفترکل)** | خواندن مغایرت‌های ثبت‌شده (`GET /api/v1/exceptions`، `GET /api/v1/accounts/{id}/exceptions`)، خواندن تاریخچه اجراها (`GET /api/v1/reconciliation-runs`) و بررسی سلامت (`/health`، `/ready`) عادی کار می‌کنند. اگر S3 یا S5 در دسترس باشند، اجرای تطبیق با وضعیت `PARTIAL` ثبت می‌شود. | استعلام تراز آزمایشی (`GET /api/v1/ledger/trial-balance`) و تطبیق کامل با اسناد دفترکل | برای `trial-balance` یا زمانی که همه‌ی منابع قطع باشند: `504 UPSTREAM_TIMEOUT` یا `503 SERVICE_UNAVAILABLE` (RFC 9457)؛ در صورت در دسترس بودن منبع دیگر: `201` با `status: "PARTIAL"` |
| **S3 (پرداخت)** | کل سرویس‌های خواندنی و تطبیق بین S2 و S5 ادامه پیدا می‌کنند؛ اجرای تطبیق متوقف نمی‌شود. | کشف مغایرت‌های اختصاصی بین S3 و S2 (مانند `STATUS_CONFLICT` انتقال‌های S3) | `201 Created` با `status: "PARTIAL"` و ذکر `S3-PAY` در `error_message` |
| **S5 (تسویه)** | اجرای تطبیق بدون خطا تکمیل و ذخیره می‌شود (RCN-NFR-03) و تمام سرویس‌های خواندنی مغایرت‌ها و انتقال‌های سایر سرویس‌ها بدون اختلال ادامه دارند. | تطبیق اسناد خارجی در برابر گزارش تسویه‌ی روزانه S5 | `201 Created` با `status: "PARTIAL"` و ذکر `S5-STL` در `error_message` (در فرانت‌اند به عنوان وضعیت نمایش داده می‌شود، نه خطا) |
| **RabbitMQ** | اجرای تطبیق و ثبت مغایرت‌ها و ردیف‌های `outbox` در PostgreSQL کاملاً عادی و بدون خطا انجام می‌شود. | انتشار لحظه‌ای `ExceptionOpened` تا بازگشت RabbitMQ متوقف می‌ماند و ردیف‌ها با `published_at IS NULL` در جدول `outbox` می‌مانند؛ پس از روشن شدن RabbitMQ، Relay به‌طور خودکار آن‌ها را ارسال می‌کند. | پاسخ API همچنان `201 Created` (بدون خطا به کاربر) |

## Circuit Breaker (اختیاری)

در این نسخه پیاده‌سازی نشده است؛ کنترل بار روی همسایه‌های ناسالم از طریق Timeout محیطی (`800 ms`) و سقف ۳ تلاش با Backoff نمایی و Jitter انجام می‌شود.
