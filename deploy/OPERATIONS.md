# BricksMela operations runbook (Stage A, one VPS)

This covers the operational requirements of the SRS: AVAIL-02, DR-01, OBS-01,
SEC-03, SEC-14, SEC-16, SEC-18 and SEC-19. Commands run on the VPS as the
`deploy` user, from `backend/deploy`.

## 1. First setup

1. Harden the server once: `sudo DEPLOY_KEY="ssh-ed25519 …" SSH_PORT=2222 ./ops/provision.sh`
   (SEC-03). Log in again as `deploy` on the new port before closing the root session.
2. Decrypt secrets (sops + age) into `deploy/secrets/`. Use one file per Docker
   secret, plus `pgbackrest.env` and `alertmanager.yml`. Code-ready providers
   (MSG91, Setu) get empty files until they are switched on.
   - `cashfree_secret_key` is required: Cashfree takes payments.
   - A secret file that is named and cannot be read stops the API and the
     worker at start, with the name of the file in the log.
   - Put the operator's password list at `deploy/password-denylist.txt` (one
     password per line; an empty file is allowed). It is mounted read-only.
3. Build the images: `bricksmela-backend`, `bricksmela-safety` (`backend/safety`)
   and `bricksmela-postgres` (`deploy/postgres`). CI builds, scans and signs
   them on `main`.
4. Start the database and run the migrations, as the owner of the schema
   (`secrets/db_owner_url`: `postgres://bricksmela:<db_password>@postgres:5432/bricksmela`):
   `BM_VERSION=x.y.z docker compose up -d postgres redis`, then
   `BM_VERSION=x.y.z docker compose run --rm migrate`.
5. Give the two other database roles their logins, once. The API and the
   worker connect as `bricksmela_app`, which migration 00020 creates without
   a login: it reads and writes rows and owns nothing, so it cannot change
   the schema, empty a table, or touch the ledger, the signed declarations,
   the audit log or the migration history. The metrics exporter connects as
   `bricksmela_monitor`, which reads statistics only.
   ```
   docker compose exec -it postgres psql -U bricksmela -d bricksmela
   ALTER ROLE bricksmela_app LOGIN;
   \password bricksmela_app
   CREATE ROLE bricksmela_monitor LOGIN IN ROLE pg_monitor;
   \password bricksmela_monitor
   ```
   Put the passwords in `secrets/db_url`
   (`postgres://bricksmela_app:<password>@postgres:5432/bricksmela`) and
   `secrets/db_monitor_url`
   (`postgresql://bricksmela_monitor:<password>@postgres:5432/bricksmela?sslmode=disable`).
   - Migrations must always run as the same owner role: tables it adds later
     are opened to `bricksmela_app` automatically (default privileges), and
     tables added by another role are not.
   - The API and the worker log a warning at start when their database role
     is a superuser or owns tables, which means `db_url` still holds the
     owner's URL.
   - The job queue rebuilds its indexes every night as `bricksmela_app`
     (it is given MAINTAIN on `river_job` only). If a rebuild is ever cut
     short it leaves an index named `…_ccnew`; the queue then logs that it
     cannot drop it. Drop it as the owner: `DROP INDEX CONCURRENTLY <name>;`.
6. Start everything:
   `BM_VERSION=x.y.z docker compose -f docker-compose.yml -f docker-compose.observability.yml up -d`.
7. Create the backup stanza once:
   `docker compose exec -u postgres postgres pgbackrest --stanza=bricksmela stanza-create`,
   then run `./ops/backup.sh full`.
8. Install the backup schedule with `crontab -e` (see the header of `ops/backup.sh`).
9. Deploy the support email worker (`deploy/support-email-worker`, SUP-02).
   Route support@ to it in Cloudflare Email Routing. Give it the same secret as
   `BM_SUPPORT_EMAIL_SECRET`, and a verified fallback address.
