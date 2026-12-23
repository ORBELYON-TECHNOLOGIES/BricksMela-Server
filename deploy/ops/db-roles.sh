#!/usr/bin/env bash
# Gives the two restricted database roles their logins and writes their
# connection secrets. Run once, after the first "bm migrate".
#
#   bm db roles            does nothing when both secrets already exist
#   bm db roles --rotate   new passwords for both (then: bm deploy <version>)
#
# bricksmela_app      the API and the worker. Migration 00020 creates it
#                     without a login: it reads and writes rows and owns
#                     nothing, so it cannot change the schema, empty a table
#                     or touch the ledger, the audit log or the migration
#                     history.                              -> secrets/db_url
# bricksmela_monitor  the metrics exporter: statistics only, no table of
#                     the application.              -> secrets/db_monitor_url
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

if ! $rotate && [[ -s "$SECRETS_DIR/db_url" && -s "$SECRETS_DIR/db_monitor_url" ]]; then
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

step "Setting the logins of bricksmela_app and bricksmela_monitor"
app_password="$(openssl rand -hex 24)"
monitor_password="$(openssl rand -hex 24)"
# The statements go in on standard input, so the passwords never appear in a
# command line; they are hexadecimal, so they need no quoting.
psql_owner <<SQL
ALTER ROLE bricksmela_app LOGIN PASSWORD '${app_password}';
DO \$\$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'bricksmela_monitor') THEN
    CREATE ROLE bricksmela_monitor LOGIN IN ROLE pg_monitor;
  END IF;
END
\$\$;
ALTER ROLE bricksmela_monitor LOGIN PASSWORD '${monitor_password}';
SQL

# write_secret <name> <value>: beside the target, then moved into place.
write_secret() {
  local tmp
  tmp="$(mktemp "$SECRETS_DIR/.$1.XXXXXX")"
  printf '%s' "$2" > "$tmp"
  chmod 444 "$tmp"
  own_like_deploy_dir "$tmp"
  mv -f "$tmp" "$SECRETS_DIR/$1"
}
write_secret db_url "postgres://bricksmela_app:${app_password}@postgres:5432/bricksmela"
write_secret db_monitor_url "postgresql://bricksmela_monitor:${monitor_password}@postgres:5432/bricksmela?sslmode=disable"
unset app_password monitor_password

ok "secrets/db_url and secrets/db_monitor_url written"
if $rotate; then
  echo "    The running services still hold the old passwords: bm deploy $(release_current)"
fi
