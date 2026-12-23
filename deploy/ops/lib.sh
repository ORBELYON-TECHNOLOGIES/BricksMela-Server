#!/usr/bin/env bash
# Shared by the scripts in ops/ and by the bm command: where things are, how
# messages look, the one way Compose is called, the release history and the
# lock that keeps two deploys apart. It is sourced, never run:
#   . "$(dirname "$0")/lib.sh"
set -Eeuo pipefail

OPS_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DEPLOY_DIR="$(dirname "$OPS_DIR")"
REPO_DIR="$(dirname "$DEPLOY_DIR")"
SECRETS_DIR="$DEPLOY_DIR/secrets"
CERTS_DIR="$DEPLOY_DIR/certs"
ENV_FILE="$DEPLOY_DIR/bricksmela.env"
# What the server remembers between commands lives outside the repository.
STATE_DIR="${BM_STATE_DIR:-/var/lib/bricksmela}"
RELEASE_LOG="$STATE_DIR/releases.log"
POSTGRES_IMAGE="bricksmela-postgres:18-3.7"

# ---- Messages --------------------------------------------------------------

if [[ -t 1 ]]; then
  c_bold=$'\033[1m' c_green=$'\033[32m' c_yellow=$'\033[33m' c_red=$'\033[31m' c_off=$'\033[0m'
else
  c_bold='' c_green='' c_yellow='' c_red='' c_off=''
fi
step() { printf '%s==> %s%s\n' "$c_bold" "$*" "$c_off"; }
ok()   { printf '    %sok%s  %s\n' "$c_green" "$c_off" "$*"; }
warn() { printf '    %swarning%s  %s\n' "$c_yellow" "$c_off" "$*" >&2; }
die()  { printf '%serror%s  %s\n' "$c_red" "$c_off" "$*" >&2; exit 1; }

# A command that fails without a message of its own still says where.
trap 'printf "%sstopped%s  %s, line %s\n" "$c_red" "$c_off" "${BASH_SOURCE[0]##*/}" "$LINENO" >&2' ERR

# ---- Who runs it -----------------------------------------------------------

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

# ---- Versions --------------------------------------------------------------

valid_version() {
  [[ "$1" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$ ]] || die "\"$1\" is not a version: use numbers like 1.4.0"
}

# releases.log holds one line per deploy: time, version, source commit, result.
release_current() {
  [[ -f "$RELEASE_LOG" ]] || return 0
  awk '$4 == "deployed" { v = $2 } END { if (v != "") print v }' "$RELEASE_LOG"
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
# or before the first deploy the newest one built.
release_version() {
  local version
  version="$(release_current)"
  # Sorted here by build time: the order "docker image ls" prints in is not
  # the same in every Docker version.
  [[ -n "$version" ]] || version="$(docker image ls bricksmela-backend --format '{{.CreatedAt}}|{{.Tag}}' \
    | sort -r | awk -F'|' 'NR == 1 { print $2 }')"
  [[ -n "$version" ]] || die "no version is built yet: bm build <version>"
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

# ---- Compose ---------------------------------------------------------------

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

# ---- One at a time ---------------------------------------------------------

# Two deploys, or a deploy and a restore, must never run together. The lock
# is released by the kernel when the script ends, however it ends.
deploy_lock() {
  mkdir -p "$STATE_DIR"
  exec 9> "$STATE_DIR/deploy.lock"
  flock -n 9 || die "another deploy or maintenance command is running; try again when it has finished"
}
