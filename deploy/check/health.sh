#!/usr/bin/env bash
# bm check health: the state of the live server, as it is.
#
#   services      every container runs and is healthy; restarts; memory kills
#   release       what is in service is what is checked out
#   server        memory, swap, disk, load, processor taken by other tenants
#                 of the host, clock
#   PostgreSQL    connections, cache, long transactions, WAL archiving
#   Nginx         open files a worker may hold against its connections
#   Redis         memory, refused connections, keys pushed out
#   backups       both buckets reachable, age of the newest backup, timers
#   monitoring    alerts that are firing, errors and uptime it recorded,
#                 the outside heartbeat
#
# Everything is asked from the running containers and from /proc. Nothing is
# started, stopped or changed. One check writes: "bm backup check" proves
# that the write-ahead log reaches both backup buckets by archiving one
# segment of it, which PostgreSQL does every minute by itself.
. "$(dirname "$(readlink -f "$0")")/lib.sh"
as_root "$@"
[[ $# -eq 0 ]] || die "usage: bm check health"
open_run
part=health
: > "$RUN_DIR/$part.tsv"
require_service

APP_SERVICES=(api1 api2 worker safety nginx postgres redis)
MONITORING_SERVICES=(victoriametrics vmalert alertmanager victorialogs fluent-bit grafana jaeger node-exporter postgres-exporter redis-exporter)

container() { compose ps --quiet "$1" 2> /dev/null | head -n 1 || true; }
inspect() { docker inspect --format "$2" "$1" 2> /dev/null || true; }

step "Services"
# Running, and healthy where the service defines a health check.
count_healthy() {
  local service id state health bad=()
  healthy=0
  for service in "$@"; do
    id="$(container "$service")"
    state="$(inspect "$id" '{{.State.Status}}')"
    health="$(inspect "$id" '{{if .State.Health}}{{.State.Health.Status}}{{end}}')"
    if [[ "$state" == running && ( -z "$health" || "$health" == healthy ) ]]; then
      healthy=$((healthy + 1))
    else
      bad+=("$service ${state:-absent}${health:+ $health}")
    fi
  done
  problems="$(IFS=,; echo "${bad[*]:-}")"
}
count_healthy "${APP_SERVICES[@]}"
if [[ "$healthy" -eq ${#APP_SERVICES[@]} ]]; then
  record "$part" health services pass "$healthy of ${#APP_SERVICES[@]}" "" "The API, worker, safety service, Nginx, PostgreSQL and Redis run and are healthy"
else
  record "$part" health services fail "$healthy of ${#APP_SERVICES[@]}: $problems" "all of them" "The API, worker, safety service, Nginx, PostgreSQL and Redis run and are healthy"
fi
count_healthy "${MONITORING_SERVICES[@]}"
if [[ "$healthy" -eq ${#MONITORING_SERVICES[@]} ]]; then
  record "$part" health monitoring.services pass "$healthy of ${#MONITORING_SERVICES[@]}" "" "The monitoring services run"
else
  record "$part" health monitoring.services warn "$healthy of ${#MONITORING_SERVICES[@]}: $problems" "all of them: bm up monitoring" "The monitoring services run"
fi

ready=0
for api in api1 api2; do
  if api_ready "$api"; then ready=$((ready + 1)); fi
done
if [[ "$ready" -eq 2 ]]; then
  record "$part" balance ready pass "2 of 2" "" "Both API instances answer the readiness check"
else
  record "$part" balance ready fail "$ready of 2" "both: bm logs api1, bm logs api2" "Both API instances answer the readiness check"
fi

restarts=0 killed=()
for service in "${APP_SERVICES[@]}"; do
  id="$(container "$service")"
  n="$(inspect "$id" '{{.RestartCount}}')"
  restarts=$((restarts + ${n:-0}))
  [[ "$(inspect "$id" '{{.State.OOMKilled}}')" != true ]] || killed+=("$service")
done
if [[ "$restarts" -eq 0 ]]; then
  record "$part" stability restarts pass "none" "" "No service was restarted by Docker since it was started"
else
  record "$part" stability restarts warn "$restarts restart(s)" "none: bm logs <service> shows why" "No service was restarted by Docker since it was started"
fi
if [[ ${#killed[@]} -eq 0 ]]; then
  record "$part" stability memory-kills pass "none" "" "No service was stopped for running out of memory"
else
  record "$part" stability memory-kills fail "${killed[*]}" "none" "No service was stopped for running out of memory"
fi

step "Release"
in_service="$(release_current)"
in_service_commit="$(release_current_commit)"
checkout="$(repo_commit)"
if [[ "$in_service" == "$(source_version)" && "$in_service_commit" == "$checkout" ]]; then
  record "$part" health release pass "version $in_service, commit $checkout" "" "What is in service is the commit that is checked out"
else
  record "$part" health release warn "in service: ${in_service:-nothing} (commit ${in_service_commit:-none}); checked out: $(source_version) (commit $checkout)" \
    "the same: bm release" "What is in service is the commit that is checked out"
fi

step "Server"
memory="$(awk '/^MemTotal:/ { total = $2 } /^MemAvailable:/ { avail = $2 } END { printf "%.1f", 100 * (total - avail) / total }' /proc/meminfo)"
value "$part" health.memory_used_pct "$memory"
grade_low "$part" health memory "$memory" 75 92 "%" "Memory in use"
swap="$(awk '/^SwapTotal:/ { total = $2 } /^SwapFree:/ { free = $2 } END { printf "%d", (total - free) / 1024 }' /proc/meminfo)"
grade_low "$part" health swap "$swap" 256 2048 "MB" "Swap in use (the services themselves never swap)"
disk="$(df --output=pcent "$DEPLOY_DIR" | awk 'NR == 2 { sub("%", ""); print $1 + 0 }')"
value "$part" health.disk_used_pct "$disk"
grade_low "$part" health disk "$disk" 70 90 "%" "Disk in use"
inodes="$(df --output=ipcent "$DEPLOY_DIR" | awk 'NR == 2 { sub("%", ""); print $1 + 0 }')"
grade_low "$part" health inodes "$inodes" 70 90 "%" "File entries (inodes) in use"
load="$(awk -v cpus="$(nproc)" '{ printf "%.2f", $3 / cpus }' /proc/loadavg)"
grade_low "$part" health load "$load" 0.70 1.50 "per processor" "Load over the last 15 minutes"
# The share of processor time the host gave to its other tenants, over two
# seconds. A noisy neighbour shows here and nowhere else.
read -r _ u1 n1 s1 i1 w1 q1 sq1 st1 _ < /proc/stat
sleep 2
read -r _ u2 n2 s2 i2 w2 q2 sq2 st2 _ < /proc/stat
steal="$(awk -v t1=$((u1 + n1 + s1 + i1 + w1 + q1 + sq1 + st1)) -v t2=$((u2 + n2 + s2 + i2 + w2 + q2 + sq2 + st2)) -v a="$st1" -v b="$st2" \
  'BEGIN { d = t2 - t1; share = 0; if (d > 0) share = 100 * (b - a) / d; printf "%.1f", share }')"
grade_low "$part" health steal "$steal" 5 25 "%" "Processor time taken by other tenants of the host"
if [[ "$(timedatectl show --property NTPSynchronized --value 2> /dev/null)" == yes ]]; then
  record "$part" health clock pass "synchronised" "" "The clock is kept right"
else
  record "$part" health clock warn "not synchronised" "synchronised: timedatectl set-ntp true" "The clock is kept right"
fi
if [[ -f /var/run/reboot-required ]]; then
  record "$part" health reboot warn "a restart is pending" "none: an installed update waits for a restart of the server" "No restart of the server is pending"
else
  record "$part" health reboot pass "none pending" "" "No restart of the server is pending"
fi

step "PostgreSQL"
sql() { compose exec -T postgres psql -U bricksmela -d bricksmela -AtX -v ON_ERROR_STOP=1 -c "$1" 2> /dev/null || true; }
connections="$(sql "SELECT round(100.0 * count(*) / current_setting('max_connections')::int, 1) FROM pg_stat_activity")"
if [[ -z "$connections" ]]; then
  record "$part" health postgres fail "no answer to a query" "an answer" "PostgreSQL answers"
else
  record "$part" health postgres pass "answers" "" "PostgreSQL answers"
  grade_low "$part" health postgres.connections "$connections" 60 90 "%" "PostgreSQL connections in use"
  # A ratio over a handful of reads says nothing: it is graded only once the
  # database has read a million blocks.
  cache="$(sql "SELECT CASE WHEN sum(blks_hit) + sum(blks_read) > 1000000 THEN round(100.0 * sum(blks_hit) / (sum(blks_hit) + sum(blks_read)), 2)::text ELSE '' END FROM pg_stat_database")"
  if [[ -z "$cache" ]]; then
    record "$part" health postgres.cache skip "too little has been read to say" "" "PostgreSQL reads from memory, not from disk"
  elif at_least "$cache" 99; then
    record "$part" health postgres.cache pass "$cache %" "" "PostgreSQL reads from memory, not from disk"
  else
    record "$part" health postgres.cache warn "$cache %" "99 % or more" "PostgreSQL reads from memory, not from disk"
  fi
  # A query that brings no answer is a failed check, never a good value.
  oldest="$(sql "SELECT coalesce(round(extract(epoch FROM max(now() - xact_start))), 0) FROM pg_stat_activity WHERE state <> 'idle' AND pid <> pg_backend_pid()")"
  if [[ "$oldest" =~ ^[0-9]+$ ]]; then
    grade_low "$part" health postgres.transactions "$oldest" 60 900 "s" "Oldest open transaction"
  else
    record "$part" health postgres.transactions fail "no answer to the query" "an answer" "Oldest open transaction"
  fi
  invalid="$(sql "SELECT count(*) FROM pg_index WHERE NOT indisvalid")"
  if [[ "$invalid" == 0 ]]; then
    record "$part" health postgres.indexes pass "none" "" "No index is broken"
  elif [[ "$invalid" =~ ^[0-9]+$ ]]; then
    record "$part" health postgres.indexes fail "$invalid" "none: REINDEX INDEX CONCURRENTLY" "No index is broken"
  else
    record "$part" health postgres.indexes fail "no answer to the query" "an answer" "No index is broken"
  fi
  # WAL must leave for the backup bucket at least every minute (DR-01).
  # Written out as t or f: PostgreSQL spells a truth value "true" in text.
  archive="$(sql "SELECT coalesce(round(extract(epoch FROM now() - last_archived_time)), -1) || ' ' || CASE WHEN last_failed_time IS NOT NULL AND (last_archived_time IS NULL OR last_failed_time > last_archived_time) THEN 't' ELSE 'f' END FROM pg_stat_archiver")"
  archive_age="${archive%% *}"
  if [[ ! "$archive" =~ ^-?[0-9]+\ [tf]$ ]]; then
    record "$part" health postgres.archive fail "no answer to the query" "an answer" "The write-ahead log reaches the backup bucket"
  elif [[ "${archive##* }" == t || "$archive_age" == -1 ]]; then
    record "$part" health postgres.archive fail "the last attempt failed" "archived: bm backup check" "The write-ahead log reaches the backup bucket"
  else
    grade_low "$part" health postgres.archive "$archive_age" 180 900 "s ago" "The write-ahead log reaches the backup bucket"
  fi
fi

step "Nginx"
# A request Nginx passes on takes two open files. A container starts with
# room for 1,024, and nginx.conf raises that for the workers
# (worker_rlimit_nofile): asked of a running worker, not read from the file.
files="$(compose exec -T nginx sh -c 'for p in /proc/[0-9]*; do grep -qs "nginx: worker" "$p/cmdline" && awk "/Max open files/ { print \$4; exit }" "$p/limits" && break; done' 2> /dev/null | tr -d '\r' || true)"
connections="$(sed -n 's/^events *{ *worker_connections *\([0-9][0-9]*\);.*/\1/p' "$DEPLOY_DIR/nginx.conf" | head -n 1)"
if [[ ! "$files" =~ ^[0-9]+$ || ! "$connections" =~ ^[0-9]+$ ]]; then
  record "$part" health nginx.files skip "the limit of a worker could not be read" "" "Nginx may open the files its connections need"
elif ((files >= 2 * connections)); then
  record "$part" health nginx.files pass "$files files for $connections connections a worker" "" "Nginx may open the files its connections need"
else
  record "$part" health nginx.files fail "$files files for $connections connections a worker" "at least $((2 * connections)): worker_rlimit_nofile in nginx.conf, then bm deploy" "Nginx may open the files its connections need"
fi

step "Redis"
redis_info="$(compose exec -T redis sh -c 'REDISCLI_AUTH="$(cat /run/secrets/redis_password)" redis-cli info' 2> /dev/null | tr -d '\r' || true)"
redis_value() { printf '%s\n' "$redis_info" | sed -n "s/^$1://p" | head -n 1; }
if [[ -z "$(redis_value redis_version)" ]]; then
  record "$part" health redis fail "no answer" "an answer" "Redis answers"
else
  record "$part" health redis pass "answers" "" "Redis answers"
  used="$(redis_value used_memory)" limit="$(redis_value maxmemory)"
  if [[ "${limit:-0}" -gt 0 ]]; then
    grade_low "$part" health redis.memory "$(awk -v u="$used" -v l="$limit" 'BEGIN { printf "%.1f", 100 * u / l }')" 70 95 "%" "Redis memory in use"
  fi
  evicted="$(redis_value evicted_keys)" rejected="$(redis_value rejected_connections)"
  if [[ "${evicted:-0}" -eq 0 && "${rejected:-0}" -eq 0 ]]; then
    record "$part" health redis.pressure pass "none" "" "Redis pushed out no key and refused no connection"
  else
    record "$part" health redis.pressure warn "$evicted key(s) pushed out, $rejected connection(s) refused" "none" "Redis pushed out no key and refused no connection"
  fi
  if [[ "$(redis_value aof_last_write_status)" == ok ]]; then
    record "$part" health redis.disk pass "ok" "" "Redis writes its data to disk"
  else
    record "$part" health redis.disk fail "$(redis_value aof_last_write_status)" "ok" "Redis writes its data to disk"
  fi
fi

step "Backups"
if bash "$OPS_DIR/backup.sh" check > "$RUN_DIR/health-backup.log" 2>&1; then
  record "$part" health backup.reach pass "both" "" "Both backup buckets are reachable and the log is archived"
else
  record "$part" health backup.reach fail "see $RUN_DIR/health-backup.log" "both: bm backup check" "Both backup buckets are reachable and the log is archived"
fi
# backup.sh writes this file after every backup; without one it is absent.
newest=''
if [[ -f "$METRICS_DIR/backup.prom" ]]; then
  newest="$(sed -n 's/^bm_backup_last_success_timestamp_seconds{[^}]*} //p' "$METRICS_DIR/backup.prom" | sort -n | tail -n 1)"
fi
if [[ -n "$newest" ]]; then
  age="$(awk -v now="$(date +%s)" -v then="$newest" 'BEGIN { printf "%.1f", (now - then) / 3600 }')"
  value "$part" health.backup_age_hours "$age"
  grade_low "$part" health backup.age "$age" 26 72 "hours" "Age of the newest database backup"
else
  record "$part" health backup.age fail "no backup has finished yet" "one a day: bm backup full" "Age of the newest database backup"
fi
timers=0
for kind in full diff monthly; do
  if systemctl is-active --quiet "bricksmela-backup-$kind.timer" 2> /dev/null; then timers=$((timers + 1)); fi
done
if [[ "$timers" -eq 3 ]]; then
  record "$part" health backup.schedule pass "weekly, daily and monthly" "" "The backup schedule is on"
else
  record "$part" health backup.schedule fail "$timers of 3 timers" "all three: bm backup schedule" "The backup schedule is on"
fi

step "Monitoring"
if [[ -z "$(metric 'vm_app_version')" && -z "$(metric 'up')" ]]; then
  record "$part" health monitoring.answers warn "VictoriaMetrics gave no answer" "an answer: bm up monitoring" "Monitoring answers queries"
else
  record "$part" health monitoring.answers pass "answers" "" "Monitoring answers queries"
  # The Heartbeat alert fires all the time, on purpose (alerts.yml): it is
  # the signal an outside check listens for, not a fault. No series at all
  # means that nothing is firing, so the query answers 0 then.
  firing="$(metric 'count(ALERTS{alertstate="firing",alertname!="Heartbeat"}) or vector(0)')"
  if [[ "$firing" == 0 ]]; then
    record "$part" health alerts pass "none" "" "No alert is firing"
  else
    record "$part" health alerts warn "${firing:-no answer to the query}${firing:+ firing}" "none: Grafana on 127.0.0.1:3000 shows which" "No alert is firing"
  fi
  # Uptime as monitoring recorded it: the share of the minutes in which at
  # least one API instance answered its scrape, since the version in service
  # was first deployed or over the last 30 days, whichever is shorter. The
  # time before that belongs to another version, or to the first setup of
  # the server. A minute monitoring holds no record of counts as down: the
  # server, or monitoring itself, was not running then.
  first="$(awk -v version="$in_service" '$4 == "deployed" && $2 == version { print $1; exit }' "$RELEASE_LOG" 2> /dev/null || true)"
  window=2592000
  if [[ -n "$first" ]]; then
    since=$(( $(date +%s) - $(date -u -d "$first" +%s) ))
    [[ "$since" -ge "$window" ]] || window="$since"
  fi
  if [[ "$window" -ge 3600 ]]; then
    uptime="$(metric "clamp_max(100 * sum_over_time((max(up{job=\"api\"}))[${window}s:1m]) / $((window / 60)), 100)")"
    if [[ -n "$uptime" ]]; then
      days="$(awk -v s="$window" 'BEGIN { printf "%.1f", s / 86400 }')"
      value "$part" health.availability_pct "$uptime"
      value "$part" health.availability_days "$days"
      if at_least "$uptime" 99.9; then status=pass; elif at_least "$uptime" 99; then status=warn; else status=fail; fi
      record "$part" stability uptime "$status" "$(printf '%.3f' "$uptime") % over $days day(s)" "99.9 % or more" "The API answered since this version went into service, as monitoring recorded it"
    else
      record "$part" stability uptime skip "monitoring holds no record of the API yet" "" "The API answered since this version went into service, as monitoring recorded it"
    fi
    # A server that has answered no request with an error has no such
    # series at all: that is zero errors, not an unknown.
    errors="$(metric "100 * (sum(increase(bm_http_requests_total{status=\"5xx\"}[24h])) or vector(0)) / sum(increase(bm_http_requests_total[24h]))")"
    if [[ -n "$errors" && "$errors" != NaN ]]; then
      if at_most "$errors" 0.1; then status=pass; elif at_most "$errors" 1; then status=warn; else status=fail; fi
      record "$part" stability errors "$status" "$(printf '%.3f' "$errors") %" "under 0.1 %" "Requests answered with a server error in the last 24 hours"
    else
      record "$part" stability errors skip "no request in the last 24 hours" "" "Requests answered with a server error in the last 24 hours"
    fi
  else
    record "$part" stability uptime skip "in service for less than an hour" "" "The API answered since this version went into service, as monitoring recorded it"
    record "$part" stability errors skip "in service for less than an hour" "" "Requests answered with a server error in the last 24 hours"
  fi
fi
# The file routes the Heartbeat alert to its own receiver with or without an
# outside check; only the address of one (a "- url:" line) says it is set up.
if grep -Eq '^ *- url: ".+"$' "$SECRETS_DIR/alertmanager.yml" 2> /dev/null; then
  record "$part" health heartbeat pass "set up" "" "An outside check is told when this server stops"
else
  record "$part" health heartbeat warn "not set up" "set up: bm alerts heartbeat" "An outside check is told when this server stops"
fi

close_run "$part"
[[ "$(failed_in "$part")" -eq 0 ]] || exit 1
