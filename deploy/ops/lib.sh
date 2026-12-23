#!/usr/bin/env bash
# Shared by the scripts in ops/ and by the bm command: where things are, how
# messages look, the one way Compose is called, the release history and the
# lock that keeps two deploys apart. It is sourced, never run:
#   . "$(dirname "$0")/lib.sh"
set -Eeuo pipefail

OPS_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# Root's timers start copies of these scripts kept outside the checkout (see
# "Root's timers" below); their units say where the checkout is.
DEPLOY_DIR="${BM_DEPLOY_DIR:-$(dirname "$OPS_DIR")}"
REPO_DIR="$(dirname "$DEPLOY_DIR")"
SECRETS_DIR="$DEPLOY_DIR/secrets"
CERTS_DIR="$DEPLOY_DIR/certs"
ENV_FILE="$DEPLOY_DIR/bricksmela.env"
# What the server remembers between commands lives outside the repository.
STATE_DIR="${BM_STATE_DIR:-/var/lib/bricksmela}"
RELEASE_LOG="$STATE_DIR/releases.log"
# Results the scripts report as metrics; node-exporter reads the folder.
METRICS_DIR="$STATE_DIR/metrics"
POSTGRES_IMAGE="bricksmela-postgres:18-3.7"

# Messages

if [[ -t 1 ]]; then
  c_bold=$'\033[1m' c_green=$'\033[32m' c_yellow=$'\033[33m' c_red=$'\033[31m' c_off=$'\033[0m'
else
  c_bold='' c_green='' c_yellow='' c_red='' c_off=''
fi
step() { printf '%s==> %s%s\n' "$c_bold" "$*" "$c_off"; }
ok()   { printf '    %sok%s  %s\n' "$c_green" "$c_off" "$*"; }
warn() { printf '    %swarning%s  %s\n' "$c_yellow" "$c_off" "$*" >&2; }
die()  { printf '%serror%s  %s\n' "$c_red" "$c_off" "$*" >&2; exit 1; }
# The step to take next. "bm release" takes those steps itself, so a script
# it starts stays silent about them.
hint() { [[ -n "${BM_IN_RELEASE:-}" ]] || printf '    %s\n' "$*"; }

# A command that fails without a message of its own still says where.
trap 'printf "%sstopped%s  %s, line %s\n" "$c_red" "$c_off" "${BASH_SOURCE[0]##*/}" "$LINENO" >&2' ERR

# Who runs it

# Docker is for root only on the server (the admin user is not in the docker
# group, which would be root without a password). A script that needs Docker
# starts itself again with sudo.
require_docker() {
  if [[ $EUID -eq 0 ]] || docker info >/dev/null 2>&1; then return 0; fi
  exec sudo -- bash "$(readlink -f "$0")" "$@"
}

# For scripts that change the system itself (systemd units, firewall).
require_root() {
  [[ $EUID -eq 0 ]] && return 0
  exec sudo -- bash "$(readlink -f "$0")" "$@"
}

# Secrets and settings belong to the admin user, so those scripts refuse sudo.
refuse_root() {
  [[ $EUID -ne 0 ]] || die "run this without sudo: the files must belong to the admin user"
}

# A file root wrote inside the repository goes back to the repository's owner.
own_like_deploy_dir() {
  [[ $EUID -eq 0 ]] && chown --reference="$DEPLOY_DIR" "$@"
  return 0
}

# Runs a command as the owner of the checkout, also when root calls it. Git
# and the secrets belong to that user: GitHub knows its SSH key, and a file
# root left in the repository would block the next update.
as_owner() {
  local owner
  owner="$(stat -c %U "$REPO_DIR")"
  if [[ $EUID -eq 0 && "$owner" != root ]]; then
    sudo -u "$owner" -H -- "$@"
  else
    "$@"
  fi
}

# Root's timers

# The backup and firewall timers run as root, and the checkout belongs to the
# admin user. A timer that started a script from the checkout would hand root
# to whoever got into that account: at the next run, and without its sudo
# password. The timers therefore start copies that belong to root, kept
# outside the checkout, and the status report that sudo runs without a
# password is such a copy too. "bm install" and every release make them
# current.
ROOT_OPS_DIR=/usr/local/lib/bricksmela/ops
ROOT_SCRIPTS=(lib.sh backup.sh firewall-cloudflare.sh)
VERIFY_COMMAND=/usr/local/sbin/bm-verify

install_root_scripts() {
  local name
  [[ "$OPS_DIR" != "$ROOT_OPS_DIR" ]] || return 0
  install -d -m 755 -o root -g root "$(dirname "$ROOT_OPS_DIR")" "$ROOT_OPS_DIR"
  for name in "${ROOT_SCRIPTS[@]}"; do
    install -m 755 -o root -g root "$OPS_DIR/$name" "$ROOT_OPS_DIR/$name"
  done
  install -m 755 -o root -g root "$OPS_DIR/bm-verify.sh" "$VERIFY_COMMAND"
}

# Whether root's copies are the same as the scripts of the checkout.
root_scripts_current() {
  local name
  for name in "${ROOT_SCRIPTS[@]}"; do
    cmp -s "$OPS_DIR/$name" "$ROOT_OPS_DIR/$name" || return 1
  done
  cmp -s "$OPS_DIR/bm-verify.sh" "$VERIFY_COMMAND"
}