10. Put Grafana (127.0.0.1:3000) and Jaeger (127.0.0.1:16686) behind Cloudflare
   Access through a Cloudflare Tunnel. They are never exposed directly.

## 2. Deploys without downtime (AVAIL-02)

`BM_VERSION=x.y.z ./ops/deploy.sh`

1. Migrations run first, and they must stay backward compatible: add first,
   remove only in a later release.
   - `migrate up` runs without a statement time limit, so a long index build
     is not cut off. A statement waits at most 15 seconds for a lock and then
     fails, so a schema change never queues traffic behind it. Run the
     deploy again if that happens.
2. Each API instance is replaced and checked on `/readyz` before the next one.
   Nginx keeps serving from the other, and is reloaded after each replacement
   so that it uses the new container's address.
3. Then the worker and the safety service are replaced.
4. A container gets 45 seconds to finish its requests or jobs before Docker
   kills it (the API takes up to 20 seconds, the worker up to 30).

To roll back, run `./ops/deploy.sh` again with the previous `BM_VERSION`.
The schema is not rolled back by that: migrations are backward compatible, so
the previous release runs on the newer schema. If a migration itself must be
undone, run `docker compose run --rm migrate /app/migrate down-to -version N`
with the newer image. This drops what the later migrations added.

## 3. Backups and restore (DR-01: RPO under 5 minutes, RTO under 1 hour)

- PostgreSQL archives WAL continuously to an encrypted R2 bucket.
  `archive_timeout=60` gives an RPO under 5 minutes.
- Full and differential backups: weekly full plus daily differentials in repo1
  (8 weekly fulls kept), and monthly fulls in repo2 (12 kept).
- Both buckets use an R2 bucket lock.
- The alert `WalArchiveStale` fires when WAL has not been archived for 5 minutes.
- **Restore drill (every quarter, and before launch):**
  1. On a fresh VPS, run `provision.sh` and decrypt the secrets.
  2. Start only the `postgres` service with an empty volume.
  3. Run `docker compose exec -u postgres postgres pgbackrest --stanza=bricksmela --type=time "--target=YYYY-MM-DD HH:MM:SS+05:30" restore`.
     Without `--type`, it restores up to the latest WAL.
  4. Start the rest. Check `/readyz` and a search, and time the whole restore against the 1-hour RTO.

  Steps 2 to 4 are automated on the drill server by
  `./ops/restore-drill.sh --drill-server [target time]`, which reports the restore
  time against the RTO and the latest restored change for the RPO.

  The drill uses `docker-compose.drill.yml` on top of the main file:
  - PostgreSQL runs with WAL archiving off, and the script stops if it is on.
    A restored copy that archived would write a second history into the live
    backup repository.
  - The worker is not started. It would send real messages and call the
    payment gateway for the restored orders.
  - The drill fails when the restored database holds no listings.

  The script has not been run by this project yet: it needs Docker and a real
  backup. Run it once before launch.
- Photos and signatures live in R2, never on the VPS. The photo bucket has no
  versioning (MEDIA-05).

## 4. Monitoring (OBS-01)

- **Metrics:** each API instance and the worker serve `/metrics` on their
  internal port 6060, together with Go pprof. VictoriaMetrics scrapes them,
  plus the node, PostgreSQL and Redis exporters. Beside request counts and
  latency, each process reports:
  - `bm_db_pool_*`: pool size, connections in use and idle, and how often and
    how long queries waited for a connection;
  - `bm_jobs_*`: jobs waiting, running, retrying and given up, and the age of
    the oldest waiting job;
  - `bm_go_*`: goroutines, live heap, memory held, garbage collections.
- **Alerts** live in `observability/alerts.yml` and cover:
  - error rate above 0.1%;
  - search p95 above 60 ms;
  - an API instance down;
  - disk above 70%;
  - stale WAL archive;
  - PostgreSQL down;
  - the worker down;
  - a job waiting over 5 minutes to start;
  - jobs given up after their last attempt (`SELECT id, kind, errors[array_upper(errors, 1)] FROM river_job WHERE state = 'discarded'`);
  - queries waiting for a database connection;
  - over 5,000 goroutines in one process.
