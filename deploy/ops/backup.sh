#!/usr/bin/env bash
# Database backups with pgBackRest, encrypted, in two Cloudflare R2 buckets
# (DR-01; settings in postgres/pgbackrest.conf).
#
#   bm backup configure   asks for the R2 details, writes secrets/pgbackrest.env
#   bm backup init        creates the backup repository, once, after "bm up data"
#   bm backup full        full backup          -> bucket 1 (kept: 8)
#   bm backup diff        changes since it     -> bucket 1 (kept: 7)
#   bm backup monthly     full backup          -> bucket 2 (kept: 12)
#   bm backup info        what backups exist
#   bm backup schedule    installs the timers below; shows them when installed
#
# Between backups PostgreSQL itself sends every change (WAL) to both buckets,
# at least once a minute, so a restore loses under five minutes.
#
# Schedule, India time (systemd timers; a run missed while the server was off
# is made up at the next start):
#   Sunday 02:15            full
#   Monday-Saturday 02:15   diff
#   1st of the month 03:45  monthly
. "$(dirname "$0")/lib.sh"

command="${1:-}"
pgbackrest() {
  compose exec -T -u postgres postgres pgbackrest --stanza=bricksmela "$@"
}

# ---- configure -------------------------------------------------------------

configure() {
  refuse_root
  [[ -d "$SECRETS_DIR" ]] || die "deploy/secrets does not exist yet: bm secrets"
  local file="$SECRETS_DIR/pgbackrest.env" account bucket1 bucket2 key secret pass1 pass2
  if [[ -s "$file" ]]; then
    die "secrets/pgbackrest.env already exists. Its two passphrases decrypt every backup made so far, so it is never overwritten; to change the R2 keys, edit the file."
  fi
  echo "Backups go to two R2 buckets. From the Cloudflare dashboard (R2) have ready:"
  echo "the account ID, the two bucket names and an API token with Object Read & Write on both."
  read -r -p "R2 account ID: " account
  read -r -p "Bucket for daily and weekly backups [bricksmela-backup]: " bucket1
  read -r -p "Bucket for monthly backups [bricksmela-backup-monthly]: " bucket2
  read -r -p "R2 access key ID: " key
  read -r -s -p "R2 secret access key (nothing is shown): " secret
  echo
  [[ "$account" =~ ^[0-9a-f]{32}$ ]] || die "the account ID is 32 characters, 0-9 and a-f: nothing was written"
  [[ -n "$key" && -n "$secret" ]] || die "the access key ID and the secret are both needed: nothing was written"
  pass1="$(openssl rand -base64 48 | tr -d '\r\n')"
  pass2="$(openssl rand -base64 48 | tr -d '\r\n')"
  umask 077
  cat > "$file" <<EOF
# Read by the PostgreSQL container (docker-compose.yml, env_file). The two
# CIPHER_PASS values decrypt the backups: without them no backup can be
# restored. Keep a copy off the server.
PGBACKREST_REPO1_S3_ENDPOINT=${account}.r2.cloudflarestorage.com
PGBACKREST_REPO1_S3_BUCKET=${bucket1:-bricksmela-backup}
PGBACKREST_REPO1_S3_KEY=${key}
PGBACKREST_REPO1_S3_KEY_SECRET=${secret}
PGBACKREST_REPO1_CIPHER_PASS=${pass1}
PGBACKREST_REPO2_S3_ENDPOINT=${account}.r2.cloudflarestorage.com
PGBACKREST_REPO2_S3_BUCKET=${bucket2:-bricksmela-backup-monthly}
PGBACKREST_REPO2_S3_KEY=${key}
PGBACKREST_REPO2_S3_KEY_SECRET=${secret}
PGBACKREST_REPO2_CIPHER_PASS=${pass2}
EOF
  chmod 600 "$file"
  ok "secrets/pgbackrest.env written"
  echo "    Copy this file off the server now, with the rest of deploy/secrets."
  echo "    Next:  bm up data   then   bm backup init"
}

