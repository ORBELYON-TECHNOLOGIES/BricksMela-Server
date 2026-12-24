# BricksMela backend

Go modular monolith for BricksMela (SRS v1.0.0, Part D): one API program, one
worker program and a migrate program, over PostgreSQL 18 + PostGIS and Redis 8.
It serves the two Flutter apps exactly as their API contracts expect
(`frontend/packages/bm_api` and `frontend/apps/bricksmela_admin/lib/api.dart`).

| Program | Path | Does |
| --- | --- | --- |
| API | `cmd/api` | `/v1` for the apps and website, `/admin/v1` for staff |
| Worker | `cmd/worker` | Background jobs on River: push, email, photo checks, auto-live, plan expiry and renewals, availability checks, saved-search alerts, exports, retention |
| Migrate | `cmd/migrate` | Schema migrations, creating the two Super Admins, importing the India Post PIN code directory |
| Check | `cmd/check` | The questions and the grading behind `bm check`: every route, security probes, timings, the load stages and the certificate (deploy/OPERATIONS.md, section 10) |
| Load test | `cmd/loadtest` | Drives a test server by its address with the mix of requests of real use |

## Layout

```
internal/
  platform/   config, errors, HTTP, auth tokens, crypto, Redis, settings, jobs, IST time
  providers/  Google (sign-in, App Check, service accounts), ZeptoMail, WhatsApp, FCM,
              Turnstile, Cloudflare R2, payments (Cashfree now; Razorpay adapter kept for later), Google Play
  domain/     listing model and rules (validation, strength, move-in cost, transitions)
  identity/   accounts, codes, passwords, Google, sessions, WhatsApp, profile, deletion, sanctions
  catalog/    app config, form lists, PIN codes, localities, the in-memory suggestion dictionary
  listing/    publisher listings, photos, declaration and submit, life cycle jobs
  moderation/ automatic checks, go-live modes, queue, decisions
  search/     read model, filters, 18 sorts, Best Match, snapshots, helpers, saved searches, alerts
  engagement/ details by entitlement, Show number, favourites, compare, Tag and leads, reviews,
              reports, dashboards
  billing/    plans, prices, promo codes, orders through any gateway and Play, entitlements,
              GST invoices (sent by email and WhatsApp), refunds, webhooks, expiry and
              reconciliation; see PAYMENTS.md for switching and adding gateways
  support/    FAQ, legal documents, tickets, Download my data
  admin/      staff sign-in with TOTP, permissions, audit, every staff screen
  app/        wiring, router, worker schedule, operator tasks, end-to-end tests
  loadtest/   the request mix and arrival-rate generator of the load tests, test data
  check/      "bm check": route list, live checks, load stages, scores, certificate
migrations/   reviewed, reversible SQL (goose)
deploy/       Docker Compose, Nginx, environment template, the bm command (ops/)
              and the check after every release (check/)
```

## Configuration

Everything comes from environment variables; secrets can be given as files
with `NAME_FILE` (Docker secrets). `deploy/bricksmela.env.example` lists every
setting. Production refuses to start with any required value missing.

Generate the three keys once and keep them in the secret store:

```bash
openssl rand -hex 32      # BM_TOKEN_SEED (rotating it signs everyone out)
openssl rand -base64 32   # BM_FIELD_KEY (encrypts phone numbers and TOTP keys)
openssl rand -base64 32   # BM_INDEX_KEY (keyed lookup hashes)
```

## Development on this PC (portable tools, nothing installed)

The Go 1.27.5 toolchain, PostgreSQL 18.4 and PostGIS 3.7 live in
`../.tools` (delete that folder to remove them). In Git Bash:

```bash
. ../.tools/env.sh
pg_ctl -D ../.tools/pgdata -l ../.tools/pgdata/server.log -w start
export BM_TEST_DATABASE_URL="postgres://postgres@127.0.0.1:54329/postgres"
go test ./... -count=1
```

The test server listens on 127.0.0.1 only. Redis in tests is an in-process
server. Stop PostgreSQL with `pg_ctl -D ../.tools/pgdata stop`.

To run the whole API on this PC: one database, `bricksmela`, holds every
table, the launch data and the India Post PIN directory.
`../.tools/dev.env` holds local-only keys and settings; never use them on a
server. `../.tools/devredis` is an in-memory stand-in for Redis on this PC.

```bash
. ../.tools/env.sh && . ../.tools/dev.env
pg_ctl -D ../.tools/pgdata -l ../.tools/pgdata/server.log -w start
../.tools/devredis/devredis.exe &        # Redis stand-in on 127.0.0.1:6380
go run ./cmd/api                         # API on http://127.0.0.1:8088
curl http://127.0.0.1:8088/v1/locations/pincodes/700091
```


Quality checks:

```bash
gofmt -l .
go vet ./...
staticcheck ./...
govulncheck ./...
```

Where the apps are: three tests (`TestAppAPIContract`, `TestAdminAppFixtures`,
`TestPublicAppFixtures`) read the apps' source. They find it in `../frontend`, or in
`../BricksMela-App` (`app/` and `admin/`) when the server and the apps are separate
repositories checked out side by side. Anywhere else, set `BM_APP_DIR` (the folder that
holds `packages/bm_api`) and `BM_ADMIN_DIR` (the folder that holds
`apps/bricksmela_admin`). With no app source they are skipped and say so.

