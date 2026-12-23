#!/usr/bin/env bash
# Restore drill (DR-01: RPO under 5 minutes, RTO under 1 hour; OPERATIONS.md
# section 3). Run it on a separate drill server set up with provision.sh and
# the same secrets, never on the live server: it replaces the database with
# the backup. It restores, starts the stack, checks readiness and a real
# search, and reports the time taken and how recent the restored data is.
#
#   bm restore-drill --drill-server                               up to the latest WAL
#   bm restore-drill --drill-server "2026-12-01 10:30:00+05:30"   up to a point in time
#
# It runs only on a server that has been marked as a drill server, once,
# when that server is set up:
#
#   sudo mkdir -p /etc/bricksmela && sudo touch /etc/bricksmela/drill-server
#
# and never on a server that has a release in service.
#
# The version is the one of the checkout on the drill server, built there
# with "bm build", or the one named in BM_VERSION.
#
# The drill server holds the live secrets, so two things are switched off
# (docker-compose.drill.yml):
#   * WAL archiving. A restored cluster has the live cluster's identity; if it
#     archived, it would write a second timeline into the live backup
#     repository and a later real restore could follow the drill's history.
#   * The worker. It would act on the restored queue and data: send real
#     emails and WhatsApp messages, call the payment gateway, refund.
. "$(dirname "$0")/lib.sh"

DRILL_MARKER=/etc/bricksmela/drill-server

if [[ "${1:-}" != "--drill-server" ]]; then
  die "this replaces the server's database with the backup. On a drill server only:  bm restore-drill --drill-server [target time]"
fi
# The argument alone is one mistyped command away from the live database.
if [[ ! -f "$DRILL_MARKER" ]]; then
  die "this server is not marked as a drill server ($DRILL_MARKER is missing): nothing was touched. The file is made by hand when a drill server is set up (OPERATIONS.md, section 3), never on the live server"
fi
if [[ -n "$(release_current)" ]]; then
  die "this server has version $(release_current) in service: it is not a drill server, and nothing was touched"
fi
require_docker "$@"
deploy_lock

target="${2:-}"
BM_VERSION="${BM_VERSION:-$(release_version)}"
export BM_VERSION
cd "$DEPLOY_DIR"
drill=(docker compose -f docker-compose.yml -f docker-compose.drill.yml)
start=$(date +%s)
stage() { step "$* ($(( $(date +%s) - start ))s)"; }
sql() { "${drill[@]}" exec -T postgres psql -U bricksmela -d bricksmela -Atc "$1"; }

stage "Stopping the application"
"${drill[@]}" stop api1 api2 worker safety nginx || true
"${drill[@]}" stop postgres || true

stage "Emptying the database volume"
"${drill[@]}" rm -f postgres
# The volume is named after the Compose project (name: in docker-compose.yml),
# not this folder: find it by its Compose labels.
project=$(awk '/^name:/ { print $2; exit }' docker-compose.yml)
docker volume ls -q --filter "label=com.docker.compose.project=${project}" --filter "label=com.docker.compose.volume=pgdata" |
  while read -r volume; do docker volume rm "$volume"; done

stage "Restoring from the backup repository"
restore=(pgbackrest --stanza=bricksmela --delta --archive-mode=off)
if [[ -n "$target" ]]; then
  restore+=(--type=time "--target=${target}" --target-action=promote)
fi
# pgBackRest restores into the data folder, which the new volume does not
# have yet.
pgdata="$(sed -n 's/^pg1-path=//p' postgres/pgbackrest.conf | tail -n 1)"
[[ -n "$pgdata" ]] || die "pg1-path is not set in postgres/pgbackrest.conf"
"${drill[@]}" run --rm --no-deps -u postgres --entrypoint sh postgres -c "mkdir -p '$pgdata' && chmod 700 '$pgdata'"
"${drill[@]}" run --rm --no-deps -u postgres postgres "${restore[@]}" restore

stage "Starting the database"
"${drill[@]}" up -d postgres
for _ in $(seq 1 120); do
  if "${drill[@]}" exec -T postgres pg_isready -U bricksmela -d bricksmela > /dev/null 2>&1; then break; fi
  sleep 2
done
"${drill[@]}" exec -T postgres pg_isready -U bricksmela -d bricksmela

# PostgreSQL answers as soon as the restored files are consistent, while it
# is still replaying WAL. The restore is finished, and the data as recent as
# it will get, only when the replay has ended; the time is measured to there.
stage "Waiting for the WAL replay to end"
replayed=''
for _ in $(seq 1 1700); do
  if [[ "$(sql "SELECT pg_is_in_recovery()" 2> /dev/null || true)" == f ]]; then
    replayed=1
    break
  fi
  sleep 2
done
[[ -n "$replayed" ]] || die "PostgreSQL was still replaying WAL after almost an hour"

if [[ "$(sql "SHOW archive_mode")" != "off" ]]; then
  "${drill[@]}" stop postgres
  die "WAL archiving is on in the restored database: it was stopped before it could write to the live backup repository"
fi

stage "Starting the application (without the worker)"
"${drill[@]}" up -d redis api1 api2 safety nginx
for api in api1 api2; do
  ready=''
  for _ in $(seq 1 90); do
    if "${drill[@]}" exec -T nginx wget -q -O /dev/null "http://${api}:8080/readyz" 2> /dev/null; then
      ready=1
      break
    fi
    sleep 2
  done
  [[ -n "$ready" ]] || die "$api did not become ready"
done

stage "Checking a search and the restored data"
answer="$("${drill[@]}" exec -T nginx wget -q -O - "http://api1:8080/v1/locations/suggest?q=sa")"
[[ "$answer" == *'"items"'* ]] || die "the search did not answer as expected"
latest="$(sql "SELECT greatest((SELECT max(updated_at) FROM listing.listings), (SELECT max(created_at) FROM billing.orders), (SELECT max(at) FROM admin.audit_log))")"
listings="$(sql "SELECT count(*) FROM listing.listings")"

elapsed=$(( $(date +%s) - start ))
stage "Result"
echo "    Restore time: ${elapsed}s (RTO target 3600s)"
echo "    Latest restored change: ${latest:-none}; listings restored: ${listings}"
echo "    RPO: compare the latest restored change with the time the source stopped (target under 5 minutes)."
# An empty database "restores" quickly too: the drill passes only with data.
if [[ -z "$latest" || "${listings:-0}" -eq 0 ]]; then
  die "no listings or no recent change were restored: the backup is empty or the wrong one"
fi
[[ $elapsed -lt 3600 ]] || die "the restore took longer than the one-hour target"
ok "the drill passed"