# ---- schedule --------------------------------------------------------------

unit_dir=/etc/systemd/system
# name | when (systemd calendar) | what it is
timers=(
  "full|Sun *-*-* 02:15:00 Asia/Kolkata|weekly full backup"
  "diff|Mon..Sat *-*-* 02:15:00 Asia/Kolkata|daily differential backup"
  "monthly|*-*-01 03:45:00 Asia/Kolkata|monthly full backup"
)

schedule() {
  require_root "$@"
  local entry name when what
  for entry in "${timers[@]}"; do
    IFS='|' read -r name when what <<< "$entry"
    systemd-analyze calendar "$when" >/dev/null || die "systemd does not accept the time \"$when\": nothing was installed"
  done
  cat > "$unit_dir/bricksmela-backup@.service" <<EOF
[Unit]
Description=BricksMela database backup (%i)
Requires=docker.service
After=docker.service

[Service]
Type=oneshot
ExecStart=/bin/bash $OPS_DIR/backup.sh %i
EOF
  for entry in "${timers[@]}"; do
    IFS='|' read -r name when what <<< "$entry"
    cat > "$unit_dir/bricksmela-backup-$name.timer" <<EOF
[Unit]
Description=BricksMela $what

[Timer]
OnCalendar=$when
Persistent=true
Unit=bricksmela-backup@$name.service

[Install]
WantedBy=timers.target
EOF
  done
  systemctl daemon-reload
  for entry in "${timers[@]}"; do
    systemctl enable --now "bricksmela-backup-${entry%%|*}.timer"
  done
  step "Backup schedule"
  systemctl list-timers 'bricksmela-backup-*' --no-pager
  echo "    Result of a run:  journalctl -u 'bricksmela-backup@*' --since today"
}

# ---- run -------------------------------------------------------------------

# pgBackRest prints a line when a stage ends and nothing in between, so on a
# terminal a line every 15 seconds shows that the backup is still working.
# The backup runs inside the PostgreSQL container: Ctrl-C ends this view of
# it, not the backup, and says so.
ticker=''
stop_ticker() {
  [[ -n "$ticker" ]] || return 0
  kill "$ticker" 2>/dev/null || true
  wait "$ticker" 2>/dev/null || true
  ticker=''
}
view_closed() {
  stop_ticker
  printf '\n    This view is closed. The backup carries on inside the container.\n'
  printf '    See whether it finished:  bm backup info\n'
  exit 130
}
watched() {
  local status=0 started=$SECONDS
  if [[ -t 1 ]]; then
    ( while sleep 15; do printf '    ... still working, %d s so far\n' "$((SECONDS - started))"; done ) &
    ticker=$!
    trap view_closed INT
  fi
  "$@" || status=$?
  stop_ticker
  trap - INT
  return "$status"
}

run() {
  require_docker "$@"
  service_running postgres || die "PostgreSQL is not running: bm up data"
  case "$command" in
    init)
      step "Creating the backup repository"
      pgbackrest stanza-create
      pgbackrest check
      ok "PostgreSQL can reach both buckets and its WAL is being archived"
      echo "    Next:  bm backup full   then   bm backup schedule"
      ;;
    full)    step "Full backup to bucket 1";         watched pgbackrest --repo=1 --type=full backup ;;
    diff)    step "Differential backup to bucket 1"; watched pgbackrest --repo=1 --type=diff backup ;;
    monthly) step "Full backup to bucket 2";         watched pgbackrest --repo=2 --type=full backup ;;
    info)    pgbackrest info; return 0 ;;
  esac
  if [[ "$command" != init ]]; then
    # Proves the archive still works after the backup.
    pgbackrest check
    ok "backup finished and the archive check passed"
  fi
}

case "$command" in
  configure) configure ;;
  schedule) shift; schedule schedule "$@" ;;
  init|full|diff|monthly|info) run "$@" ;;
  *) die "usage: bm backup configure|init|full|diff|monthly|info|schedule" ;;
esac
