# BricksMela operations runbook (Stage A, one VPS)

This covers the operational requirements of the SRS: AVAIL-02, DR-01, OBS-01,
SEC-03, SEC-14, SEC-16, SEC-18 and SEC-19. Commands run on the VPS as the
admin user `bricksmela`, from `/opt/bricksmela/server/deploy`; Docker commands
and the scripts that call Docker need `sudo`. `SERVER.md` is the map of the
server: who can log in, what was set up and where every file lives.

## 1. First setup

Every step is one `bm` task (`SERVER.md`, section 3). `bm doctor` shows at any
time what is ready and what is missing, with the command that fixes it.

1. **Operating system**, once, as root, one phase at a time (SEC-03):
   `./ops/provision.sh access`, then `ADMIN_KEY="ssh-ed25519 …" ./ops/provision.sh admin`.
   Set the admin user's sudo password, log in as that user in a second session
   and check `sudo whoami`. Only then run `./ops/provision.sh lock-root`,
   `./ops/provision.sh tune` (reboot afterwards) and `./ops/provision.sh docker`.
   Clone this repository to `/opt/bricksmela/server` with a read-only deploy
   key, then `bash /opt/bricksmela/server/deploy/bm install`.
2. **Secrets and settings.**
   - `bm secrets` creates the secrets the server makes for itself.
   - `bm env init` creates `bricksmela.env`; `bm env` shows it and
     `bm env set NAME VALUE` fills a setting.
   - `bm backup configure` asks for the R2 account ID, the two backup buckets
     and an R2 token, and makes the two passphrases that encrypt the backups.
   - Keep an encrypted copy of `deploy/secrets` off the server:
     `bm secrets export` writes one encrypted file to copy away. Export
     again whenever a secret, certificate or setting changes.
3. **Images:** `bm build x.y.z` builds `bricksmela-backend`,
   `bricksmela-safety` and `bricksmela-postgres` from the checked-out source.
   A version is built once; a fix gets the next number.
4. **Database.**
   - `bm up data` starts PostgreSQL and Redis.
   - `bm backup init` creates the backup repository. PostgreSQL archives its
     WAL from the first start, so do this straight away.
   - `bm migrate` creates the tables, as the owner of the schema
     (`secrets/db_owner_url`). It needs the database alone, no provider key.
   - `bm db roles` gives the two restricted roles their logins and writes
     `secrets/db_url` and `secrets/db_monitor_password`. The API and the worker
     connect as `bricksmela_app`, which migration 00020 creates without a
     login: it reads and writes rows and owns nothing, so it cannot change
     the schema, empty a table, or touch the ledger, the signed declarations,
     the audit log or the migration history. The metrics exporter connects as
     `bricksmela_monitor`, which reads statistics only.
   - Migrations must always run as the same owner role: tables it adds later
     are opened to `bricksmela_app` automatically (default privileges), and
     tables added by another role are not.
   - The API and the worker log a warning at start when their database role
     is a superuser or owns tables, which means `db_url` still holds the
     owner's URL.
   - The job queue rebuilds its indexes every night as `bricksmela_app`
     (it is given MAINTAIN on `river_job` only). If a rebuild is ever cut
     short it leaves an index named `…_ccnew`; the queue then logs that it
     cannot drop it. Drop it as the owner (`bm psql`):
     `DROP INDEX CONCURRENTLY <name>;`.
5. **Provider keys and certificates.** The owner stores each with
   `bm secret <name>` (`bm secret` lists the names), and fills the matching
   settings with `bm env set`.
   - `cashfree_secret_key` is required: Cashfree takes payments.
   - Code-ready providers (MSG91, Setu) keep their empty files until they are
     switched on.
   - The TLS files for Nginx are `origin.pem` and `origin.key` (the Cloudflare
     origin certificate) and `cloudflare-origin-pull-ca.pem` (Authenticated
     Origin Pulls).
   - Put the operator's password list at `deploy/password-denylist.txt` (one
     password per line; an empty file is allowed). It is mounted read-only.
6. **Start:** `bm deploy x.y.z` runs the pre-flight check and starts the API,
   the worker, the safety service and Nginx.
7. **Firewall:** `bm firewall apply` lets only Cloudflare's network reach
   port 443 and keeps its address list fresh. Test from outside: the server's
   own address must not answer on 443; the site through Cloudflare must.