# Makes root's copies current and writes the installed timers again, so that
# one written before the copies existed starts a copy from now on.
refresh_root_scripts() {
  install_root_scripts
  # node-exporter reads this folder from its first start.
  install -d -m 755 "$STATE_DIR" "$METRICS_DIR"
  bash "$OPS_DIR/backup.sh" units
  bash "$OPS_DIR/firewall-cloudflare.sh" units
}

# Versions

# A version is three numbers, as in 1.0.0.
valid_version() {
  [[ "$1" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "\"$1\" is not a version: three numbers, as in 1.0.0"
}

# The version of the code that is checked out: the VERSION file at the top of
# the repository. The programs are built with the same file, so an image and
# the programs inside it carry one number. It changes in a commit, never on
# the server.
source_version() {
  local version=''
  if [[ -f "$REPO_DIR/VERSION" ]]; then
    version="$(tr -d '[:space:]' < "$REPO_DIR/VERSION")"
  fi
  [[ -n "$version" ]] || die "the VERSION file at the top of the repository is missing or empty"
  valid_version "$version"
  printf '%s\n' "$version"
}

# releases.log holds one line per deploy: time, version, source commit, result.
release_current() {
  [[ -f "$RELEASE_LOG" ]] || return 0
  awk '$4 == "deployed" { v = $2 } END { if (v != "") print v }' "$RELEASE_LOG"
}

# The commit the version in service was built from.
release_current_commit() {
  [[ -f "$RELEASE_LOG" ]] || return 0
  awk '$4 == "deployed" { c = $3 } END { if (c != "") print c }' "$RELEASE_LOG"
}

# The commit a version was last put into service from; nothing if it never
# was. A version that was replaced or rolled back from still counts: its
# number has been public.
release_commit_of() {
  [[ -f "$RELEASE_LOG" ]] || return 0
  awk -v version="$1" '$4 == "deployed" && $2 == version { c = $3 } END { if (c != "") print c }' "$RELEASE_LOG"
}

# The version that was in service before the current one.
release_previous() {
  [[ -f "$RELEASE_LOG" ]] || return 0
  awk '$4 == "deployed" && $2 != cur { prev = cur; cur = $2 } END { if (prev != "") print prev }' "$RELEASE_LOG"
}

release_record() {
  mkdir -p "$STATE_DIR"
  printf '%s %s %s %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$1" "$(image_commit "$1")" "$2" >> "$RELEASE_LOG"
}

# The version Compose is given when a command names none: the one in service,
# or before the first deploy the version of the checkout.
release_version() {
  local version
  version="$(release_current)"
  [[ -n "$version" ]] || version="$(source_version)"
  printf '%s\n' "$version"
}

# The commit an image was built from (build-images.sh writes it as a label).
image_commit() {
  local commit
  commit="$(docker image inspect "bricksmela-backend:$1" \
    --format '{{ index .Config.Labels "org.opencontainers.image.revision" }}' 2>/dev/null || true)"
  printf '%s\n' "${commit:--}"
}

# The commit that is checked out. Git refuses a repository owned by another
# user unless it is named as safe, and these scripts often run as root.
repo_commit() {
  git -c "safe.directory=$REPO_DIR" -C "$REPO_DIR" rev-parse --short=12 HEAD 2>/dev/null || echo unknown
}

# Fetches the newest commit of the checked-out branch. Only a fast-forward
# is accepted: a checkout that was changed on the server is never merged.
update_code() {
  as_owner git -C "$REPO_DIR" pull --ff-only --quiet
}

# Compose

# Every Compose call goes through here: both files, the right folder, and a
# version, which the Compose file demands even for "ps" or "logs".
compose() {
  [[ -f "$ENV_FILE" ]] || die "deploy/bricksmela.env is missing: bm env init"
  [[ -f "$SECRETS_DIR/pgbackrest.env" ]] || die "deploy/secrets/pgbackrest.env is missing: bm backup configure"
  local version="${BM_VERSION:-}"
  [[ -n "$version" ]] || version="$(release_version)"
  BM_VERSION="$version" docker compose --project-directory "$DEPLOY_DIR" \
    -f "$DEPLOY_DIR/docker-compose.yml" -f "$DEPLOY_DIR/docker-compose.observability.yml" "$@"
}

service_running() {
  [[ -n "$(compose ps --quiet --status running "$1" 2>/dev/null)" ]]
}

# The API image holds the program and nothing else, so readiness is asked
# from the Nginx image, which is on the same private network and has wget:
# the running Nginx when there is one, a throwaway container before that.
api_ready() {
  local url="http://$1:8080/readyz"
  if service_running nginx; then
    compose exec -T nginx wget -q -O /dev/null "$url" 2>/dev/null
  else
    compose run --rm --no-deps -T --entrypoint wget nginx -q -O /dev/null "$url" 2>/dev/null
  fi
}

# Waits up to two minutes for an API instance to answer /readyz.
wait_ready() {
  local service="$1" attempt
  for attempt in $(seq 1 60); do
    if api_ready "$service"; then return 0; fi
    sleep 2
  done
  return 1
}

# One at a time

# Two deploys, or a deploy and a restore, must never run together. The lock
# is released by the kernel when the script ends, however it ends. A script
# that holds it passes it on to the scripts it starts (bm release starts
# several), which then do not ask for it a second time.
deploy_lock() {
  [[ -z "${BM_LOCK_HELD:-}" ]] || return 0
  mkdir -p "$STATE_DIR"
  exec 9> "$STATE_DIR/deploy.lock"
  flock -n 9 || die "another deploy or maintenance command is running; try again when it has finished"
  export BM_LOCK_HELD=1
}