API contract with the apps: `TestAppAPIContract` checks that every endpoint
the two apps call exists. `TestAdminAppFixtures` records the server's real
answers to every admin-app read in
`../frontend/apps/bricksmela_admin/test/fixtures/admin_api.json`, which the
admin app's `api_contract_test.dart` parses. If a field is renamed or
retyped, one side fails. After a deliberate API change, refresh the file and
update the app:

```bash
BM_WRITE_FIXTURES=1 go test ./internal/app -run TestAdminAppFixtures -count=1
```

## Operations

```bash
migrate up
migrate create-super-admin -email owner@example.com -name "Full Name"
migrate import-pincodes -file all_india_pincode.csv
```

`create-super-admin` prints a temporary password and the TOTP key once; at
most two Super Admins can exist.

`import-pincodes` loads the India Post directory: "All India Pincode Directory
till last month" from data.gov.in (CSV, updated monthly, Government Open Data
Licence - India; the website footer carries the required credit). Re-run it
each month with the new file:

- it replaces the directory in one transaction (offices updated, added, and
  removed when no longer listed); a failed import changes nothing;
- a file with fewer than half the current offices is refused (a truncated
  download); add `-force` only if that is really intended;
- PIN code centres use the median of the delivery offices (non-delivery
  offices are often misplaced in the source data), else of all offices;
  36 PIN codes have no coordinates and are searched by PIN code.

The file downloaded on 23 November 2026 has 165,627 rows: 165,601 offices, 19,586 PIN codes;
the import takes about 2 seconds.

Place names have two sources, both searchable in the smart search box:

- India Post, from day one: every post office as an "area" ("Koramangala VI
  Bk S.O" is offered as "Koramangala VI Bk", with its PIN code) and every
  district (a district search covers exactly its PIN codes). Head and sub
  offices rank before village branch offices of the same name. An office
  placed more than 15 km from its PIN code's centre uses that centre.
- Staff curation in the admin app (Content > Localities): localities, their
  cities and aliases such as old names ("Bangalore" for Bengaluru). Curated
  places always rank first and replace the India Post entry of the same name
  and PIN code; listings already live there are re-filed within seconds.

With the full directory the suggestion dictionary holds about 1.86 lakh
places (about 106 MB per API process, loaded in about 1 second); keystrokes
measured on it: p95 under 1 ms, p99 1.5 ms.

API reference: `API.md` lists every route, who may call it and which routes
need an `Idempotency-Key`. It is written from the running server by
`TestAPIReferenceIsCurrent`, which fails when the file and the server differ
(`BM_UPDATE_API_DOC=1 go test ./internal/app -run TestAPIReferenceIsCurrent`
writes it again).

Deploy (Stage A, one VPS): everything on the server is one command, `bm`
(`deploy/bm`; `bm help` lists the tasks).

```bash
bm release         # the newest code: fetched, built and put into service
bm status
```

The first setup of a server is in `deploy/OPERATIONS.md`, section 1;
`deploy/SERVER.md` is the map of the server and of the commands.

## Version

This code is version 1.0.0. The `VERSION` file is the only place the number
is written: the programs are built with it (`version.go`) and report it in
their logs and as `bm_build_info` on `/metrics`, and `bm release` names the
images after it. The number stays 1.0.0 until that version is public. After
that, the commit that fixes something also raises it (1.0.1, then 1.0.2);
`deploy/OPERATIONS.md`, section 2, has the steps.

## Before launch (needs the owner's accounts or decisions)

- Provider credentials: ZeptoMail, Meta WhatsApp template, Firebase (FCM and
  App Check), Google Play service account and products, Cashfree keys and
  webhooks (payments and subscriptions; tested in the Cashfree sandbox first),
  Cloudflare R2 buckets and CDN, Turnstile. Razorpay only after the move to
  the company (PAYMENTS.md).
- Invoices on WhatsApp: an approved Meta utility template with a document
  header, entered in Settings > Payments.
- GST settings in the admin app: GSTIN, SAC code, registered state and code.
- Store products in the admin app (Plan prices > Store products): the Google
  Play product ID of each plan (a Razorpay plan ID only after the move to
  Razorpay). After changing a price in
  the Play Console, mark it with "Mark Play price updated".
- Legal documents (terms, privacy, refund) published from the admin app
  (Content > Legal documents) after legal review; until then `/v1/legal/*`
  answers 404.
- New staff sign in with the emailed temporary password and must change it
  before anything else.
- India Post PIN code import and curated localities.
- The 100,000-password list file for `BM_PASSWORD_DENYLIST_FILE`.
- Load test against the targets of section 22 on the real server:
  `bm check load` (ramp, soak, k6, a crowd of 10,000 users, spike and
  recovery, failover and limiter; it drives a copy of the stack on the
  server, never the live services).
- Code-ready features stay switched off until their accounts exist:
  - SMS codes and SMS notifications: MSG91 auth key, plus DLT registration of
    the sender ID and templates;
  - WhatsApp notifications: approved Meta utility templates, entered per type in
    Settings > WhatsApp templates;
  - e-KYC: the Setu production agreement and credentials.
- Photo safety service: build `bricksmela-safety` from `backend/safety`; the
  image fetches the model and OCR data by SHA-256.
- Support email: deploy `deploy/support-email-worker` and route support@ to it.
- Monitoring, backups, deploys and incident response: follow
  `deploy/OPERATIONS.md`. Run the first restore drill before launch.
- GitHub: push protection, secret scanning and the CI in `.github/workflows`.
