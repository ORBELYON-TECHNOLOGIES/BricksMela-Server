#!/usr/bin/env bash
# Puts a version into service without downtime (AVAIL-02).
#
#   bm deploy            the version in service, started afresh; before the
#                        first deploy, the version of the checkout
#   bm deploy <version>  another version that is built
#   bm rollback          the version that was in service before this one
#
# "bm release" is the usual way in: it fetches the code, builds it and calls
# this script. Use "bm deploy" after a secret or a setting changed, so that
# every service reads the new files.
#
# What it does, in order:
#   1. Pre-flight check (ops/doctor.sh): nothing is touched if anything is missing.
#   2. Database migrations. They are backward compatible, so the version in
#      service keeps working on the new schema.
#   3. The two API instances, one at a time. Each must answer /readyz before
#      the other is replaced; Nginx serves from the other meanwhile.
#   4. The photo safety service, then the worker.
#   5. Nginx: started on the first deploy; started afresh only when its
#      configuration or its definition changed.
#
# If a step after the migrations fails, every service already replaced is
# put back on the version that was in service and the deploy ends with an
# error. Every container is started afresh, so it also reads secrets and
# settings that changed since the last deploy.
. "$(dirname "$0")/lib.sh"
require_docker "$@"

rollback=false
case "${1:-}" in
  --rollback)
    rollback=true
    version="$(release_previous)"
    [[ -n "$version" ]] || die "there is no earlier version to go back to"
    ;;
  "") version="$(release_version)" ;;
  -*) die "usage: bm deploy [version]   |   bm rollback" ;;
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

# Whether a service stays up: running ten seconds on, and not restarted in
# that time. A program that fails at start is restarted by Docker within a
# second or two, so it is caught here, not by an alert. Restarts from before
# (Nginx may have run for weeks) do not count against it.
steady() {
  local id before
  id="$(compose ps --quiet "$1" 2>/dev/null || true)"
  [[ -n "$id" ]] || return 1
  before="$(docker inspect --format '{{.RestartCount}}' "$id" 2>/dev/null || true)"
  sleep 10
  [[ "$(docker inspect --format '{{.State.Status}} {{.RestartCount}}' "$id" 2>/dev/null)" == "running $before" ]]
}

# Ends a deploy that failed after services were replaced: shows the last
# lines of the service at fault, puts every replaced service back on the
# version that was in service, records the failure and stops. The service
# replaced last goes back first: it is the one that failed, and while it is
# being put back the ones replaced before it are still serving. Going the
# other way would take down the API instance that works while the other one
# is still broken.
replaced=()
abort() {
  local reason="$1" service="${2:-}" each index
  warn "$reason"
  if [[ -n "$service" ]]; then
    compose logs --no-log-prefix --tail 30 "$service" >&2 || true
  fi
  if [[ -n "$previous" && "$previous" != "$version" && ${#replaced[@]} -gt 0 ]]; then
    step "Putting $previous back on: ${replaced[*]}"
    for ((index = ${#replaced[@]} - 1; index >= 0; index--)); do
      each="${replaced[index]}"
      replace "$previous" "$each" || warn "$each could not be started on $previous: bm logs $each"
      case "$each" in
        api1|api2)
          wait_ready "$each" || warn "$each is not ready on $previous either: bm logs $each"
          reload_nginx || true
          ;;
      esac
    done
  fi
  release_record "$version" failed
  die "deploy of $version stopped: $reason (in service: ${previous:-nothing})"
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
for api in api1 api2; do
  replaced+=("$api")
  replace "$version" "$api" || abort "$api could not be started on $version" "$api"
  wait_ready "$api" || abort "$api did not become ready on $version" "$api"
  reload_nginx || abort "Nginx could not be reloaded after $api" nginx
  ok "$api is ready on $version"
done

step "3/5 Photo safety service"
replaced+=(safety)
compose up -d --no-deps --force-recreate --wait safety || abort "the photo safety service did not become healthy" safety
ok "safety is healthy"

step "4/5 Worker"
replaced+=(worker)
replace "$version" worker || abort "the worker could not be started on $version" worker
steady worker || abort "the worker did not stay up on $version" worker
ok "worker is running"

step "5/5 Nginx"
# A container keeps the configuration file it was started with, so a changed
# nginx.conf takes effect only in a new container. The new file is tested
# first; starting Nginx afresh interrupts connections for about a second.
nginx_conf_changed() {
  local running wanted
  running="$(compose exec -T nginx sha256sum /etc/nginx/nginx.conf 2>/dev/null | cut -d' ' -f1 || true)"
  wanted="$(sha256sum "$DEPLOY_DIR/nginx.conf" | cut -d' ' -f1)"
  [[ "$running" != "$wanted" ]]
}
if ! service_running nginx; then
  compose up -d --no-deps nginx || abort "Nginx could not be started" nginx
elif nginx_conf_changed; then
  compose run --rm --no-deps -T nginx nginx -t || abort "the new nginx.conf is not valid: Nginx was left as it is"
  compose up -d --no-deps --force-recreate nginx || abort "Nginx could not be started with the new nginx.conf" nginx
  ok "Nginx started afresh with the new nginx.conf"
else
  # Recreated only when its definition in the Compose file changed.
  compose up -d --no-deps nginx || abort "Nginx could not be started" nginx
fi
steady nginx || abort "Nginx did not stay up" nginx
ok "Nginx is serving"

release_record "$version" deployed
step "Deployed $version in $(( $(date +%s) - started ))s"
hint "Check it:  bm status        Go back:  bm rollback"
