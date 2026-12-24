# BricksMela operations runbook (Stage A, one VPS)

This covers the operational requirements of the SRS: AVAIL-02, DR-01, OBS-01,
SEC-03, SEC-14, SEC-16, SEC-18 and SEC-19. Commands run on the VPS as the
admin user `bricksmela`, from `/opt/bricksmela/server/deploy`; Docker commands
and the scripts that call Docker need `sudo`. `SERVER.md` is the map of the
server: who can log in, what was set up and where every file lives.

## 1. First setup

`bm release` is the one command. It does every step a script can do, in the
right order, and stops with a list when something is missing that only the
owner can give. `bm doctor` shows the same list at any time, and every step
is also a task of its own (`bm help`).

1. **Operating system**, once, as root, one phase at a time (SEC-03):
   `./ops/provision.sh access`, then `ADMIN_KEY="ssh-ed25519 ..." ./ops/provision.sh admin`.
   Set the admin user's sudo password, log in as that user in a second session
   and check `sudo whoami`. Only then run `./ops/provision.sh lock-root`,
   `./ops/provision.sh tune` (reboot afterwards) and `./ops/provision.sh docker`.
   Clone this repository to `/opt/bricksmela/server` with a read-only deploy
   key, then `bash /opt/bricksmela/server/deploy/bm install`.
2. **`bm release`, first run.** It creates the secrets the server makes for
   itself and `bricksmela.env`, then stops at the pre-flight check and lists
   what is missing, each with its command:
   - `bm backup configure` asks for the R2 account ID, the two backup buckets
     and an R2 token, and makes the two passphrases that encrypt the backups.
   - `bm env set NAME VALUE` fills a setting; `bm env` shows them all.
   - `bm secret <name>` stores a provider key or certificate (`bm secret`
     lists the names). `cashfree_secret_key` is required: Cashfree takes
     payments. Code-ready providers (MSG91, Setu) keep their empty files
     until they are switched on. The TLS files for Nginx are `origin.pem` and
     `origin.key` (the Cloudflare origin certificate) and
     `cloudflare-origin-pull-ca.pem` (Authenticated Origin Pulls).
   - Put the operator's password list at `deploy/password-denylist.txt` (one
     password per line; an empty file is allowed). It is mounted read-only.
   - `bm alerts telegram` sets where alerts go and sends a test message. For
     email instead, fill in `observability/alertmanager.example.yml` and
     store it with `bm secret alertmanager.yml`. A release works without it
     and says that monitoring was not started.
3. **`bm release`, second run.** In this order:
   - It builds `bricksmela-backend`, `bricksmela-safety` and
     `bricksmela-postgres` from the checked-out commit. A version is built
     once; a fix gets the next number.
   - It starts PostgreSQL and Redis.
   - It creates the backup repository, proves that both buckets are reachable
     and that WAL is archived, and installs the backup timers.
   - It creates the tables, as the owner of the schema
     (`secrets/db_owner_url`), and gives the two restricted roles their
     logins (`secrets/db_url`, `secrets/db_monitor_password`).
   - It lets only Cloudflare's network reach port 443, before Nginx first
     starts, and keeps the address list fresh. Test from outside: the
     server's own address must not answer on 443; the site through Cloudflare
     must.
   - It deploys: the API, the worker, the safety service and Nginx.
   - It starts monitoring. Grafana (127.0.0.1:3000) and Jaeger
     (127.0.0.1:16686) go behind Cloudflare Access through a Cloudflare
     Tunnel. They are never exposed directly.
4. **Backups:** `bm backup full` makes the first full backup now instead of
   at night. `bm secrets export` writes the encrypted copy of the secrets,
   certificates and settings to keep off the server; export again whenever
   one of them changes.
5. **Data and accounts:** `bm pincodes <file.csv>` loads the India Post PIN
   code directory; `bm admin create <email> "<full name>"` creates a Super
   Admin and shows its temporary password and authenticator key once.
6. Deploy the support email worker (`deploy/support-email-worker`, SUP-02).
   Route support@ to it in Cloudflare Email Routing. Give it the same secret
   as `BM_SUPPORT_EMAIL_SECRET`, and a verified fallback address.

The database roles:

- The API and the worker connect as `bricksmela_app`, which migration 00020
  creates without a login: it reads and writes rows and owns nothing, so it
  cannot change the schema, empty a table, or touch the ledger, the signed
  declarations, the audit log or the migration history. The metrics exporter
  connects as `bricksmela_monitor`, which reads statistics only.
