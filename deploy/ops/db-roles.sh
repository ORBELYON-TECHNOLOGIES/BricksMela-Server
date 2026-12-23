#!/usr/bin/env bash
# Gives the two restricted database roles their logins and writes their
# connection secrets. Run once, after the first "bm migrate".
#
#   bm db roles            gives a login to each role whose secret is missing
#   bm db roles --rotate   new passwords for both, and starts the services
#                          that use them afresh, one at a time
#
# bricksmela_app      the API and the worker. Migration 00020 creates it
#                     without a login: it reads and writes rows and owns
#                     nothing, so it cannot change the schema, empty a table
#                     or touch the ledger, the audit log or the migration
#                     history.                              -> secrets/db_url
# bricksmela_monitor  the metrics exporter: statistics only, no table of
#                     the application.         -> secrets/db_monitor_password
#
# The passwords are made here and never shown.
. "$(dirname "$0")/lib.sh"
require_docker "$@"

rotate=false
case "${1:-}" in
  "") ;;
  --rotate) rotate=true ;;
  *) die "usage: bm db roles [--rotate]" ;;
esac

# A role is given a login when its secret is missing, and on --rotate.
set_app=$rotate
set_monitor=$rotate
[[ -s "$SECRETS_DIR/db_url" ]] || set_app=true
[[ -s "$SECRETS_DIR/db_monitor_password" ]] || set_monitor=true
if ! $set_app && ! $set_monitor; then
  ok "both roles already have their logins (new passwords: bm db roles --rotate)"
  exit 0
fi
deploy_lock
service_running postgres || die "PostgreSQL is not running: bm up data"

psql_owner() {
  compose exec -T postgres psql -U bricksmela -d bricksmela -v ON_ERROR_STOP=1 --quiet --no-psqlrc "$@"
}

[[ "$(psql_owner -Atc "SELECT count(*) FROM pg_roles WHERE rolname = 'bricksmela_app'")" == 1 ]] ||
  die "the role bricksmela_app does not exist yet: run the migrations first (bm migrate)"

# write_secret <name> <value>: beside the target, then moved into place.
write_secret() {
  local tmp
  tmp="$(mktemp "$SECRETS_DIR/.$1.XXXXXX")"
  printf '%s' "$2" > "$tmp"
  chmod 444 "$tmp"
  own_like_deploy_dir "$tmp"
  mv -f "$tmp" "$SECRETS_DIR/$1"
}

# The statements go in on standard input, so the passwords never appear in a
# command line; they are hexadecimal, so they need no quoting.
if $set_app; then
  step "Setting the login of bricksmela_app"
  password="$(openssl rand -hex 24)"
  psql_owner <<SQL
ALTER ROLE bricksmela_app LOGIN PASSWORD '${password}';
SQL
  write_secret db_url "postgres://bricksmela_app:${password}@postgres:5432/bricksmela"
  ok "secrets/db_url written"
fi
if $set_monitor; then
  step "Setting the login of bricksmela_monitor"
  password="$(openssl rand -hex 24)"
  psql_owner <<SQL
DO \$\$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'bricksmela_monitor') THEN
    CREATE ROLE bricksmela_monitor LOGIN IN ROLE pg_monitor;
  END IF;
END
\$\$;
ALTER ROLE bricksmela_monitor LOGIN PASSWORD '${password}';
SQL
  # The exporter takes the password alone (DATA_SOURCE_PASS_FILE); the URL
  # this script wrote before is not read by anything.
  write_secret db_monitor_password "$password"
  rm -f "$SECRETS_DIR/db_monitor_url"
  ok "secrets/db_monitor_password written"
fi
unset password

# A service reads its password when it starts, so one that is running still
# holds the old one: its open connections go on working, and every new one
# would be refused. Each is started afresh here, one at a time. The second
# API instance answers while the first one starts, so the site stays up.
start_afresh() {
  local service="$1"
  service_running "$service" || return 0
  step "Starting $service afresh with the new password"
  compose up -d --no-deps --force-recreate "$service"
  case "$service" in
    api1|api2)
      wait_ready "$service" || die "$service did not become ready: bm logs $service"
      if service_running nginx; then compose exec -T nginx nginx -s reload; fi
      ;;
  esac
  ok "$service is running"
}
if $set_app; then
  for service in api1 api2 worker; do start_afresh "$service"; done
fi
if $set_monitor; then
  start_afresh postgres-exporter
fi
