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
#   bm backup check       proves both buckets are reachable and WAL is archived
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
#
# Every run of full, diff and monthly reports how it ended as a metric
# (/var/lib/bricksmela/metrics/backup.prom, read by node-exporter). The
# alerts BackupFailed and BackupOverdue (observability/alerts.yml) fire on it,
# so a backup that fails at night is not found out at the next restore.
. "$(dirname "$0")/lib.sh"

# Root's copy of this script is started by the timers, which tell it where
# the checkout is. Started by hand it would not know: it would look for the
# secrets in its own folder and write the timers for that folder.
if [[ "$OPS_DIR" == "$ROOT_OPS_DIR" && -z "${BM_DEPLOY_DIR:-}" ]]; then
  die "this is root's copy, which the timers start. Use the bm command of the checkout instead (bm backup info, bm backup schedule)"
fi

command="${1:-}"
pgbackrest() {
  compose exec -T -u postgres postgres pgbackrest --stanza=bricksmela "$@"
}

# Configure

configure() {
  refuse_root
  [[ -d "$SECRETS_DIR" ]] || die "deploy/secrets does not exist yet: bm secrets"
  local file="$SECRETS_DIR/pgbackrest.env" account daily_bucket monthly_bucket key secret daily_passphrase monthly_passphrase
  if [[ -s "$file" ]]; then
    die "secrets/pgbackrest.env already exists. Its two passphrases decrypt every backup made so far, so it is never overwritten; to change the R2 keys, edit the file."
  fi
  echo "Backups go to two R2 buckets. From the Cloudflare dashboard (R2) have ready:"
  echo "the account ID, the two bucket names and an API token with Object Read & Write on both."
  read -r -p "R2 account ID: " account
  read -r -p "Bucket for daily and weekly backups [bricksmela-backup]: " daily_bucket
  read -r -p "Bucket for monthly backups [bricksmela-backup-monthly]: " monthly_bucket
  read -r -p "R2 access key ID: " key
  read -r -s -p "R2 secret access key (nothing is shown): " secret
  echo
  [[ "$account" =~ ^[0-9a-f]{32}$ ]] || die "the account ID is 32 characters, 0-9 and a-f: nothing was written"
  [[ -n "$key" && -n "$secret" ]] || die "the access key ID and the secret are both needed: nothing was written"
  daily_passphrase="$(openssl rand -base64 48 | tr -d '\r\n')"
  monthly_passphrase="$(openssl rand -base64 48 | tr -d '\r\n')"
  umask 077
  cat > "$file" <<EOF
# Read by the PostgreSQL container (docker-compose.yml, env_file). The two
# CIPHER_PASS values decrypt the backups: without them no backup can be
# restored. Keep a copy off the server.
PGBACKREST_REPO1_S3_ENDPOINT=${account}.r2.cloudflarestorage.com
PGBACKREST_REPO1_S3_BUCKET=${daily_bucket:-bricksmela-backup}
PGBACKREST_REPO1_S3_KEY=${key}
PGBACKREST_REPO1_S3_KEY_SECRET=${secret}
PGBACKREST_REPO1_CIPHER_PASS=${daily_passphrase}
PGBACKREST_REPO2_S3_ENDPOINT=${account}.r2.cloudflarestorage.com
PGBACKREST_REPO2_S3_BUCKET=${monthly_bucket:-bricksmela-backup-monthly}
PGBACKREST_REPO2_S3_KEY=${key}
PGBACKREST_REPO2_S3_KEY_SECRET=${secret}
PGBACKREST_REPO2_CIPHER_PASS=${monthly_passphrase}
EOF
  chmod 600 "$file"
  ok "secrets/pgbackrest.env written"
  echo "    Copy this file off the server now, with the rest of deploy/secrets."
  echo "    Next:  bm up data   then   bm backup init"
}

# Schedule

unit_dir=/etc/systemd/system
# name | when (systemd calendar) | what it is
timers=(
  "full|Sun *-*-* 02:15:00 Asia/Kolkata|weekly full backup"
  "diff|Mon..Sat *-*-* 02:15:00 Asia/Kolkata|daily differential backup"
  "monthly|*-*-01 03:45:00 Asia/Kolkata|monthly full backup"
)

# Writes the unit files. The service starts root's copy of this script, not
# the one in the checkout (lib.sh, "Root's timers").
write_units() {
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
Environment="BM_DEPLOY_DIR=$DEPLOY_DIR"
ExecStart=/bin/bash $ROOT_OPS_DIR/backup.sh %i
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
}