8. **Monitoring:** `bm alerts telegram` sets where alerts go and sends a test
   message (for email instead, fill in `observability/alertmanager.example.yml`
   and store it with `bm secret alertmanager.yml`), then `bm up monitoring`.
   Until the first deploy the alerts `ApiDown` and `WorkerDown` fire: that is
   the proof that an alert reaches the phone.
   Grafana (127.0.0.1:3000) and Jaeger (127.0.0.1:16686) go behind Cloudflare
   Access through a Cloudflare Tunnel. They are never exposed directly.
9. **Backups:** `bm backup full`, then `bm backup schedule` installs the
   weekly, daily and monthly timers.
10. **Data and accounts:** `bm pincodes <file.csv>` loads the India Post PIN
    code directory; `bm admin create <email> "<full name>"` creates a Super
    Admin and shows its temporary password and authenticator key once.
11. Deploy the support email worker (`deploy/support-email-worker`, SUP-02).
    Route support@ to it in Cloudflare Email Routing. Give it the same secret
    as `BM_SUPPORT_EMAIL_SECRET`, and a verified fallback address.

## 2. Deploys without downtime (AVAIL-02)

```
bm update            # the latest code
bm build x.y.z       # its images
bm deploy x.y.z      # into service
bm status            # check
```

1. The pre-flight check runs first. If anything is missing, nothing is touched.
2. Migrations run next, and they must stay backward compatible: add first,
   remove only in a later release.
   - `migrate up` runs without a statement time limit, so a long index build
     is not cut off. A statement waits at most 15 seconds for a lock and then
     fails, so a schema change never queues traffic behind it. Run the
     deploy again if that happens.
3. Each API instance is replaced and checked on `/readyz` before the next one.
   Nginx keeps serving from the other, and is reloaded after each replacement
   so that it uses the new container's address.
   - If a new instance does not become ready within two minutes, the instances
     already replaced are put back on the previous version, the deploy ends
     with an error and the attempt is recorded as failed.
4. Then the safety service and the worker are replaced.
5. A container gets 45 seconds to finish its requests or jobs before Docker
   kills it (the API takes up to 20 seconds, the worker up to 30).
6. Every container is started afresh, so a deploy of the version already in
   service is how changed secrets and settings are picked up.

Only one deploy, migration or restart runs at a time; a second is refused.
Every deploy is a line in `/var/lib/bricksmela/releases.log` (time, version,
commit, result), which `bm status` reads.

To roll back: `bm rollback` puts the previous version back in the same way.
The schema is not rolled back by that: migrations are backward compatible, so
the previous release runs on the newer schema. If a migration itself must be
undone, run `bm migrate down-to N` with the newer version still in service.
This drops what the later migrations added, and asks for the version twice.

A change to `nginx.conf` is picked up by `bm restart nginx`, which interrupts
traffic for a few seconds.

## 3. Backups and restore (DR-01: RPO under 5 minutes, RTO under 1 hour)

- PostgreSQL archives WAL continuously to an encrypted R2 bucket.
  `archive_timeout=60` gives an RPO under 5 minutes.
- Full and differential backups: weekly full plus daily differentials in repo1
  (8 weekly fulls kept), and monthly fulls in repo2 (12 kept).
- Both buckets use an R2 bucket lock.
- `bm backup schedule` installs systemd timers (India time): full on Sunday
  02:15, differential Monday to Saturday 02:15, monthly on the 1st at 03:45.
  A run missed while the server was off is made up at the next start.
  `bm backup info` lists the backups; `journalctl -u 'bricksmela-backup@*'`
  shows each run.
- The alert `WalArchiveStale` fires when WAL has not been archived for 5 minutes.
- **Restore drill (every quarter, and before launch):**
  1. On a fresh VPS, run the `provision.sh` phases, clone the repository and
     restore the copy of the secrets: `bm secrets restore <file>`.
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

- Secrets live as files in `deploy/secrets/` on the server and are never
  committed (`SERVER.md`, section 6). The copy kept off the server is
  made with `bm secrets export`: one file, AES-256 with a passphrase.
- Rotate them at least yearly, and after any staff change: `bm secret <name>`
  for a provider key, `bm db roles --rotate` for the database logins.
- After rotating, run `bm deploy` with the version in service so that every
  container picks up the new files.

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

