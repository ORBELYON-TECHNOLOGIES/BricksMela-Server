#!/usr/bin/env bash
# Scheduled backups (section 32.5), run by cron on the VPS as the deploy user:
#   15 2 * * 0     backup.sh full     # weekly full   -> repo1
#   15 2 * * 1-6   backup.sh diff     # daily diff    -> repo1
#   45 3 1 * *     backup.sh monthly  # monthly full  -> repo2
# WAL is archived continuously by PostgreSQL itself (archive_command).
set -euo pipefail
cd "$(dirname "$0")/.."
case "${1:-}" in
  full)    args=(--repo=1 --type=full) ;;
  diff)    args=(--repo=1 --type=diff) ;;
  monthly) args=(--repo=2 --type=full) ;;
  *) echo "usage: backup.sh full|diff|monthly" >&2; exit 2 ;;
esac
docker compose exec -T -u postgres postgres pgbackrest --stanza=bricksmela "${args[@]}" backup
docker compose exec -T -u postgres postgres pgbackrest --stanza=bricksmela check
