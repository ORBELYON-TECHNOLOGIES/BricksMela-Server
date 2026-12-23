# Payments: Cashfree now, Razorpay later, Juspay in future

BricksMela takes plan payments two ways:

- **Online**, through one payment gateway: **Cashfree** while BricksMela is a
  sole proprietorship.
- **Google Play Billing**, where Google is the seller of record.

Exactly one gateway takes new online payments. There is no fallback, no
routing between gateways and no load balancing. If Cashfree cannot open a
payment, the buyer is told to try again later. Nothing is saved and nothing
is sent anywhere else.

| Stage                           | New online payments                     |
|---------------------------------|-----------------------------------------|
| Now: sole proprietorship        | Cashfree                                |
| Later: private limited company  | Razorpay                                |
| Enterprise                      | Juspay orchestration with Razorpay (not built) |

## Architecture

```
app / admin
   |
billing.Service      orders, confirmation, fulfilment, refunds, renewals, invoices
   |
payments.Gateways    the active gateway (BM_PAYMENT_GATEWAY) + every registered
   |                 adapter, for orders they already hold
payments.Gateway     Cashfree (active), Razorpay (registered, inactive)
   |
shared               billing.orders/payments/invoices, webhook_events (replay),
                     reconciliation job, duplicate-payment refunds, audit events
```

- Billing code never names a gateway. It calls one neutral interface
  (`payments.Gateway`).
- Each adapter keeps its gateway's API, signatures, field mappings and
  checkout details inside `internal/providers/payments/`.
- Each order stores the gateway that opened it (`gateway`) and the public
  checkout details (`checkout` jsonb).
- Confirmation, reconciliation, refunds, renewals and cancellation always go
  to the order's own gateway, never to "the active one".
- Google Play stays a separate adapter (`payments.Play`). Its purchases are
  verified differently and Google issues the receipt.

### Configuration: one place

| Variable                                   | Meaning |
|--------------------------------------------|---------|
| `BM_PAYMENT_GATEWAY`                       | `cashfree` (default) or `razorpay`. Anything else is refused at start-up in production. |
| `BM_CASHFREE_APP_ID`, `BM_CASHFREE_SECRET_KEY` | Required in production while Cashfree is active. |
| `BM_CASHFREE_BASE_URL`                     | Empty in production. The sandbox URL is refused in production. |
| `BM_RAZORPAY_*`                            | Required only when Razorpay is active. Keep them set while Razorpay still holds payments or subscriptions. |

Razorpay is never called for a new payment while Cashfree is active. The
adapter's checkout is never opened, and its keys are not needed.

## What Cashfree does here (API version 2026-01-01)

| Feature                        | How |
|--------------------------------|-----|
| One-time payment               | `POST /orders`. The app opens Cashfree's checkout with `payment_session_id`. |
| Auto-renew (subscription)      | `POST /subscriptions` with an inline PERIODIC plan: every `plan.days` days, at the plan's price, by UPI Autopay or card. The authorisation amount is the first period's price, so one checkout pays for it. Renewals are debited by Cashfree from `subscription_first_charge_time`. |
| Verification                   | The server asks Cashfree for the order's payments, or for the subscription's AUTH payment. The app's word is never trusted. |
| Webhooks                       | `/v1/webhooks/cashfree`, HMAC-SHA256 of timestamp + body. Payment success/failed/dropped, refund status, subscription auth, charge success/failed, status changed (cancelled/expired = ended), subscription refund status. |
| Refunds                        | Order payments: `/orders/{id}/refunds`. Subscription payments: `/subscriptions/{id}/refunds` by the merchant payment ID. Both look the refund reference up first, so a retry never refunds twice. |
| Cancellation (mandates)        | `POST /subscriptions/{id}/manage` with `CANCEL` when the user turns auto-renew off, when an auto-renew plan is refunded, and when a new mandate replaces the one the plan renewed by. |
| Reconciliation                 | Every 10 minutes, unpaid online orders (pending or failed) are re-checked at their gateway: up to 1,000 a run, the longest-unchecked first. An order under an hour old is re-checked after 5 minutes, an older one hourly. Subscription first payments are checked through the subscription. |
| Buyer details                  | Cashfree requires the buyer's phone. Online payment therefore needs a verified WhatsApp number. The server answers `NUMBER_NOT_VERIFIED`, and the app asks the buyer to verify, then retries once. |

