# امنیت سرویس تطبیق و مدیریت مغایرت (S6-RCN)

عددهای این فایل از اجرای محلی روی شاخه‌ی `main` (کامیت `0b31a11`) و شاخه‌ی امنیتی آمده‌اند؛ مرجع نهایی اجرای `security.yml` در CI است.

## ۱. خروجی gitleaks (نسخه‌ی 8.21.2)

| زمان | تعداد یافته | توضیح |
|---|---|---|
| پیش از این تمرین | 4 | مقدار نمونه‌ی `Idempotency-Key` در `docs/reports/session-09.md` (دو خط در دو کامیت) |
| بعد از این تمرین | 0 | هر چهار مورد هشدار اشتباه است و با دلیل در `.gitleaksignore` آمده |

## ۲. Secretهای عوض‌شده

هیچ Secret واقعی در تاریخچه پیدا نشد؛ چیزی عوض نشد.

## ۳. اسکن وابستگی

| بسته | قبل | بعد | شناسه‌ها |
|---|---|---|---|
| Go standard library (`go.mod`، `Dockerfile`) | 1.26.x (اندازه‌گیری با 1.26.7: ۱۶ مورد قابل‌فراخوانی) | 1.26.12 (۰ مورد) | GO-2026-6603, 6605, 6607, 6608, 6610, 6611, 6612, 6613, 6617, 6809, 6859, 7037, 7039, 7049, 7051, 7052 |
| `vite` (فرانت‌اند و ریشه) | 8.3.x | 8.4.6 | GHSA-p4f5-76q4-ffq7 (بحرانی) |
| `jsdom` / `parse5` (فرانت‌اند) | jsdom 26 | jsdom 31 (به Node ‎22.22.2‎ یا بالاتر نیاز دارد) | GHSA-wp8c-jm64-5g84 (بالا) |
| `parse5` (ریشه) | آسیب‌پذیر | رفع با `npm audit fix` | GHSA-wp8c-jm64-5g84 |

## ۴. موارد نادیده‌گرفته

آسیب‌پذیری وابستگی نادیده‌گرفته‌شده نداریم. اثر انگشت‌های gitleaks در `.gitleaksignore` است (دائمی، چون مقدار نمونه است).

## ۵. کلیدهای مشترک با سرویس‌های دیگر

| نام | صداکننده | مقصد | مقصد چه نگه می‌دارد |
|---|---|---|---|
| `S2_TO_S6_APPROVALS_KEY` | S2 | S6 | فقط SHA-256 در حافظه |
| `S1_TO_S6_EXCEPTIONS_KEY` | S1 | S6 | فقط SHA-256 در حافظه |
| `S2_REVERSE_TOKEN` | S6 | S2 | طبق پیاده‌سازی S2 |

این نام‌ها باید با `.env.example` مخزن `labbank-platform` و تیم‌های S1 و S2 تطبیق داده شوند.

## ۶. لاگ و سرآیندها

- بررسی لاگ: سرویس محلی اجرا شد، درخواست‌هایی بدون توکن، با توکن ساختگی، با توکن اپراتور و با کلید S2 فرستاده شد و سپس `grep -ciE "password|bearer|eyJ|<token>|<key>" s6.log` اجرا شد. نتیجه: `0`.
- `curl -sI` روی nginx (برای `/` و فایل `/assets/*.js`):
  - `Content-Security-Policy: default-src 'self'; script-src 'self'; ...; frame-ancestors 'none'`
  - `X-Content-Type-Options: nosniff`
  - `Referrer-Policy: no-referrer`
- CORS: خاموش، چون فرانت‌اند از Reverse Proxy (nginx یا پروکسی Vite) استفاده می‌کند. در صورت نیاز فقط مبدأهای `CORS_ALLOWED_ORIGINS`. درخواست با `Origin: https://evil.example` سرآیند `Access-Control-*` نمی‌گیرد.
- توکن اپراتور فقط در state خود React است (آزمون `asks for a token first and keeps it out of web storage`). `dangerouslySetInnerHTML` و Secret در متغیرهای `VITE_` نداریم.

## اجرای محلی

```bash
bash scripts/new_operator_token.sh ali     # خط RCN_OPERATORS را در .env بگذارید
bash scripts/new_operator_token.sh sara
docker compose up -d --build               # داشبورد: http://localhost:8096
```