- Migrations must always run as the same owner role: tables it adds later
  are opened to `bricksmela_app` automatically (default privileges), and
  tables added by another role are not.
- The API and the worker log a warning at start when their database role is
  a superuser or owns tables, which means `db_url` still holds the owner's
  URL.
- The job queue rebuilds its indexes every night as `bricksmela_app` (it is
  given MAINTAIN on `river_job` only). If a rebuild is ever cut short it
  leaves an index named `..._ccnew`; the queue then logs that it cannot drop
  it. Drop it as the owner (`bm psql`): `DROP INDEX CONCURRENTLY <name>;`.

## 2. Deploys without downtime (AVAIL-02)

```
bm release           # the newest code: fetched, built and put into service
bm status            # check
```

The version is the `VERSION` file at the top of the repository: `1.0.0`. The
programs are built with it and the images are named after it, so what runs
always says which version it is. It changes in a commit, never on the
server:

- Until version 1.0.0 is public (the app in the Play Store, the server
  taking real users), every change is still 1.0.0. `bm release` builds it
  for the first deploy. Once 1.0.0 is in service, a later commit takes its
  place only with `bm release --same-version`, and `bm rollback` cannot
  bring the replaced build back.
- After that, the commit that fixes something also raises the number in
  `VERSION` (1.0.1, then 1.0.2), and plain `bm release` builds and deploys
  it. The version before stays on the server for `bm rollback`.

`bm release` is safe to run again: a commit that is already built is not
built twice, and a commit that is already in service is left alone. What it
does, in order (`ops/release.sh`):

1. It fetches the newest commit. A checkout with changes made by hand is
   refused: a release is built from a commit.
2. The pre-flight check runs before anything is built. If anything is
   missing, nothing is touched.
3. It builds the images, and proves that backups work before the schema
   changes. If the backup buckets cannot be reached, the release stops; for
   an emergency fix, `bm release --skip-backup-check`.
4. Migrations run next, and they must stay backward compatible: add first,
   remove only in a later release.
   - `migrate up` runs without a statement time limit, so a long index build
     is not cut off. A statement waits at most 15 seconds for a lock and then
     fails, so a schema change never queues traffic behind it. Run the
     release again if that happens.
5. Each API instance is replaced and checked on `/readyz` before the next one.
   Nginx keeps serving from the other, and is reloaded after each replacement
   so that it uses the new container's address.
6. Then the safety service and the worker are replaced. The worker must
   still be running ten seconds after its start.
7. Nginx is left running. A changed `nginx.conf` is tested first and then
   Nginx is started afresh, which interrupts connections for about a second.
8. If any service does not start, every service already replaced is put back
   on the previous version, the release ends with an error and the attempt
   is recorded as failed.
9. Monitoring is started, or started afresh when one of its configuration
   files changed. Images of versions older than the one in service and the
   one before it are removed.

- A container gets 45 seconds to finish its requests or jobs before Docker
  kills it (the API takes up to 20 seconds, the worker up to 30).
- Every container is started afresh. After a secret or a setting changed,
  `bm deploy` starts the version in service again so that it reads the new
  files.
- A release that changes PostgreSQL's or Redis's own definition in the
  Compose file restarts that service, which the API notices for a few
  seconds. Do those at a quiet hour.

Only one release, deploy, migration or restart runs at a time; a second is
refused. Every deploy is a line in `/var/lib/bricksmela/releases.log` (time,
version, commit, result), which `bm status` reads.

To roll back: `bm rollback` puts the previous version back in the same way.
The schema is not rolled back by that: migrations are backward compatible, so
the previous release runs on the newer schema. If a migration itself must be
undone, run `bm migrate down-to N` with the newer version still in service.
This drops what the later migrations added, and asks for the version twice.

## 3. Backups and restore (DR-01: RPO under 5 minutes, RTO under 1 hour)

- PostgreSQL archives WAL continuously to an encrypted R2 bucket.
  `archive_timeout=60` gives an RPO under 5 minutes.
- Full and differential backups: weekly full plus daily differentials in repo1
  (8 weekly fulls kept), and monthly fulls in repo2 (12 kept).
