# BricksMela API reference

<!-- Generated from the running server by TestAPIReferenceIsCurrent (internal/app/apidoc_test.go).
     Do not edit by hand: the test fails when this file and the server differ.
     Write it again with: BM_UPDATE_API_DOC=1 go test ./internal/app -run TestAPIReferenceIsCurrent -->

This file lists every route the API serves, who may call it and which routes need an
`Idempotency-Key`. The routes are read from the router itself. The "Access" and
"Idempotency-Key" columns are what the server answered to real requests in the test: one
without a token, one as a signed-in user (tenant, then owner), or one as a staff member who
has no permission. Request and response fields are not listed here: the apps' client
(`frontend/packages/bm_api`, `frontend/apps/bricksmela_admin/lib/api.dart`) and the
handlers are the source for those, and `TestAppAPIContract` checks that every call the
apps make is served.

## Rules every route follows

- **Base paths.** The apps use `/v1`, the admin app uses `/admin/v1`. `/healthz` and
  `/readyz` are for the load balancer and the deploy script.
- **Signing in.** `Authorization: Bearer <access token>`. App tokens are not accepted by the
  admin API and staff tokens are not accepted by the app API.
- **Request headers.** `X-Request-Id` (optional; one is made when it is missing),
  `X-Device-Id`, `X-Client-Version`, `X-Firebase-AppCheck`, and `Idempotency-Key` where the
  table says so.
- **Response headers.** `X-Request-Id` on every response; `Server-Timing: app;dur=<ms>`, the
  time the server spent; `Retry-After` (seconds) when the answer is "wait and try again".
- **Errors.** One format: `{"error":{"code":"...","message":"...","requestId":"...","fields":{...}}}`.
  `fields` is present only for errors about named fields. Codes are listed below.
- **Idempotency-Key.** 16 to 128 visible ASCII characters. A route marked "required" answers
  400 `BAD_REQUEST` without it. Creating an order (`POST /v1/orders`), tagging a listing
  (`POST /v1/listings/{id}/tag`) and opening a support ticket (`POST /v1/support/tickets`)
  keep the key with a fingerprint of the request: the same key with the same request returns
  the first result again and does nothing twice; the same key with a different request is
  refused with 409 `CONFLICT`. Asking for an email code (`POST /v1/auth/email/otp`) takes
  the key optionally, with the same rule.
- **Overload.** When an instance already serves as many requests as it is allowed to, a new
  one waits 25 ms for a free place and is then answered 503 `UNAVAILABLE` with `Retry-After`.
- **Health.** `/healthz` answers 204 while the process runs. `/readyz` answers 204 when the
  database answers, with `X-Degraded: redis` when Redis does not; it answers 503
  `UNAVAILABLE` when the database does not answer and from the moment the instance starts
  to stop.
- **Unknown routes.** 404 `NOT_FOUND`; a known path with another method, 400 `BAD_REQUEST`.
- **Payment webhooks.** `POST /v1/webhooks/{gateway}` (`cashfree`, `razorpay`) checks the
  gateway's signature over the exact body; `POST /v1/webhooks/google-play` checks Google's
  signed token, and answers 503 `UNAVAILABLE` while Play notifications are not set up. A
  wrong signature is answered 401 and changes nothing.

## Error codes

| Code | HTTP status | Default message |
| --- | --- | --- |
| `ACCOUNT_SUSPENDED` | 403 | Your account is suspended. |
| `ALREADY_TAGGED` | 409 | You have already tagged this property. |
| `BAD_REQUEST` | 400 | The request could not be read. |
| `CHALLENGE_REQUIRED` | 429 | Too many requests from your network. Please wait, or confirm you are a person to continue. |
| `CONFLICT` | 409 | This was changed by another action. Please try again. |
| `DAILY_LIMIT` | 429 | You have reached today's limit. |
| `EMAIL_IN_USE` | 409 | This email already has an account. |
| `FAIR_USE_EXCEEDED` | 429 | You have reached today's limit. It resets at midnight IST. |
| `FEATURE_OFF` | 403 | This feature is not available right now. |
| `FORBIDDEN` | 403 | You do not have access to this. |
| `INTEGRITY_FAILED` | 403 | This action is not available on this device. |
| `INTERNAL` | 500 | Something went wrong. Please try again. |
| `INVALID_CODE` | 422 | The code is wrong or has expired. |
| `NAME_MISMATCH` | 422 | The name must match your account name. |
| `NOT_FOUND` | 404 | This is no longer available. |
| `NUMBER_NOT_VERIFIED` | 403 | Please verify your WhatsApp number first. |
| `PLAN_REQUIRED` | 403 | An active plan is needed for this. |
| `PROMO_INVALID` | 422 | This promo code cannot be used. |
| `RATE_LIMITED` | 429 | Please wait a moment and try again. |
| `UNAUTHORIZED` | 401 | Please sign in again. |
| `UNAVAILABLE` | 503 | This service is temporarily unavailable. |
| `VALIDATION_ERROR` | 422 | Please correct the highlighted fields. |
| `WEAK_PASSWORD` | 422 | Please choose a stronger password. |