Cashfree dashboard setup: point both the payment webhooks and the
subscription webhooks at `https://api.bricksmela.com/v1/webhooks/cashfree`.

## Moving from Cashfree to Razorpay (the company stage)

1. Create the Razorpay account under the company. Set `BM_RAZORPAY_KEY_ID`,
   `BM_RAZORPAY_KEY_SECRET` and `BM_RAZORPAY_WEBHOOK_SECRET`. Register
   `https://api.bricksmela.com/v1/webhooks/razorpay`.
2. For auto-renew, create a Razorpay plan per BricksMela plan, and enter its
   ID in admin > Prices > Razorpay plan ID. Without one, auto-renew is shown
   as unavailable for that plan; nothing falls back.
3. Make sure the released app lists `razorpay` in `onlineGateways`. The
   current app lists `cashfree` and `razorpay`.
4. Set `BM_PAYMENT_GATEWAY=razorpay` and restart. Every new payment now goes
   to Razorpay.
5. **Keep the Cashfree keys and webhooks.** Cashfree is still the gateway for
   what it already holds.
   - Orders made before the move are confirmed, reconciled and refunded at
     Cashfree.
   - Cashfree mandates keep renewing at Cashfree until they end or the user
     turns auto-renew off, which cancels them at Cashfree.
   - Mandates, tokens and saved cards are **not** migrated. A subscriber
     who should move must cancel and buy again.
6. Remove the Cashfree keys only after the last Cashfree mandate has ended
   and its refund window has passed.

The same steps, in reverse, cover going back to Cashfree.
`TestMoveToRazorpay` in `internal/app/gateways_e2e_test.go` checks this
behaviour.

## Juspay (enterprise stage): approach only

Nothing is built for Juspay, and there is no placeholder adapter. When it is
needed:

- Add `internal/providers/payments/juspay.go` implementing `Gateway`. It will
  call Juspay, which orchestrates Razorpay underneath.
- Add its keys to config, accept `juspay` in `BM_PAYMENT_GATEWAY`, register
  it in `internal/app/app.go`, and add a stand-in plus e2e tests.
- The billing service, webhooks route, reconciliation, refunds and invoices
  need no change.

## Adding a gateway adapter (checklist)

1. Implement `Gateway` in `internal/providers/payments/`:
   - `Name`, `Capabilities`, `Configured`.
   - `CreateOrder`, `CreateSubscription`: use our order ID as the gateway's
     idempotency reference.
   - `CancelSubscription`.
   - `Confirm`: verify any proof against the gateway.
   - `OrderPayments`.
   - `Refund`: idempotent by `Reference`; look it up first.
   - `Webhook`: verify the signature; give each event a stable `ID` and
     `At`.
   - Map errors to `ProviderError` / `ErrBadSignature` / `ErrUnsupported` /
     `ErrNotConfigured`.
2. Config keys and production checks; `deploy/bricksmela.env.example`.
3. Register it in `payments.NewGateways(...)` in `internal/app/app.go`.
4. A `<name>Fees` cost item (`internal/admin/costs.go`, admin
   `costItemLabel`).
5. A stand-in in `internal/apptest`, and e2e tests.
6. App: open its checkout in `apps/bricksmela/lib/payments.dart` and list it
   in `onlineGateways`.

## The app