schedule() {
  require_root "$@"
  local entry
  install_root_scripts
  write_units
  for entry in "${timers[@]}"; do
    systemctl enable --now "bricksmela-backup-${entry%%|*}.timer"
  done
  step "Backup schedule"
  systemctl list-timers 'bricksmela-backup-*' --no-pager
  echo "    Result of a run:  journalctl -u 'bricksmela-backup@*' --since today"
}

# Run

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
  # Not a result: the backup is still running.
  trap - EXIT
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

# Result of a run, for the alerts

# record_result <kind> <exit status> keeps how the last run of each kind
# ended and when one last finished, and writes them all as one metrics file
# (written whole and moved into place, so it is never read half written).
record_result() {
  local kind="$1" status="$2" state="$STATE_DIR/backup" each tmp
  [[ $EUID -eq 0 ]] || return 0
  mkdir -p "$state" "$METRICS_DIR"
  chmod 755 "$METRICS_DIR"
  if [[ "$status" -eq 0 ]]; then
    echo 1 > "$state/$kind.result"
    date +%s > "$state/$kind.finished"
  else
    echo 0 > "$state/$kind.result"
  fi
  tmp="$(mktemp "$METRICS_DIR/.backup.XXXXXX")"
  {
    echo '# HELP bm_backup_last_run_success Whether the last database backup of this kind finished (1) or failed (0).'
    echo '# TYPE bm_backup_last_run_success gauge'
    for each in full diff monthly; do
      if [[ -s "$state/$each.result" ]]; then
        echo "bm_backup_last_run_success{kind=\"$each\"} $(< "$state/$each.result")"
      fi
    done
    echo '# HELP bm_backup_last_success_timestamp_seconds When a database backup of this kind last finished, in Unix time.'
    echo '# TYPE bm_backup_last_success_timestamp_seconds gauge'
    for each in full diff monthly; do
      if [[ -s "$state/$each.finished" ]]; then
        echo "bm_backup_last_success_timestamp_seconds{kind=\"$each\"} $(< "$state/$each.finished")"
      fi
    done
  } > "$tmp"
  chmod 644 "$tmp"
  mv -f "$tmp" "$METRICS_DIR/backup.prom"
}

# Set at the very end of a backup run. The result is taken from it and not
# from the exit status: when a signal ends the script (the unit is stopped,
# the server shuts down, the SSH session drops), the status the EXIT trap
# sees is that of the last command that finished, which is 0.
backup_finished=false

run() {
  require_docker "$@"
  case "$command" in
    full|diff|monthly)
      # However the run ends (PostgreSQL not running, a bucket out of reach,
      # a failed archive check, a signal), the result is recorded.
      trap 'if $backup_finished; then record_result "$command" 0; else record_result "$command" 1; fi || true' EXIT
      ;;
  esac
  service_running postgres || die "PostgreSQL is not running: bm up data"
  case "$command" in
    init)
      step "Creating the backup repository"
      pgbackrest stanza-create
      pgbackrest check
      ok "PostgreSQL can reach both buckets and its WAL is being archived"
      hint "Next:  bm backup full   then   bm backup schedule"
      ;;
    full)    step "Full backup to bucket 1";         watched pgbackrest --repo=1 --type=full backup ;;
    diff)    step "Differential backup to bucket 1"; watched pgbackrest --repo=1 --type=diff backup ;;
    monthly) step "Full backup to bucket 2";         watched pgbackrest --repo=2 --type=full backup ;;
    info)    pgbackrest info; return 0 ;;
    check)
      pgbackrest check
      ok "PostgreSQL can reach both buckets and its WAL is being archived"
      return 0
      ;;
  esac
  if [[ "$command" != init ]]; then
    # Proves the archive still works after the backup.
    pgbackrest check
    ok "backup finished and the archive check passed"
  fi
  backup_finished=true
}

case "$command" in
  configure) configure ;;
  schedule) shift; schedule schedule "$@" ;;
  units)
    # Run by "bm install" and by every release: writes the unit files again
    # when the timers are installed, and nothing otherwise.
    require_root "$@"
    if [[ -f "$unit_dir/bricksmela-backup@.service" ]]; then write_units; fi
    ;;
  init|full|diff|monthly|info|check) run "$@" ;;
  *) die "usage: bm backup configure|init|full|diff|monthly|info|check|schedule" ;;
esac