- R2 bucket locks: never lock a whole backup bucket. pgBackRest rewrites
  its small index files at every backup and removes backups and WAL past
  their retention, and a lock on everything refuses both: the backups would
  start to fail. A lock may cover the WAL archive alone, where each file is
  written once: the prefix `bricksmela/archive/bricksmela/18-` in the first
  bucket and `bricksmela-monthly/archive/bricksmela/18-` in the second, with
  an age of 14 days, well under the weeks pgBackRest keeps WAL. Such a lock
  keeps the last 14 days of WAL from being deleted or changed with a stolen
  key; it does not cover the backups themselves. This project has not tried
  it: after adding it, run `bm backup diff` and `bm backup check`, and see
  that the next night's backup reports success.
- `bm backup schedule` installs systemd timers (India time): full on Sunday
  02:15, differential Monday to Saturday 02:15, monthly on the 1st at 03:45.
  A run missed while the server was off is made up at the next start.
  `bm backup info` lists the backups; `journalctl -u 'bricksmela-backup@*'`
  shows each run.
- The alert `WalArchiveStale` fires when WAL has not been archived for 5 minutes.
- Every full, differential and monthly run reports how it ended
  (`/var/lib/bricksmela/metrics/backup.prom`, read by node-exporter). The
  alert `BackupFailed` fires when the last run of a kind failed,
  `BackupOverdue` when no nightly backup has finished for 26 hours, and
  `BackupNotReported` when no result has been reported at all for 26 hours
  (the timers are not installed). After the first update that brings these
  alerts, `BackupNotReported` stays quiet once the next nightly backup has run.
- The timers run as root and start root's own copy of the backup script, not
  the one in the checkout (SERVER.md, section 2).
- **Restore drill (every quarter, and before launch):**
  1. On a fresh VPS, run the `provision.sh` phases, clone the repository and
     restore the copy of the secrets: `bm secrets restore <file>`.
  2. Mark it as a drill server, once. The drill refuses to run without this
     file, and it must never exist on the live server:
     `sudo mkdir -p /etc/bricksmela && sudo touch /etc/bricksmela/drill-server`
  3. Build the images there: `bm build`. Do not run `bm release` on a drill
     server.
  4. Run `bm restore-drill --drill-server`, or with a target time
     (`"YYYY-MM-DD HH:MM:SS+05:30"`) to restore to that moment. It empties the
     database volume, restores from the backup repository, waits until the
     WAL replay has ended, starts the stack without the worker, and checks
     `/readyz` and a search.

  The script reports the restore time against the RTO and the latest
  restored change for the RPO.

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
  - over 5,000 goroutines in one process;
  - Redis down, and Redis above 80% of its memory limit (it refuses writes
    when full);
  - the node, PostgreSQL or Redis exporter down (its alerts cannot fire
    while it is);
  - a database backup that failed, is overdue, or has never reported
    (section 3).

  Alerts keep their state across a restart of the monitoring: a wait that
  had begun goes on where it was.
- **When the server itself stops,** none of these alerts can leave it. Two
  checks from outside cover that, and both need an account at an outside
  service of your choice:
  - a heartbeat check (period 5 minutes, grace 10 minutes). `bm alerts
    heartbeat` asks for its address. From then on the `Heartbeat` alert,
    which fires all the time on purpose, pings it every few minutes, and the
    outside service tells you when the pings stop: the server, vmalert or
    Alertmanager is down. Healthchecks is one open-source choice, hosted or
    on a machine of your own;
  - an uptime check of `https://api.bricksmela.com/healthz` every minute or
    five, which sees what a visitor sees, Cloudflare included.
- **Logs:** structured JSON with request IDs, shipped by Fluent Bit to
  VictoriaLogs and kept 30 days. Logs never contain OTPs, passwords, tokens,
  full phone numbers or payment secrets (SEC-12). Every line carries its
  service's name. To search them, open VictoriaLogs' own page,
  `127.0.0.1:9428/select/vmui`, the way Grafana is opened (an SSH tunnel or
  Cloudflare Access; it is never exposed directly), and filter by service,
  for example `attrs.com.docker.compose.service:api1 AND error`.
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
- Every image the server runs or builds from is pinned by tag and digest
  (the Compose files and the three Dockerfiles), and the safety image
  installs its Python packages by hash (`safety/requirements.txt`). What
  runs therefore changes only when the repository does. To update an image,
  change its tag and its digest together: `docker buildx imagetools inspect
  <name>:<tag>` prints the digest.