- `apps/bricksmela/lib/payments.dart` (`StorePaymentGateway`) opens the
  checkout for `order.checkout.gateway`, using the official Cashfree SDK
  `flutter_cashfree_pg_sdk` (2.7.0+55, MIT):
  - **One-time payment:** `CFSessionBuilder` with `orderRef` and `session`,
    then `CFWebCheckoutPaymentBuilder`.
  - **Auto-renew:** `CFSubscriptionSessionBuilder` with `subscriptionRef` and
    `session`, then `CFSubscriptionPaymentBuilder`. Android enables this with
    the `cashfree_subscription_flow_enable` meta-data in
    `AndroidManifest.xml`.
  - When Cashfree's checkout finishes, the app confirms with no proof, and
    the server asks Cashfree. When the buyer closes it, the order stays
    pending until the server hears from Cashfree.
- The checkout opens in Cashfree's sandbox only when the server sends
  `checkout.sandbox`, which it does when it uses Cashfree's sandbox URL.
  Nothing about the environment is hard-coded in the app.
- The app lists `cashfree` and `razorpay` in `onlineGateways`, so the same
  build works after the move to Razorpay. The Razorpay SDK stays in the app.
- When the server answers `NUMBER_NOT_VERIFIED`, the plans screen opens
  WhatsApp verification and then tries the payment once more.
- The app holds no secret keys.

## Code removed in this change

- `payments.Router`, `Route`, `Need`, `NewRouter`, `Candidates`, `Names`:
  priority routing and fallback.
- The admin settings `payments.primaryGateway` and
  `payments.fallbackGateway`, and the billing `route()` / fallback note.
- The rule that production always needs Razorpay keys.

## Security properties (what the code enforces)

- **Server-side verification.** A plan starts only after the gateway reports
  the payment. Amount, currency, gateway and the gateway's order or
  subscription must match. A mismatch goes to reconciliation, never to
  fulfilment.
- **Signed webhooks.** Unsigned or forged events get 401. Events older than
  24 hours are ignored. Each event ID is processed once. Events may arrive
  in any order.
- **No duplicate charges or refunds.**
  - Orders are idempotent per `Idempotency-Key`.
  - Each gateway payment is recorded once.
  - A second payment for one order is refunded automatically. If the
    gateway refuses every attempt, the refund goes to the finance queue;
    approving it there refunds that one payment only. The order, its plan
    and its invoice stay as they are, and no credit note is issued.
  - Each refund has a stable reference (`dup_...`, `rf_...`), and one order can
    hold one refund per payment.
  - A promo code's total and per-user limits are checked again, under a
    lock, when the order is settled.
- **Webhooks are recorded after they are processed.** An event whose
  processing failed is not marked as seen, so the gateway's retry is
  processed. Processing the same event twice changes nothing.
- **Google Play.** A purchase must be for the product of the order it
  claims. Acknowledgement runs as a retried job, so a purchase is never
  left unacknowledged (Google refunds those after three days).
- **The ledger is insert-only.** The database refuses to change, remove or
  empty `billing.ledger` (migration `00017`).
- **No silent switching.** A payment never moves to another gateway.
- **Secrets** live only on the server. Card data is collected by the
  gateway's checkout, never by BricksMela.

These measures close the known attack paths in the payment flow. They do not
make the system attack-proof. Keep secrets rotated and access audited, run
the security review before launch, and test against the Cashfree sandbox.

## Invoices by email and WhatsApp

Every paid online order gets a GST tax invoice, and every approved refund
of an order gets a credit note. Invoices and credit notes are numbered
without gaps, each in its own series per financial year (migration `00016`).

- **Email:** always sent, with the PDF attached.
- **WhatsApp:** sent when Settings > Features > WhatsApp notifications is on
  and Settings > Payments > WhatsApp template for invoices names an approved
  Meta utility template.
  - The template needs a document header and the invoice number as its one
    body parameter.
  - Sent only to the verified number, and only while the user keeps those
    notifications on.

Sending runs as jobs queued with the invoice, once per channel.

## Migration `00015_payment_gateways`