- **Logs:** structured JSON with request IDs, shipped by Fluent Bit to
  VictoriaLogs and kept 30 days. Logs never contain OTPs, passwords, tokens,
  full phone numbers or payment secrets (SEC-12).
- **Traces:** OpenTelemetry to Jaeger v2, kept 7 days. Tail sampling keeps
  every error, every request over 500 ms, and 10% of the rest. Spans carry
  routes only: no query strings, IP addresses or auth headers.
- **Weekly profile review:** `go tool pprof http://api1:6060/debug/pprof/profile?seconds=30`
  through an SSH tunnel.

## 5. Incident response (SEC-14)

1. **Detect.** An alert, an uptime monitor, a user report, or a report to security@.
2. **Contain.**
   - Revoke the affected credentials and rotate secrets.
   - Switch the affected feature off in the Super Admin settings.
   - Block abusive IPs in Cloudflare.
   - Preserve logs and traces: copy them out before their retention ends.
3. **Notify.**
   - Report cyber incidents covered by CERT-In's directions to CERT-In within
     6 hours of noticing them.
   - For a personal data breach, tell the Data Protection Board and the
     affected users as the DPDP rules require.
   - The grievance officer coordinates the user notices.
4. **Recover.** Restore from backup if needed (section 3) and deploy the fix.
5. **Review.** Within 7 days, write a blameless review: timeline, root cause,
   and actions with owners.

## 6. Patching (SEC-18)

- Critical security fixes are deployed within 48 hours; all other security
  fixes within 7 days.
- Ubuntu applies security updates automatically (unattended-upgrades).
- Renovate opens weekly dependency PRs, and vulnerability PRs at once.
- CI fails on critical image vulnerabilities (Trivy) and on known Go
  vulnerabilities in called code (govulncheck).

## 7. Provider accounts (SEC-16)

2-step login (authenticator app or passkey) is mandatory on all of these.
Their recovery codes are sealed with the emergency Super Admin credentials.

- Cloudflare
- Google: Play Console, Firebase and Cloud
- Razorpay
- Meta
- Zoho
- Bluehost
- GitHub
- MSG91
- Setu
- UptimeRobot
- the domain registrar

Check this list at every staff change.

## 8. Secrets

- Secrets are only stored encrypted (sops + age). They are decrypted into
  `deploy/secrets/` at deploy time and never committed.
- Rotate them at least yearly, and after any staff change.
- After rotating, run `./ops/deploy.sh` so that every container picks up the
  new files.

## 9. Responsible disclosure (SEC-19)

- `https://bricksmela.com/.well-known/security.txt` names security@bricksmela.com.
- Acknowledge every report within 72 hours.

## Load test (PERF-01, PERF-03, PERF-04)

Before launch and after every major change, on a test server seeded with
realistic data (never production). Every request comes from one machine, so
raise `rate.scrapePer5Minutes`, `rate.searchPerMinute`, `rate.suggestionsPerMinute`
and `rate.detailsPerMinute` there first, or run the tool from several machines:

```bash
go run ./cmd/loadtest -base https://staging-api.bricksmela.com/v1 -rate 2000 -duration 1h
go run ./cmd/loadtest -base https://staging-api.bricksmela.com/v1 -rate 5000 -duration 5m
```

It sends a realistic mix at a fixed arrival rate, measures each request from
the moment it was due, and exits with status 1 if a speed target, the 0.1%
error rate or the rate itself is missed. A release that fails is not shipped.
Past its capacity each API instance refuses the excess at once with 503 and
Retry-After (`BM_MAX_INFLIGHT`, default 64 per CPU) instead of queueing.

