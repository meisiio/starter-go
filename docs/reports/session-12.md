# گزارش جلسه ۱۲ — S6-RCN

## ۱. پنج تهدید اصلی

| تهدید | STRIDE | راهکار | آزمون حمله |
|---|---|---|---|
| جعل اپراتور از بدنه و دور زدن تأیید دونفره | Spoofing | هویت فقط از توکن شخصی | `TestAttackSpoofedOperatorNameCannotSelfApprove` |
| درخواست بدون هویت از شبکه‌ی داخلی | Spoofing | احراز هویت روی همه‌ی `/api/v1` | `TestAttackNoOrUnknownCredentialIs401` |
| کلید سرویس روی Endpoint اپراتور | Elevation of Privilege | نقش برای هر کلید | `TestAttackServiceKeyOnOperatorEndpointIs403` |
| مصرف Approval برای پرونده‌ی دیگر | Tampering | تطبیق کامل زیر قفل ردیف | `TestAttackBOLAConsumeApprovalForAnotherObject` |
| بدنه‌ی بسیار بزرگ | Denial of Service | سقف ۱ مگابایت (413) | `TestAttackOversizedBodyIs413` |

## ۲. آزمون‌های حمله

همه در `security_test.go`: `TestAttackNoOrUnknownCredentialIs401`، `TestAttackForgedJWTIsRejected`، `TestAttackServiceKeyOnOperatorEndpointIs403`، `TestAttackOnlyS2MayConsumeAnApproval`، `TestAttackBOLAConsumeApprovalForAnotherObject`، `TestAttackSpoofedOperatorNameCannotSelfApprove`، `TestAttackOperatorNameInBodyIsIgnored`، `TestAttackMassAssignmentOnProposalIsIgnored`، `TestAttackInvalidAmountIs400`، `TestAttackMalformedInputIs400`، `TestAttackOversizedBodyIs413`، `TestAttackErrorsDoNotEchoInput`، `TestAttackReusedIdempotencyKeyByAnotherOperator`، `TestAttackCORSFromUnknownOriginGetsNoHeader`، `TestAttackHostileCorrelationIDIsReplaced`، `TestAttackUnconfiguredOrAmbiguousCredentialsFailClosed`.

لینک اجرای سبز CI: https://github.com/meisiio/starter-go/actions/runs/52092422499 (security: https://github.com/meisiio/starter-go/actions/runs/52092422580)

## ۳. gitleaks و اسکن وابستگی

| | پیش | پس |
|---|---|---|
| یافته‌های gitleaks | 4 | 0 |
| آسیب‌پذیری وابستگی‌های سرویس (Go، قابل‌فراخوانی) | 16 | 0 |
| بالا یا بحرانی در فرانت‌اند | 3 | 0 |
| بالا یا بحرانی در `package-lock.json` ریشه | 2 | 0 |

Secret واقعی پیدا نشد. Go به 1.26.12، `vite` به 8.4.6 و `jsdom` به 31 به‌روز شدند. چهار یافته‌ی gitleaks نمونه‌ی `Idempotency-Key` است و با دلیل نادیده گرفته شد.

## ۴. دو تصمیم

- شیء دیگران: `403` برای هویت معتبر بدون اجازه، `404` برای شیء ناموجود؛ چون S6 مالکیت مشتری‌محور ندارد.
- هویت: توکن مشتری نمی‌گیریم. اپراتور توکن شخصی و S1/S2 کلید جداگانه دارند؛ فقط SHA-256 نگه داشته و زمان-ثابت مقایسه می‌شود.

## ۵. ریسک‌های پذیرفته‌شده

HTTP ساده در Compose (و نبود HSTS)، توکن اپراتور بدون انقضا، نبود محدودیت نرخ، باز بودن مستندات و متریک‌ها و بارگذاری Swagger UI از CDN. جزئیات در `docs/threat-model.md`.
