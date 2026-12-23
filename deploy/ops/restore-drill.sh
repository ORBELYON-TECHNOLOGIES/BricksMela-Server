#!/usr/bin/env bash
# Restore drill (DR-01: RPO under 5 minutes, RTO under 1 hour; OPERATIONS.md
# section 3). Run it on a separate drill VPS set up with provision.sh and the
# same secrets, never on the live server: it replaces the database with the
# backup. It restores, starts the stack, checks readiness and a real search,
# and reports the time taken and how recent the restored data is.
#
# The drill server holds the live secrets, so two things are switched off
# (docker-compose.drill.yml):
#   * WAL archiving. A restored cluster has the live cluster's identity; if it
#     archived, it would write a second timeline into the live backup
#     repository and a later real restore could follow the drill's history.
#   * The worker. It would act on the restored queue and data: send real
#     emails and WhatsApp messages, call the payment gateway, refund.
# Run it with sudo, naming the version whose images are built on the drill
# server (the Compose file needs one):
#   sudo BM_VERSION=1.4.0 ./ops/restore-drill.sh --drill-server      # latest WAL
#   sudo BM_VERSION=1.4.0 ./ops/restore-drill.sh --drill-server "2026-12-01 10:30:00+05:30"
set -euo pipefail
cd "$(dirname "$0")/.."
: "${BM_VERSION:?set BM_VERSION to the version built on this drill server}"
export BM_VERSION
if [[ "${1:-}" != "--drill-server" ]]; then
  echo "restore-drill.sh replaces this server's database with the backup." >&2
  echo "Run it only on a drill server: ./ops/restore-drill.sh --drill-server [target time]" >&2
  exit 2
fi
target="${2:-}"
compose=(docker compose -f docker-compose.yml -f docker-compose.drill.yml)
start=$(date +%s)
step() { printf '[%4ss] %s\n' "$(( $(date +%s) - start ))" "$*"; }

step "stopping the application"
"${compose[@]}" stop api1 api2 worker safety nginx || true
"${compose[@]}" stop postgres || true

step "emptying the database volume"
"${compose[@]}" rm -f postgres
# The volume is named after the Compose project (name: in docker-compose.yml),
# not this folder: find it by its Compose labels.
project=$(awk '/^name:/ { print $2; exit }' docker-compose.yml)
docker volume ls -q --filter "label=com.docker.compose.project=${project}" --filter "label=com.docker.compose.volume=pgdata" |
  while read -r volume; do docker volume rm "$volume"; done

step "restoring from the backup repository"
restore=(pgbackrest --stanza=bricksmela --delta --archive-mode=off)
if [[ -n "$target" ]]; then
  restore+=(--type=time "--target=${target}" --target-action=promote)
fi
"${compose[@]}" run --rm --no-deps -u postgres postgres "${restore[@]}" restore

step "starting the database"
"${compose[@]}" up -d postgres
for _ in $(seq 1 120); do
  if "${compose[@]}" exec -T postgres pg_isready -U bricksmela -d bricksmela >/dev/null 2>&1; then break; fi
  sleep 2
done
"${compose[@]}" exec -T postgres pg_isready -U bricksmela -d bricksmela

if [[ "$("${compose[@]}" exec -T postgres psql -U bricksmela -d bricksmela -Atc "SHOW archive_mode")" != "off" ]]; then
  echo "WAL archiving is on in the restored database: stopping it before it writes to the live backup repository" >&2
  "${compose[@]}" stop postgres
  exit 1
fi

step "starting the application (without the worker)"
"${compose[@]}" up -d redis api1 api2 safety nginx
for api in api1 api2; do
  ok=""
  for _ in $(seq 1 90); do
    if "${compose[@]}" exec -T nginx wget -q -O /dev/null "http://${api}:8080/readyz" 2>/dev/null; then ok=1; break; fi
    sleep 2
  done
  [[ -n "$ok" ]] || { echo "${api} did not become ready" >&2; exit 1; }
done

step "checking a search and the restored data"
"${compose[@]}" exec -T nginx wget -q -O - "http://api1:8080/v1/locations/suggest?q=sa" | grep -q '"items"'
latest=$("${compose[@]}" exec -T postgres psql -U bricksmela -d bricksmela -Atc \
  "SELECT greatest((SELECT max(updated_at) FROM listing.listings), (SELECT max(created_at) FROM billing.orders), (SELECT max(at) FROM admin.audit_log))")
listings=$("${compose[@]}" exec -T postgres psql -U bricksmela -d bricksmela -Atc "SELECT count(*) FROM listing.listings")

elapsed=$(( $(date +%s) - start ))
step "done"
echo "Restore time: ${elapsed}s (RTO target 3600s): $([[ $elapsed -lt 3600 ]] && echo PASS || echo FAIL)"
echo "Latest restored change: ${latest:-none}; listings restored: ${listings}"
echo "RPO: compare the latest restored change with the time the source stopped (target under 5 minutes)."
# An empty database "restores" quickly too: the drill passes only with data.
if [[ -z "${latest}" || "${listings:-0}" -eq 0 ]]; then
  echo "Restored data: FAIL (no listings or no recent change: the backup restored is empty or the wrong one)" >&2
  exit 1
fi
[[ $elapsed -lt 3600 ]]