- Once a month, and when a security notice names one of them, check the
  pinned versions against their projects' releases, and run `govulncheck
  ./...` for the Go dependencies. Nothing does this automatically yet: the
  repository has no dependency-update bot and no image scan in CI.
- Grafana is on the last release of its 11.5 line, which gets no more
  fixes. It listens on the server only and is reached through a tunnel.
  Moving it to a current line needs a test run of the dashboards first.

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

Zoho email (ZeptoMail, which its console calls Zoho CPaaS): the token is the
API key of the agent the domain belongs to (Agents, the agent, SMTP/API).
`bm secret zeptomail_token` stores it, with or without the word
`Zoho-enczapikey` the console puts in front. The server sends to
`cpaas.zoho.in`, the host that page shows for an account in the India data
centre; `BM_MAIL_API_URL` replaces it when the page shows another host.
`bm mail test <address>` sends one email with what is stored and works
before the first release. When it fails it prints the provider's status and
error codes: 401 or `SERR_157` is a wrong token or a token of another agent,
a code on `from` is a sender address the agent may not use.

Connecting a service after the release: WhatsApp and the payment gateway
can wait, nothing else can. `bm env set BM_PROVIDERS_LATER whatsapp,payments`
names them, `bm doctor` then shows them as "later" and the release goes
ahead. Until they are connected:

- without WhatsApp nobody can verify a number, so nobody can post a listing
  or send interest; the app says that number verification is not available;
- without the payment gateway nobody can pay for a plan online; the app says
  that online payment is not available.

Sign-up, sign-in, search, listing pages, saved searches, email and push work
without them. To connect one, store its keys (`bm secret whatsapp_token`,
`bm env set BM_WHATSAPP_PHONE_NUMBER_ID` and `BM_WHATSAPP_TEMPLATE`; or
`bm secret cashfree_secret_key` and `bm env set BM_CASHFREE_APP_ID`), take
its name out of `BM_PROVIDERS_LATER` with `bm env set`, and run `bm deploy`.
`bm doctor` names a service that is connected and still listed, and the API
refuses to start with it, so the list never hides a working service. The API
and the worker log one warning per listed service at every start.

Razorpay, when it is switched on: set the account to capture payments
automatically (Account and Settings, Payment capture). The server counts a
payment only when Razorpay reports it captured. With manual capture every
payment would stay pending and Razorpay would return it to the buyer.

## 8. Secrets

- Secrets live as files in `deploy/secrets/` on the server and are never
  committed (`SERVER.md`, section 6). The copy kept off the server is
  made with `bm secrets export`: one file, AES-256 with a passphrase.
- Rotate them at least yearly, and after any staff change: `bm secret <name>`
  for a provider key, `bm db roles --rotate` for the database logins.
- After rotating a provider key, run `bm deploy` so that every container
  picks up the new file. `bm db roles --rotate` needs nothing after it: it
  starts the API instances (one at a time), the worker and the database
  exporter afresh itself.
- No password sits on a command line. Redis reads its own from
  `secrets/redis_acl`, which holds a SHA-256 hash of `redis_password`;
  `bm secrets` writes both.
- What a container may do is limited in the Compose files: the API, worker,
  safety service and every monitoring service run with no Linux privileges,
  and all but Grafana with a read-only file system. PostgreSQL, Redis and
  Nginx start as root to prepare their folders, then run as their own users,
  and none may gain a privilege afterwards.

## 9. Responsible disclosure (SEC-19)

- `https://bricksmela.com/.well-known/security.txt` names security@bricksmela.com.
- Acknowledge every report within 72 hours.

## 10. The check after every release: `bm check`

One command tests the code and the server and ends in a certificate. The
scripts are in `deploy/check`, one per part, each with its explanation at the
top; the program that asks the questions and grades the answers is
`cmd/check` (`internal/check`).

```
bm check              health, features, speed, security, code, load, certificate
bm check --quick      the same without the load part, fewer timing samples
bm check --full       tests under the race detector, more samples, 15 minute soak
bm check --skip load  the run without one part (may be repeated)
bm check code health  several parts, with a certificate of what ran
bm check speed        one part by itself (bm check help has every option)
bm check history      earlier runs and their scores
bm check certificate  the certificate of the latest run again
```

The parts run in that order on purpose: the server is looked at before it is
made to work. Health and speed are measured at rest; the tests and the load,
which keep the processor busy, come after them.

