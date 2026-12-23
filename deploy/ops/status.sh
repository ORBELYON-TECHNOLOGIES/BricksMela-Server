#!/usr/bin/env bash
# What is in service right now. It changes nothing.
#
#   bm status
. "$(dirname "$0")/lib.sh"
require_docker "$@"

step "Release"
current="$(release_current)"
if [[ -n "$current" ]]; then
  awk -v v="$current" '$4 == "deployed" && $2 == v { line = $0 } END { split(line, f, " "); printf "    in service  %s   since %s   commit %s\n", f[2], f[1], f[3] }' "$RELEASE_LOG"
  previous="$(release_previous)"
  echo "    before it   ${previous:-none}"
else
  echo "    nothing has been deployed yet"
fi
echo "    checkout    $(source_version)   commit $(repo_commit)"

step "Containers"
if [[ -f "$ENV_FILE" && -f "$SECRETS_DIR/pgbackrest.env" ]] && (release_version) >/dev/null 2>&1; then
  compose ps --all --format 'table {{.Service}}\t{{.State}}\t{{.Status}}\t{{.Image}}'
  step "API readiness"
  for api in api1 api2; do
    if ! service_running "$api"; then
      echo "    $api  not running"
    elif api_ready "$api"; then
      echo "    $api  ${c_green}ready${c_off}"
    else
      echo "    $api  ${c_red}not ready${c_off}   (bm logs $api)"
    fi
  done
else
  echo "    none yet: bm doctor shows what is missing"
fi

step "Server"
df -h --output=size,used,avail,pcent "$DEPLOY_DIR" | awk 'NR == 2 { printf "    disk    %s used of %s (%s), %s free\n", $2, $1, $4, $3 }'
awk '/^MemTotal:/ { total = $2 } /^MemAvailable:/ { avail = $2 }
  END { printf "    memory  %d MB used of %d MB\n", (total - avail) / 1024, total / 1024 }' /proc/meminfo
