# مدل تهدید سرویس تطبیق و مدیریت مغایرت (S6-RCN)

## ۱. نمودار جریان داده

هر جریانی که وارد زیرگراف S6 می‌شود یا از آن بیرون می‌رود از یک مرز اعتماد رد شده است. بودن در شبکه‌ی Compose هویت نیست.

```mermaid
flowchart LR
  OP([اپراتور - مرورگر])
  S1([S1 حساب])
  S2([S2 دفترکل])
  S3([S3 پرداخت])
  S5([S5 تسویه])
  subgraph TB["مرز اعتماد S6"]
    FE[nginx فرانت‌اند]
    RCN[S6-RCN]
    DB[(PostgreSQL)]
    MQ[(RabbitMQ)]
  end
  OP -- "1: HTTP + توکن اپراتور" --> FE
  FE -- "2: /api با همان توکن" --> RCN
  S2 -- "3: کلید S2: دیدن و مصرف Approval" --> RCN
  S1 -- "4: کلید S1: مغایرت‌های حساب" --> RCN
  RCN -- "5: خواندن Journal و ثبت Reversal" --> S2
  RCN -- "6: خواندن انتقال‌ها" --> S3
  RCN -- "7: خواندن گزارش تسویه" --> S5
  RCN -- "8: SQL" --> DB
  RCN -- "9: رخداد CorrectionApproved" --> MQ
```

## ۲. داده‌های حساس

| داده | کجا | چرا حساس است | چه کسی حق دارد |
|---|---|---|---|
| پرونده‌ی مغایرت (حساب، مرجع تراکنش، مبلغ) | `exceptions` | اطلاعات مالی مشتری | اپراتور؛ S1 فقط خواندن بر اساس حساب |
| پیشنهاد اصلاح و Approval | `correction_proposals`، `reversal_approvals` | مجوز برگشت سند و جابه‌جایی پول | دو اپراتور متفاوت؛ مصرف فقط S2 |
| توکن اپراتور | حافظه‌ی React؛ در سرویس فقط SHA-256 | جعل هویت اپراتور | خود اپراتور |
| کلیدهای سرویس | متغیر محیطی؛ در حافظه فقط SHA-256 | جعل S2 یا S1 | همان سرویس |
| `S2_REVERSE_TOKEN`، `DB_PASSWORD` | متغیر محیطی | ثبت Reversal، دسترسی کامل به داده | S6 |

## ۳. جدول STRIDE

| # | جریان/جزء | دسته | تهدید | راهکار | محل در کد | آزمون |
|---|---|---|---|---|---|---|
| 1 | 2 | Spoofing | هر کسی `operator_username` دلخواه در بدنه بنویسد و پیشنهاد خودش را با نام دیگری تأیید کند (دور زدن RCN-BR-03) | توکن جدا برای هر اپراتور؛ نام فقط از توکن؛ فیلد بدنه نادیده گرفته می‌شود؛ توکن تکراری برای دو نام رد می‌شود | `internal/auth/auth.go`، `internal/httpapi/cases_handlers.go` (`verifiedOperator`) | `TestAttackSpoofedOperatorNameCannotSelfApprove`، `TestAttackOperatorNameInBodyIsIgnored`، `TestAttackUnconfiguredOrAmbiguousCredentialsFailClosed` |
| 2 | 2، 3، 4 | Spoofing | Container دیگری بدون هویت یا با توکن ساختگی (`alg:none`) پرونده ببندد یا تطبیق اجرا کند | همه‌ی `/api/v1` احراز هویت دارند؛ مقایسه‌ی زمان-ثابت؛ بدون پیکربندی همه رد می‌شوند | `internal/auth/auth.go` (`Authorize`)، `internal/httpapi/server.go` (`Routes`) | `TestAttackNoOrUnknownCredentialIs401`، `TestAttackForgedJWTIsRejected` |
| 3 | 3، 4 | Elevation of Privilege | سرویس همسایه Endpoint اپراتور را صدا بزند (BFLA)، یا غیر از S2 کسی Approval را مصرف کند | نقش از خود کلید؛ هر کلید فقط Endpoint لازم | `internal/auth/auth.go`، `internal/httpapi/server.go` (`Routes`) | `TestAttackServiceKeyOnOperatorEndpointIs403`، `TestAttackOnlyS2MayConsumeAnApproval` |
| 4 | 3 | Tampering | مصرف یک Approval برای پرونده یا سند دیگر (BOLA) | تطبیق `case_id`، `entry_id`، مبلغ و ارز زیر قفل ردیف | `internal/httpapi/approvals_handlers.go` (`ConsumeApprovalHandler`) | `TestAttackBOLAConsumeApprovalForAnotherObject` |
| 5 | 2 | Tampering | مبلغ منفی، صفر، اعشاری یا رشته‌ای؛ `status`/`proposed_by` در بدنه؛ NUL که خطای 500 می‌سازد | فهرست مقادیر مجاز؛ مبلغ فقط `int64` مثبت؛ فیلدهای داخلی از بدنه خوانده نمی‌شوند | `internal/httpapi/cases_handlers.go`، `internal/httpapi/exceptions_handlers.go`، `internal/httpapi/reconciliation_handlers.go` | `TestAttackInvalidAmountIs400`، `TestAttackMassAssignmentOnProposalIsIgnored`، `TestAttackMalformedInputIs400` |
| 6 | 2 | Repudiation | اپراتور تصمیم خود را انکار کند، یا با `Idempotency-Key` اپراتور دیگر پاسخ او را بگیرد | ذخیره‌ی `resolved_by`/`proposed_by`/`decided_by` از توکن؛ `actor` در لاگ هر درخواست؛ هویت جزو هش Idempotency | `internal/httpapi/server.go` (`correlationMiddleware`)، `internal/httpapi/cases_handlers.go` (`runIdempotent`) | `TestAttackReusedIdempotencyKeyByAnotherOperator`، `TestAttackOperatorNameInBodyIsIgnored` |
| 7 | 2 | Information Disclosure | پیام خطا ورودی، خطای PostgreSQL یا آدرس داخلی سرویس‌ها را برگرداند؛ سایت دیگری با مرورگر اپراتور داده بخواند؛ 401 بالادست در برگشت سند نشت کند | پیام عمومی و ثبت علت در لاگ؛ CORS فقط فهرست مجاز؛ تبدیل 401/403 بالادست به 502/503 | `internal/httpapi/problem.go`، `internal/clients/resilience.go`، `internal/httpapi/server.go` (`corsMiddleware`)، `internal/httpapi/approvals_handlers.go` | `TestAttackErrorsDoNotEchoInput`، `TestAttackCORSFromUnknownOriginGetsNoHeader`، `TestAttackReverseRefusalDoesNotLeakUpstream401` |
| 8 | 2 | Denial of Service | بدنه‌ی ده‌مگابایتی، `limit=100000`، `Idempotency-Key` بسیار بلند | سقف ۱ مگابایت (413)، `limit ≤ 200`، کلید ≤ ۲۰۰، بازه ≤ ۳۱ روز، `ReadTimeout` | `internal/auth/auth.go`، `internal/httpapi/cases_handlers.go`، `internal/httpapi/server.go` | `TestAttackOversizedBodyIs413`، `TestAttackMalformedInputIs400` |