## Access, as the tables name it

- **open**: answered without a token.
- **open, checks what is sent**: no session is needed, and the request must carry its own
  proof (a password, a code, a refresh token, or the sender's signature); without it the
  answer is 401.
- **signed-in user**: 401 without a user's token. What the user may do there (a plan, a
  verified number, the owner of the listing) is decided by the route.
- **staff with the permission**: 401 without a staff session; a staff member who lacks the
  route's permission is answered 403 before the request is validated. Where the permission
  depends on what is asked (creating or editing an entry, suspending or banning a user), a
  staff member with none of them is refused before the request is read, and the exact one
  is checked as soon as the request is parsed. Super Admins have every permission.
- **staff**: 401 without a staff session. The route is for every staff member: their own
  account and signing out.

## Service: 2 routes

| Method | Path | Access | Idempotency-Key |
| --- | --- | --- | --- |
| GET | `/healthz` | open |  |
| GET | `/readyz` | open |  |

## App API (`/v1`): 99 routes

| Method | Path | Access | Idempotency-Key |
| --- | --- | --- | --- |
| POST | `/v1/account-deletion/confirm` | open |  |
| POST | `/v1/account-deletion/request` | open |  |
| POST | `/v1/auth/email/otp` | open |  |
| POST | `/v1/auth/email/verify` | open |  |
| POST | `/v1/auth/google` | open |  |
| POST | `/v1/auth/logout` | signed-in user |  |
| POST | `/v1/auth/password/login` | open, checks what is sent |  |
| POST | `/v1/auth/password/reset` | open |  |
| POST | `/v1/auth/password/signup` | open |  |
| POST | `/v1/auth/phone/otp` | open |  |
| POST | `/v1/auth/phone/verify` | open |  |
| POST | `/v1/auth/refresh` | open, checks what is sent |  |
| GET | `/v1/catalog/amenities` | open |  |
| GET | `/v1/catalog/categories` | open |  |
| POST | `/v1/challenge` | open |  |
| GET | `/v1/config` | open |  |
| GET | `/v1/help/faq` | open |  |
| GET | `/v1/kyc/return` | open |  |
| GET | `/v1/legal/{type}` | open |  |
| GET | `/v1/listings/search` | open |  |
| GET | `/v1/listings/search/count` | open |  |
| GET | `/v1/listings/{id}` | open |  |
| POST | `/v1/listings/{id}/reveal-number` | signed-in user |  |
| POST | `/v1/listings/{id}/reviews` | signed-in user |  |
| DELETE | `/v1/listings/{id}/reviews` | signed-in user |  |
| POST | `/v1/listings/{id}/tag` | signed-in user | required |
| DELETE | `/v1/listings/{id}/tag` | signed-in user |  |
| GET | `/v1/locations/pincodes/{pin}` | open |  |
| GET | `/v1/locations/regions` | open |  |
| GET | `/v1/locations/suggest` | open |  |
| GET | `/v1/me` | signed-in user |  |
| PATCH | `/v1/me` | signed-in user |  |
| DELETE | `/v1/me` | signed-in user |  |
| POST | `/v1/me/calling-number` | signed-in user |  |
| DELETE | `/v1/me/calling-number` | signed-in user |  |
| POST | `/v1/me/calling-number/confirm` | signed-in user |  |
| GET | `/v1/me/compare` | signed-in user |  |
| GET | `/v1/me/dashboard/analytics` | signed-in user |  |
| GET | `/v1/me/dashboard/leads` | signed-in user |  |
| GET | `/v1/me/dashboard/overview` | signed-in user |  |
| GET | `/v1/me/dashboard/reviews` | signed-in user |  |
| GET | `/v1/me/dashboard/tagged` | signed-in user |  |
| POST | `/v1/me/data-export` | signed-in user |  |
| GET | `/v1/me/declaration` | signed-in user |  |
| POST | `/v1/me/devices` | signed-in user |  |
| POST | `/v1/me/email/change` | signed-in user |  |
| POST | `/v1/me/email/change/confirm` | signed-in user |  |
| GET | `/v1/me/favourites` | signed-in user |  |
| POST | `/v1/me/favourites` | signed-in user |  |
| DELETE | `/v1/me/favourites` | signed-in user |  |
| GET | `/v1/me/invoices` | signed-in user |  |
| POST | `/v1/me/invoices/pdf` | signed-in user |  |
| GET | `/v1/me/kyc` | signed-in user |  |
| POST | `/v1/me/kyc` | signed-in user |  |
| POST | `/v1/me/kyc/check` | signed-in user |  |
| PATCH | `/v1/me/leads/{id}` | signed-in user |  |
| POST | `/v1/me/legal/accept` | signed-in user |  |
| GET | `/v1/me/listings` | signed-in user |  |
| POST | `/v1/me/listings` | signed-in user |  |
| GET | `/v1/me/listings/{id}` | signed-in user |  |
| PATCH | `/v1/me/listings/{id}` | signed-in user |  |
| DELETE | `/v1/me/listings/{id}` | signed-in user |  |
| POST | `/v1/me/listings/{id}/boost` | signed-in user | required |
| POST | `/v1/me/listings/{id}/confirm-available` | signed-in user |  |
| POST | `/v1/me/listings/{id}/declaration` | signed-in user | required |
| GET | `/v1/me/listings/{id}/documents` | signed-in user |  |
| POST | `/v1/me/listings/{id}/documents/upload-url` | signed-in user |  |
| POST | `/v1/me/listings/{id}/documents/{doc}/uploaded` | signed-in user |  |
| POST | `/v1/me/listings/{id}/photos/upload-urls` | signed-in user |  |
| GET | `/v1/me/notifications` | signed-in user |  |
| PATCH | `/v1/me/notifications` | signed-in user |  |
| GET | `/v1/me/recent-searches` | signed-in user |  |
| DELETE | `/v1/me/recent-searches` | signed-in user |  |
| GET | `/v1/me/recently-viewed` | signed-in user |  |
| GET | `/v1/me/saved-searches` | signed-in user |  |
| POST | `/v1/me/saved-searches` | signed-in user |  |
| DELETE | `/v1/me/saved-searches` | signed-in user |  |
| GET | `/v1/me/subscriptions` | signed-in user |  |
| PATCH | `/v1/me/subscriptions` | signed-in user |  |
| POST | `/v1/me/verify/whatsapp` | signed-in user |  |
| POST | `/v1/me/verify/whatsapp/confirm` | signed-in user |  |
| POST | `/v1/orders` | signed-in user | required |
| POST | `/v1/orders/{id}/confirm` | signed-in user |  |
| GET | `/v1/plans` | open |  |
| POST | `/v1/promo/validate` | signed-in user |  |
| GET | `/v1/public/sitemap` | open |  |
| GET | `/v1/public/sitemap/{page}` | open |  |
| POST | `/v1/reports` | signed-in user |  |
| POST | `/v1/reviews/{id}/reply` | signed-in user |  |
| GET | `/v1/search/helpers` | open |  |
| GET | `/v1/search/parse` | open |  |
| GET | `/v1/search/suggest` | open |  |
| GET | `/v1/support/categories` | open |  |
| GET | `/v1/support/tickets` | signed-in user |  |
| POST | `/v1/support/tickets` | signed-in user | required |
| POST | `/v1/support/tickets/{id}/messages` | signed-in user |  |
| POST | `/v1/webhooks/google-play` | open |  |
| POST | `/v1/webhooks/support-email` | open, checks what is sent |  |
| POST | `/v1/webhooks/{gateway}` | open, checks what is sent |  |