| Part | What it checks | Where it runs |
|---|---|---|
| `code` | gofmt, go vet, staticcheck, gosec, govulncheck, every unit and integration test | Containers of its own, with a throwaway PostgreSQL |
| `health` | Containers, restarts, memory kills, release in service, memory, disk, load, PostgreSQL, the open files Nginx may hold, Redis, backups, alerts, recorded uptime and errors | Reads the live server |
| `features` | Each of the API's 158 routes answers as specified; public data; refusals; odd requests; both instances agree | Asks the live API, signed in as nobody |
| `security` | TLS, headers, hidden paths, cross-site rules, forged tokens, hostile input, oversized requests | Asks the live API from outside |
| `speed` | The typical time of each address and the p95 and p99 of all of them together, through Cloudflare and on each instance; the API's own time against the specification's targets, first request, smoothness, packets the network made the server send twice | Asks the live API, one request at a time |
| `load` | The stages below | A copy of the stack with test data (`docker-compose.bench.yml`), removed afterwards |

The stages of the load part, in the order they run (`bm check load <stage>`
runs one of them):

| Stage | Kind of test | What it does | What it grades |
|---|---|---|---|
| `ramp` | Load, peak load and stress | The arrival rate rises in steps from 100 to 5,000 requests per second, with the mix of requests of real use, until the bench cannot hold a step | Errors and p95 at every step; the highest rate held (the capacity); the share of work on each instance. It also shows how busy the whole server's processors were at each step and which service stood at its own processor limit |
| `soak` | Endurance | A steady rate held for minutes (3, or 15 with `--full`) | Errors, answers that get slower, memory and goroutines that grow, restarts |
| `k6` | Second opinion | The soak's rate once more, sent by k6 (`k6-mix.js`) instead of the built-in generator | k6's own errors and p95, and whether the two tools agree. When they do not, the certificate says so and neither is taken for right |
| `crowd` | Concurrent users | 10,000 users online at the same time (`--users`), each on a connection of their own, asking, reading the answer for 3 to 7 seconds and asking again: about 2,000 requests per second from 10,000 open connections | Errors, p95 against 50 ms, users left without any answer, restarts |
| `spike` | Spike and recovery | From a quiet server straight to twice the capacity, with no ramp and no warm-up, and back | Requests left without any answer (a refusal with 503 is an answer), the speed of the answers given, restarts, and the seconds until the server is as fast as before |
| `failover` | Fault | One of the two API instances is killed under load and started again | Requests lost, and whether both instances take work afterwards |
| `limiter` | Abuse | One install asks 3,000 times in a row | It is slowed down, and the server does not fail while doing so |

Two load tools are used on purpose. The built-in generator
(`internal/loadtest`) sends at a fixed arrival rate and measures every
request from the moment it was due, so a server that falls behind cannot
hide it. k6 (Grafana k6, AGPL-3.0, run unchanged from its own image, pinned
by digest in `deploy/check/lib.sh`) shares no code with it. The first time
the stage runs, the server fetches the k6 image; when it cannot, the stage
is a remark on the certificate, not a silent gap.

Reading the load figures:

- An error is named for what it was: refused at once with 503 (the server
  said it was full, which is the right answer of a full server), left
  without an answer (a connection refused or reset, or no answer within 10
  seconds), or another server error. What the bench's API, Nginx, PostgreSQL
  and Redis logged during the run is kept in `load-bench.log` in the run's
  folder.
- The specification asks for 2,000 requests per second held and 5,000 as a
  peak (PERF-03), so a 5,000 step that is not held is a failed check. The
  line of that step says how busy the server's processors were, the load
  generator and the live services included, and the line under the ramp
  says which service stood still at its own limit (`cpus` in the Compose
  file). Near 100% busy, the machine is the limit, and the generator on it
  takes its part: the figure is a lower bound, and only a generator on a
  second machine measures the rest. With processor to spare, the service
  named is the limit.
- The searches of the load ask for rents the app can send: the filter's
  slider moves in steps of 1,000 rupees, so searches for the same place meet
  in the same amounts and the 10 minute cache of search results takes part
  as it does in use.
- The crowd is 10,000 people using the app at the same moment, not 10,000
  requests in the same instant: each person asks, reads and asks again.
  Visitors reach the live server through Cloudflare, which carries many of
  them on few connections; the bench is asked directly, one connection a
  user, which is the harder case.