## ۴. تصمیم‌ها

- **403 یا 404:** هویت معتبرِ بدون اجازه همیشه `403` می‌گیرد و شیء ناموجود `404`. S6 مالکیت مشتری‌محور ندارد: اپراتورها با نقش خود همه‌ی پرونده‌ها را می‌بینند و شناسه‌ها UUID هستند، پس پنهان کردن وجود شیء سود کمی دارد.
- **توکن مشتری:** S6 توکن مشتری نمی‌گیرد و Decode هم نمی‌کند.
- **اپراتور:** توکن تصادفی ۲۵۶ بیتی برای هر نفر (`scripts/new_operator_token.sh`)؛ سرویس فقط `name:sha256` را در `RCN_OPERATORS` دارد.
- **سرویس‌ها:** S2 با `S2_TO_S6_APPROVALS_KEY` (فقط `GET/consume` روی Approval) و S1 با `S1_TO_S6_EXCEPTIONS_KEY` (فقط مغایرت‌های حساب)، در سرآیند `Authorization: Bearer`. نام قدیمی `APPROVALS_CONSUME_TOKEN` هنوز پذیرفته می‌شود.

## ۵. ریسک‌های پذیرفته‌شده

- ترافیک داخل Compose و بین مرورگر و nginx با HTTP ساده است؛ کسی که روی همان شبکه باشد بدنه و توکن را می‌بیند. به همین دلیل HSTS هم تنظیم نشده است.
- سرور هویت نداریم: توکن اپراتور ثابت و بدون انقضاست و ابطال آن با حذف از `RCN_OPERATORS` و راه‌اندازی دوباره انجام می‌شود.
- محدودیت نرخ درخواست و سقف اجرای همزمان تطبیق نداریم. حدس توکن ۲۵۶ بیتی عملی نیست، ولی یک اپراتور معتبر می‌تواند سرویس را پرکار کند.
- کلید S1 مغایرت‌های همه‌ی حساب‌ها را می‌خواند؛ بررسی مالکیت مشتری بر عهده‌ی S1 است.
- یک اپراتور به‌تنهایی می‌تواند پرونده را `RESOLVED`/`DISMISSED` کند (پول جابه‌جا نمی‌شود)؛ قاعده‌ی دونفره فقط برای پیشنهاد اصلاح است.
- `/health`، `/ready`، `/metrics`، `/docs` و `/swagger` بازند. Swagger UI اسکریپت را از CDN و بدون SRI می‌گیرد.
- رمز پیش‌فرض PostgreSQL و RabbitMQ فقط برای توسعه است؛ پورت آن‌ها به `127.0.0.1` محدود شده است.
- S6 به پاسخ S2، S3 و S5 اعتماد می‌کند و رخدادهای RabbitMQ امضا ندارند. درخواست‌های خواندن S6 از S2 و S3 توکن `Authorization: Bearer` می‌فرستند و S2 هنوز باید S6 را به‌عنوان مشتری مجاز تعریف کند.
