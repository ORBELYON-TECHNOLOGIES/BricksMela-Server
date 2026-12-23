#!/usr/bin/env bash
# One command from the newest code to a version in service.
#
#   bm release
#
# The version is the VERSION file at the top of the repository. It changes
# in a commit, never on the server: once a version is public, the commit
# that fixes something also raises the number.
#
# It is safe to run again: each step looks at what is there and does only
# what is missing. On a new server the first run stops at the pre-flight
# check and lists what only the owner can give (the backup buckets, provider
# keys, settings), each with its command; the next run carries on from there.
#
# What it does, in order:
#   1. Code        fetches the newest commit of the checked-out branch
#   2. Settings    the server's own secrets and the settings file, when missing
#   3. Pre-flight  nothing below starts while something is missing
#   4. Build       the images of this commit, unless they are built already
#   5. Database    PostgreSQL and Redis; proof that backups work, before the
#                  schema changes; the backup timers; on a new database the
#                  tables and the two restricted logins
#   6. Firewall    only Cloudflare reaches port 443, before Nginx first starts
#   7. Deploy      ops/deploy.sh: migrations, then each service in turn without
#                  downtime; a failed start puts the old version back
#   8. Monitoring  metrics, logs, traces and alerts
#   9. Clean up    images of versions that are neither in service nor the one
#                  before it
#
# A version in service is never given other code without being told to. When
# the commit that is checked out is built already, that build is used; when
# it is already in service, there is nothing to do.
#
#   bm release --same-version        puts the commit now checked out into
#                                    service under the number that is in
#                                    service already. For the time before
#                                    the version is public: "bm rollback"
#                                    cannot bring the replaced build back.
#   bm release --skip-backup-check   for an emergency fix while the backup
#                                    buckets cannot be reached
. "$(dirname "$0")/lib.sh"
require_docker "$@"

usage="usage: bm release [--same-version] [--skip-backup-check]"
same_version=false
skip_backup_check=false
for word in "$@"; do
  case "$word" in
    --same-version)      same_version=true ;;
    --skip-backup-check) skip_backup_check=true ;;
    *) die "$usage   (the version is the VERSION file of the checkout)" ;;
  esac
done

deploy_lock
export BM_IN_RELEASE=1
started=$(date +%s)

# Runs one step. A script that ends with an error has already said why.
run() { "$@" || exit 1; }
bm() { run bash "$DEPLOY_DIR/bm" "$@"; }
git_here() { git -c "safe.directory=$REPO_DIR" -C "$REPO_DIR" "$@"; }

# Says where things stand when the release ends early, whatever ended it.
finished=false
not_finished() {
  $finished && return 0
  local current
  current="$(release_current)"
  printf '\n%sThe release did not finish.%s In service: %s. Run it again when the cause above is fixed.\n' \
    "$c_red" "$c_off" "${current:-nothing}" >&2
}
trap not_finished EXIT

# 1. Code

step "Code"
before="$(repo_commit)"
update_code
commit="$(repo_commit)"
if [[ "$before" != "$commit" ]]; then
  ok "updated from $before to $commit; carrying on with the updated scripts"
  # These scripts changed with the code: start again with the new ones. The
  # lock stays held across the restart.
  exec bash "$0" "$@"
fi
ok "the checkout is at the newest commit, $commit"
[[ -z "$(git_here status --porcelain)" ]] ||
  die "the checkout has changes that are not committed (git status): a release is built from a commit"
# Root's copies of the scripts its timers run, and of the status report.
if [[ $EUID -eq 0 ]]; then
  refresh_root_scripts
elif ! root_scripts_current; then
  warn "the scripts root's timers run changed with the code: bm install"
fi

# 2. Settings

step "Secrets and settings"
# Both scripts create only what is missing, and belong to the admin user.
as_owner bash "$OPS_DIR/init-secrets.sh" > /dev/null
as_owner bash "$OPS_DIR/env.sh" init > /dev/null
ok "the server's own secrets and the settings file are in place"

# 3. Pre-flight

step "Pre-flight check"
bash "$OPS_DIR/doctor.sh" app --quiet --before-release ||
  die "give what is listed above, each with the command beside it, then run  bm release  again"

# 4. Build

step "Version"
version="$(source_version)"
built_from="$(image_commit "$version")"
in_service="$(release_current)"
in_service_from="$(release_current_commit)"
if [[ "$in_service" == "$version" && "$in_service_from" == "$commit" && "$built_from" == "$commit" ]]; then
  ok "version $version (commit $commit) is already in service: nothing to release"
  # A release that stopped after its deploy (monitoring could not be
  # started) is finished by running it again.
  if bash "$OPS_DIR/doctor.sh" monitoring --quiet > /dev/null 2>&1; then
    bm up monitoring
  fi
  finished=true
  echo "    To start it afresh after a secret or a setting changed:  bm deploy"
  exit 0