## Admin API (`/admin/v1`): 57 routes

| Method | Path | Access | Idempotency-Key |
| --- | --- | --- | --- |
| GET | `/admin/v1/audit` | staff with the permission |  |
| POST | `/admin/v1/auth/login` | open, checks what is sent |  |
| POST | `/admin/v1/auth/logout` | staff |  |
| POST | `/admin/v1/auth/refresh` | open, checks what is sent |  |
| POST | `/admin/v1/auth/totp` | open, checks what is sent |  |
| GET | `/admin/v1/content/faq` | staff with the permission |  |
| POST | `/admin/v1/content/faq` | staff with the permission |  |
| DELETE | `/admin/v1/content/faq/{id}` | staff with the permission |  |
| GET | `/admin/v1/content/legal` | staff with the permission |  |
| POST | `/admin/v1/content/legal` | staff with the permission |  |
| GET | `/admin/v1/content/localities` | staff with the permission |  |
| POST | `/admin/v1/content/localities` | staff with the permission |  |
| GET | `/admin/v1/content/place-requests` | staff with the permission |  |
| POST | `/admin/v1/content/place-requests/{id}` | staff with the permission |  |
| GET | `/admin/v1/content/reason-codes` | staff with the permission |  |
| POST | `/admin/v1/content/reason-codes` | staff with the permission |  |
| GET | `/admin/v1/content/ticket-categories` | staff with the permission |  |
| POST | `/admin/v1/content/ticket-categories` | staff with the permission |  |
| GET | `/admin/v1/content/word-lists/{kind}` | staff with the permission |  |
| POST | `/admin/v1/content/word-lists/{kind}` | staff with the permission |  |
| GET | `/admin/v1/costs` | staff with the permission |  |
| PUT | `/admin/v1/costs/{month}/{item}` | staff with the permission |  |
| GET | `/admin/v1/dashboard` | staff with the permission |  |
| GET | `/admin/v1/me` | staff |  |
| POST | `/admin/v1/me/password` | staff |  |
| POST | `/admin/v1/moderation/listings/{id}/duplicate` | staff with the permission |  |
| POST | `/admin/v1/moderation/listings/{id}/separate` | staff with the permission |  |
| GET | `/admin/v1/moderation/queue` | staff with the permission |  |
| GET | `/admin/v1/moderation/queue/{id}` | staff with the permission |  |
| POST | `/admin/v1/moderation/queue/{id}/decision` | staff with the permission |  |
| POST | `/admin/v1/moderation/queue/{id}/declaration-pdf` | staff with the permission |  |
| GET | `/admin/v1/payments/reconciliation` | staff with the permission |  |
| GET | `/admin/v1/prices` | staff with the permission |  |
| POST | `/admin/v1/prices/{code}` | staff with the permission |  |
| POST | `/admin/v1/prices/{code}/play-synced` | staff with the permission |  |
| POST | `/admin/v1/prices/{code}/providers` | staff with the permission |  |
| GET | `/admin/v1/promo` | staff with the permission |  |
| POST | `/admin/v1/promo` | staff with the permission |  |
| PATCH | `/admin/v1/promo/{code}` | staff with the permission |  |
| GET | `/admin/v1/refunds` | staff with the permission |  |
| POST | `/admin/v1/refunds/{id}/approve` | staff with the permission |  |
| GET | `/admin/v1/reports` | staff with the permission |  |
| POST | `/admin/v1/reports/{target}/{id}/decision` | staff with the permission |  |
| GET | `/admin/v1/reviews` | staff with the permission |  |
| POST | `/admin/v1/reviews/{id}/visibility` | staff with the permission |  |
| GET | `/admin/v1/search/zero-results` | staff with the permission |  |
| GET | `/admin/v1/security/flags` | staff with the permission |  |
| GET | `/admin/v1/settings` | staff with the permission |  |
| PATCH | `/admin/v1/settings/{key}` | staff with the permission |  |
| GET | `/admin/v1/staff` | staff with the permission |  |
| POST | `/admin/v1/staff` | staff with the permission |  |
| GET | `/admin/v1/tickets` | staff with the permission |  |
| POST | `/admin/v1/tickets/{id}/messages` | staff with the permission |  |
| GET | `/admin/v1/users` | staff with the permission |  |
| POST | `/admin/v1/users/{id}/data-export` | staff with the permission |  |
| POST | `/admin/v1/users/{id}/reset-sessions` | staff with the permission |  |
| POST | `/admin/v1/users/{id}/sanction` | staff with the permission |  |