- When the speed part reports packets sent a second time, the slow requests
  of that run are the network's: each such packet holds one request up by
  about 200 ms, between this server and Cloudflare, whatever the API does.

A route whose service is not connected on this server (WhatsApp or online
payment while they are in `BM_PROVIDERS_LATER`) or is switched off in
Settings answers 503 like any unavailable service. Monitoring counts those
answers under the status `off`, not `5xx`: they are a decision and not a
fault, raise no alert and take nothing from the error budget.

What keeps the live services safe during a run:

- The load never reaches them. It drives a copy, a Compose project of its
  own (`bricksmela-check`) that is named on every command, on a network with
  no way out, with a database of its own that is removed afterwards, however
  the run ends.
- The containers of the tests and of the bench have a quarter of a live
  container's processor weight, so the live services are served first, and
  they are the first the kernel stops if the server runs out of memory.
- The tests are not started with under 8 GB of memory free, and the bench not
  with under 14 GB, on a disk it could fill, on a busy server, or while the
  live API serves more than 25 requests per second.
- The live API is asked questions as a visitor who is not signed in: one
  request at a time, under the lowest value the API's limits can be set to.
  Nothing is signed in, created, changed or deleted.
- The checkout is not changed: the check image is built from it, and Git is
  only read.

What a run does leave behind in the live data, as any visitor would: the
listing pages it opens (about 25 a run, spread over up to 17 listings) count
as views, and its searches (about 60) count in the statistics of the places
searched. The health part runs `bm backup check`, which archives one segment
of the write-ahead log, as PostgreSQL does every minute by itself.

**The certificate** (`/var/lib/bricksmela/check/<run>/certificate.md`) scores
eight areas, each from 0 to 100, and weighs them into one score:

| Area | Weight |
|---|---|
| Correctness | 20 |
| Security | 15 |
| Speed | 15 |
| Capacity under load | 15 |
| Smoothness | 10 |
| Stability | 10 |
| Server health | 10 |
| Load balance and failover | 5 |

A check that passes earns its weight, one that needs attention half of it,
one that fails nothing; a check that could not be made counts on neither
side. The verdict is `CERTIFIED` (every area measured, nothing failed,
nothing needs attention, 90 or more), `CERTIFIED WITH REMARKS` (nothing
failed, 75 or more), `NOT CERTIFIED` (a check failed, or under 75) or
`INCOMPLETE` (an area was not measured, as in a `--quick` run). A part that
breaks down is booked as a failure, never as a pass, and so is a measurement
that could not be made where one was expected: a test run that was stopped
half way, a speed part that could time nothing, a part the server mostly
rate limited, a failover stage in which nothing was killed.

The command ends with 0 when no check failed and every part that was asked
for ran, with 1 when a check failed or a part broke down, and with 3 when no
check failed but a part was not run because the server was busy or short of
room at that moment. So it can gate a release: only 0 is a pass.

**The comparison with Google, Amazon and others** sets the server's
measurements beside targets those companies have published: Google's RAIL
response guidance and time-to-first-byte guidance, the example objective of
the Google SRE book, the response-time agreement of Amazon's Dynamo paper,
the uptime agreements of AWS, Google Cloud and Cloudflare, and the Apdex
standard. Each row names its source. They are published targets, not
measurements of those companies' systems, and the certificate lists what a
single server cannot have whatever it measures: several regions, automatic
failover to another machine, and capacity that grows by itself.

Reading a result:

- A failed check names what was measured and what was wanted. Fix it, then
  run that part again (`bm check <part>`) before the whole run.
- The load figures are a lower bound: the load generator runs on the same
  server and takes part of its processor. The steps the bench could not hold
  are failed checks, and the highest rate it held is on the certificate.
- Until listings exist on the live server, the checks that need one (a real
  search, listing details, their timings) are reported as not measured.
- `health` reports uptime and server errors from the monitoring history, so
  both need monitoring to have been running. A minute monitoring holds no
  record of counts as down.
- A route whose feature is switched off in Settings is left out and named in
  a remark: a setting is not a fault.
- The findings of every run are in `/var/lib/bricksmela/check/<run>/`. They
  belong to root and everyone on the server may read them.

## Load test against another server (PERF-01, PERF-03, PERF-04)

`bm check load` (section 10) is the load test of this server. The tool below
drives a server by its address, for a separate test server seeded with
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