fi
export BM_VERSION="$version"
# The commit this number was last in service from. It counts whether or not
# the version is the one in service now: after "bm rollback" the number that
# was rolled back from has been public too, and so has the one rolled back to.
served_from="$(release_commit_of "$version")"
if [[ -n "$served_from" && "$served_from" != - && "$served_from" != "$commit" ]]; then
  # The code changed and the number did not. Asked before anything else, so
  # that an image built by hand ("bm build --replace") is held to it too.
  if ! $same_version; then
    if [[ "$in_service" == "$version" ]]; then
      warn "version $version is in service, built from commit $served_from; the checkout is at commit $commit"
    else
      warn "version $version was in service before, built from commit $served_from; the checkout is at commit $commit"
    fi
    echo "    A version that is public keeps its code. For a fix, raise the number in the" >&2
    echo "    VERSION file, commit, push, and run  bm release  again." >&2
    echo "    Before the version is public, this commit can take its place:" >&2
    echo "        bm release --same-version" >&2
    die "the code changed and the version did not"
  fi
  warn "commit $commit replaces commit $served_from as version $version: bm rollback cannot bring the replaced build back"
fi
if [[ "$built_from" == "$commit" ]]; then
  ok "version $version is already built from commit $commit"
elif [[ "$built_from" != - ]]; then
  if [[ -z "$served_from" ]]; then
    ok "version $version was built from commit $built_from and never put into service: building it from commit $commit"
  fi
  run bash "$OPS_DIR/build-images.sh" --replace
else
  ok "commit $commit is built as version $version"
  run bash "$OPS_DIR/build-images.sh"
fi

# 5. Database

bm up data

step "Backups"
if $skip_backup_check; then
  warn "the backup check was skipped (--skip-backup-check)"
elif bash "$OPS_DIR/backup.sh" check > /dev/null 2>&1; then
  ok "both buckets are reachable and WAL is archived"
else
  # A new server has no backup repository yet. Creating it runs the same
  # check, and shows the reason when the fault is something else.
  bash "$OPS_DIR/backup.sh" init ||
    die "backups do not work, so the schema was not changed (in an emergency: bm release --skip-backup-check)"
fi
if ! systemctl is-enabled --quiet bricksmela-backup-full.timer 2> /dev/null; then
  run bash "$OPS_DIR/backup.sh" schedule
fi

if [[ ! -s "$SECRETS_DIR/db_url" || ! -s "$SECRETS_DIR/db_monitor_password" ]]; then
  # A new database: the restricted roles exist only once the tables do.
  bm migrate
  run bash "$OPS_DIR/db-roles.sh"
fi

# 6. Firewall

step "Firewall"
run bash "$OPS_DIR/firewall-cloudflare.sh" ensure

# 7. Deploy

run bash "$OPS_DIR/deploy.sh" "$version"
# The version "bm rollback" goes back to: the one in service before this
# one. After a release under the same number that is still the earlier
# version, not this one.
previous="$(release_previous)"

# 8. Monitoring

if bash "$OPS_DIR/doctor.sh" monitoring --quiet > /dev/null 2>&1; then
  bm up monitoring
else
  step "Monitoring"
  warn "not started, so nobody is told when something fails:  bm doctor monitoring  shows what is missing"
fi

# 9. Clean up

step "Clean up"
# Kept: the version now in service and the one before it, for "bm rollback".
removed=0
for repository in bricksmela-backend bricksmela-safety; do
  for tag in $(docker image ls "$repository" --format '{{.Tag}}'); do
    [[ "$tag" == "$version" || "$tag" == "$previous" ]] && continue
    if docker image rm "$repository:$tag" > /dev/null 2>&1; then removed=$((removed + 1)); fi
  done
done
# A build that was replaced under its own number has no name left.
docker image prune --force --filter label=org.opencontainers.image.revision > /dev/null 2>&1 || true
# Build steps not used for a week; newer ones keep the next build fast.
docker builder prune --force --filter until=168h > /dev/null 2>&1 || true
kept="$version"
if [[ -n "$previous" && "$previous" != "$version" ]]; then kept="$version and $previous"; fi
ok "$removed old images removed; kept: $kept"

# Result

finished=true
step "Released $version (commit $commit) in $(( $(date +%s) - started ))s"
public_url="$(sed -n 's/^BM_PUBLIC_BASE_URL=//p' "$ENV_FILE" | tail -n 1)"
if curl -fsS -o /dev/null --max-time 15 "$public_url/healthz" 2> /dev/null; then
  ok "$public_url answers through Cloudflare"
else
  warn "$public_url/healthz did not answer from here. The services are up (bm status): check the DNS record and Cloudflare's SSL mode, Full (strict)"
fi
echo "    Check it:  bm status        Go back:  bm rollback"
