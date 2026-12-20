#!/usr/bin/env bash
# Zero-downtime deploy (AVAIL-02): migrate first (migrations are backward
# compatible), then replace the two API containers one at a time while Nginx
# sends traffic to the other, then the worker and the safety service.
#   BM_VERSION=1.2.0 ./ops/deploy.sh
set -euo pipefail
cd "$(dirname "$0")/.."
: "${BM_VERSION:?set BM_VERSION}"
export BM_VERSION
compose=(docker compose -f docker-compose.yml -f docker-compose.observability.yml)

wait_healthy() {
  local svc="$1"
  for _ in $(seq 1 60); do
    if "${compose[@]}" exec -T nginx wget -q -O /dev/null "http://${svc}:8080/readyz" 2>/dev/null; then
      return 0
    fi
    sleep 2
  done
  echo "${svc} did not become ready" >&2
  return 1
}

"${compose[@]}" run --rm migrate
for api in api1 api2; do
  "${compose[@]}" up -d --no-deps "${api}"
  wait_healthy "${api}"
  # Nginx resolved the upstream names when it loaded its configuration: a
  # replaced container may have a new address. Reload before the other API
  # is replaced, or both upstream addresses could be stale at once.
  "${compose[@]}" exec -T nginx nginx -s reload
done
"${compose[@]}" up -d --no-deps safety worker
echo "Deployed ${BM_VERSION}"
