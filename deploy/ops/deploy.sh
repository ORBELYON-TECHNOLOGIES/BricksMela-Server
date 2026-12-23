#!/usr/bin/env bash
# Puts a version into service without downtime (AVAIL-02).
#
#   bm deploy 1.4.0      a version built with "bm build 1.4.0"
#   bm rollback          the version that was in service before this one
#
# What it does, in order:
#   1. Pre-flight check (ops/doctor.sh): nothing is touched if anything is missing.
#   2. Database migrations. They are backward compatible, so the version in
#      service keeps working on the new schema.
#   3. The two API instances, one at a time. Each must answer /readyz before
#      the other is replaced; Nginx serves from the other meanwhile.
#   4. The photo safety service, then the worker.
#   5. Nginx: started on the first deploy, checked on every deploy.
#
# If a new API instance does not become ready, the instances already replaced
# are put back on the previous version and the deploy ends with an error.
# Every container is started afresh, so it also reads secrets and settings
# that changed since the last deploy.
. "$(dirname "$0")/lib.sh"
require_docker "$@"

rollback=false
case "${1:-}" in
  --rollback)
    rollback=true
    version="$(release_previous)"
    [[ -n "$version" ]] || die "there is no earlier version to go back to"
    ;;
  "") die "usage: bm deploy <version>   |   bm rollback" ;;
  *) version="$1" ;;
esac
valid_version "$version"

bash "$OPS_DIR/doctor.sh" app "$version" --quiet || die "the pre-flight check failed: nothing was changed"
deploy_lock

previous="$(release_current)"
export BM_VERSION="$version"
started=$(date +%s)
step "Deploying $version (in service now: ${previous:-nothing})"

# Recreates one service on the version given and leaves the others alone.
replace() {
  BM_VERSION="$1" compose up -d --no-deps --force-recreate "$2"
}

# Nginx looked the API names up when it loaded its configuration, and a
# replaced container may have a new address: reload it after each one.
reload_nginx() {
  if service_running nginx; then compose exec -T nginx nginx -s reload; fi
}

# Puts the API instances given back on the previous version.
put_back() {
  local api
  [[ -n "$previous" && "$previous" != "$version" ]] || return 0
  step "Putting $previous back on: $*"
  for api in "$@"; do
    replace "$previous" "$api"
    wait_ready "$api" || warn "$api is not ready on $previous either: look at  bm logs $api"
    reload_nginx
  done
}

step "1/5 Database"
compose up -d --wait postgres redis
if $rollback; then
  # The schema stays as it is: it is newer than this version and compatible
  # with it. Undoing a migration is a separate, deliberate step (bm migrate down-to).
  ok "rollback: migrations are left as they are"
else
  compose run --rm migrate
  ok "migrations applied"
fi

step "2/5 API instances, one at a time"
replaced=()
for api in api1 api2; do
  replace "$version" "$api"
  replaced+=("$api")
  if ! wait_ready "$api"; then
    warn "$api did not become ready on $version; its last lines:"
    compose logs --no-log-prefix --tail 30 "$api" >&2 || true
    put_back "${replaced[@]}"
    release_record "$version" failed
    die "deploy of $version stopped: $api did not become ready"
  fi
  reload_nginx
  ok "$api is ready on $version"
done

step "3/5 Photo safety service"
compose up -d --no-deps --force-recreate --wait safety
ok "safety is healthy"

step "4/5 Worker"
replace "$version" worker
ok "worker started"

step "5/5 Nginx"
if service_running nginx; then
  compose exec -T nginx nginx -t
else
  compose up -d --no-deps nginx
fi
service_running nginx || die "Nginx is not running: look at  bm logs nginx"
ok "Nginx is serving"

release_record "$version" deployed
step "Deployed $version in $(( $(date +%s) - started ))s"
echo "    Check it:  bm status        Go back:  bm rollback"