- Old `razorpay`-channel orders become `online` with gateway `razorpay`.
- Play orders get `googlePlay`.
- Older app builds sending `channel: "razorpay"` are treated as apps that
  open Razorpay only. While Cashfree is active they are asked to update.
- Down is refused once any order belongs to another gateway.

The Cashfree-only change needed no new migration.

## Test results (this change, run 2026-12-13)

All against local stand-ins of the gateways; no real sandbox, no live money.

| Check | Result |
|---|---|
| Backend `go test ./...` with PostgreSQL 18.4 (database tests ran, app package 341 s) | 24/24 packages pass |
| Backend race detector `go test -race ./...` | 24/24 packages pass, no data races |
| `go vet`, `gofmt`, `staticcheck` | clean |
| `gosec` | clean (exit 0) |
| Migrations up, down to 0, up again, on a fresh database | pass (version 15) |
| Contract fixtures refreshed (`BM_WRITE_FIXTURES=1`) | app and admin fixtures now record Cashfree |
| `flutter analyze` (whole workspace) | no issues |
| Public app tests | 213 pass |
| Admin app tests | 37 pass |
| bm_api tests | 85 pass |
| bm_core tests | 8 pass |
| Website `node --test` | 8 pass |
| Android debug build with the Cashfree SDK | builds; merged manifest has `cashfree_subscription_flow_enable` |

Payment tests added or rewritten:

- `TestCashfreeOnly`: Razorpay receives no new payments, and an old
  Razorpay-only app is asked to update. A buyer without a number gets
  `NUMBER_NOT_VERIFIED`. The payment is verified at Cashfree and recorded
  once, and the invoice is emailed.
- `TestNoFallback`: while Cashfree is down, no order is stored and nothing
  goes to Razorpay.
- `TestCashfreeAutoRenew`: mandate, authorisation, renewal (replayed webhook
  counted once), failed renewal, subscription refund (retried once), cancel.
- `TestMoveToRazorpay`: after the move, new payments go to Razorpay, while
  Cashfree still renews, refunds and cancels what it holds.
- `TestCashfreeWebhooksAndRefunds`, `TestPaidAfterFailedAttempt`,
  `TestInvoiceOnWhatsApp`.
- `TestGateways` and the Cashfree subscription and webhook unit tests.
- App: an online payment refused with `NUMBER_NOT_VERIFIED` opens WhatsApp
  verification.
- Razorpay webhook, renewal and cancel tests now run with Razorpay as the
  active gateway, so the kept adapter stays covered.

## Limitations and readiness

- **No real Cashfree sandbox run yet.** No Cashfree credentials exist. All
  tests use a local stand-in written from Cashfree's documentation. Before
  launch, run the full flow in the Cashfree sandbox: one-time payment,
  mandate, renewal, failed renewal, refund, cancel and webhooks.
- **Authorisation as first payment is unconfirmed.** It is not confirmed
  from Cashfree's documentation that a non-refunded authorisation amount
  settles as a real payment. Auto-renew depends on this, so check it in the
  sandbox. If it does not hold, auto-renew must charge the first period
  separately.
- **A phone number is required.** Every online buyer needs a verified
  WhatsApp number. Google Play buyers do not.
- **Juspay** is not built (by design).
- **Razorpay** stays inactive. It is covered by tests but not re-checked in
  its sandbox.
- **Renewals are not reconciled.** A renewal charge is recorded from
  Cashfree's webhook only. If every delivery of that webhook is lost, the
  plan ends although the buyer was debited. A reconciliation pass over
  mandates needs the subscription payments API checked in the sandbox
  first, so it is not built.
- **An idempotency key is not tied to the request body.** A second request
  with the same key and a different body gets the first request's answer.
- **The admin refund list does not show why a refund is waiting.** A
  duplicate-payment refund looks like any other in the list. The reason is
  in `billing.refunds.reason`.
- **No live transactions** were made.
