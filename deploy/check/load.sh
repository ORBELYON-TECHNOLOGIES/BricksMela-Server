#!/usr/bin/env bash
# bm check load: what the server does under load, measured on a copy.
#
# The live services are never loaded. This script starts the load bench
# (docker-compose.bench.yml): the backend image that is in service, twice,
# behind Nginx with the balancing of the live configuration, with a
# PostgreSQL and a Redis of its own. It fills the bench's database with test
# listings, drives it, and removes all of it again, the database included,
# however the run ends.
#
#   ramp       the arrival rate rises in steps: 100, 250, 500, 1,000, 2,000,
#              3,000, 4,000 and 5,000 requests per second, each with the mix of
#              requests of real use (suggestions, counts, searches, pages,
#              details). A step passes when under 0.1% of the answers are
#              server errors, p95 is at most 300 ms and no request waited
#              behind a full queue. The ramp ends at the first step the
#              bench cannot hold, and the steps after it count as failed
#   soak       a steady rate held for minutes: errors, answers getting
#              slower, memory and goroutines that grow, restarts
#   k6         the soak's rate once more, sent by k6 (k6-mix.js) instead of
#              the built-in generator: a second tool that shares no code
#              with the first. Both must tell the same story; when they do
#              not, the certificate says so and neither is taken for right
#   crowd      10,000 users online at the same time, each on a connection of
#              their own, asking, reading the answer for 3 to 7 seconds and
#              asking again: errors, p95 against 50 ms, users left without
#              any answer, restarts
#   spike      from a quiet server straight to twice the rate the ramp held,
#              with no ramp and no warm-up, and back: requests left without
#              any answer, the speed of the answers given, restarts, and the
#              seconds until the server is as fast as before (recovery)
#   failover   one of the two API instances is killed under load and started
#              again: the requests lost, and whether both take work afterwards
#   limiter    one install asking 3,000 times in a row is slowed down, and
#              the server does not fail while doing so
#
#   bm check load                     all seven stages
#   bm check load ramp soak           only these stages
#   bm check load --listings 500000   test listings in the bench (default 100,000)
#   bm check load --soak-minutes 60   length of the soak (default 3; 15 with --full)
#   bm check load --soak-rate 2000    its rate (default 500, and never above
#                                     what the ramp of this run held)
#   bm check load --users 20000       users of the crowd (default 10,000)
#   bm check load --spike-rate 3000   rate of the spike (default twice what the
#                                     ramp held, 200 at least, 5,000 at most;
#                                     2,000 when the ramp is not among the stages)
#
# Four things keep the live services safe while this runs. The bench is a
# Compose project of its own (bricksmela-check), named on every command, on
# a network with no way out. Every container of the bench has a quarter of
# the processor weight of a live container, so under contention the live
# services are served first. If the server runs out of memory, the bench's
# containers are the first to be stopped. And the run refuses to start when
# the live server is busy or short of memory or disk.
#
# The load generator runs on this server too and takes part of its processor,
# so every figure is a lower bound of what the bench could do; the report
# says so. The limits of the API are raised to their highest allowed values
# in the bench's database, because the generator plays 20,000 visitors from
# one machine; the limiter stage checks that the limit still works.
. "$(dirname "$(readlink -f "$0")")/lib.sh"
as_root "$@"

usage="usage: bm check load [ramp] [soak] [k6] [crowd] [spike] [failover] [limiter] [--listings N] [--soak-minutes N] [--soak-rate N] [--users N] [--spike-rate N]"
stages=() listings='' soak_minutes='' soak_rate='' spike_rate='' users=''
number_between() { [[ "$1" =~ ^[0-9]+$ ]] && (($1 >= $2 && $1 <= $3)); }
while [[ $# -gt 0 ]]; do
  case "$1" in
    ramp|soak|k6|crowd|spike|failover|limiter) stages+=("$1"); shift ;;
    --listings)
      number_between "${2:-}" 1000 2000000 || die "--listings takes a number from 1000 to 2000000"
      listings="$2"; shift 2 ;;
    --soak-minutes)
      number_between "${2:-}" 1 120 || die "--soak-minutes takes a number from 1 to 120"
      soak_minutes="$2"; shift 2 ;;
    --soak-rate)
      number_between "${2:-}" 10 5000 || die "--soak-rate takes a number from 10 to 5000"
      soak_rate="$2"; shift 2 ;;
    --users)
      number_between "${2:-}" 100 20000 || die "--users takes a number from 100 to 20000"
      users="$2"; shift 2 ;;
    --spike-rate)
      number_between "${2:-}" 100 5000 || die "--spike-rate takes a number from 100 to 5000"
      spike_rate="$2"; shift 2 ;;
    *) die "$usage" ;;
  esac
done
[[ ${#stages[@]} -gt 0 ]] || stages=(ramp soak k6 crowd spike failover limiter)
wanted() { [[ " ${stages[*]} " == *" $1 "* ]]; }

open_run
part=load
rm -f "$RUN_DIR/$part.tsv"
case "$BM_CHECK_PROFILE" in
  quick) step_seconds=10 default_listings=20000 default_minutes=1 spike_seconds=10 k6_seconds=15 crowd_seconds=30 ;;
  full) step_seconds=30 default_listings=100000 default_minutes=15 spike_seconds=30 k6_seconds=60 crowd_seconds=120 ;;
  *) step_seconds=20 default_listings=100000 default_minutes=3 spike_seconds=20 k6_seconds=30 crowd_seconds=60 ;;
esac
: "${listings:=$default_listings}" "${soak_minutes:=$default_minutes}" "${soak_rate:=500}" "${users:=10000}"

# A release during the run would be measured against a loaded server, and
# the run against a server that is building: one at a time.
deploy_lock

step "Load: pre-flight"
version="$(release_version)"
docker image inspect "bricksmela-backend:$version" > /dev/null 2>&1 \
  || die "the image bricksmela-backend:$version is not on this server: bm build"
docker image inspect "$POSTGRES_IMAGE" > /dev/null 2>&1 \
  || die "the image $POSTGRES_IMAGE is not on this server: bm build"

# The bench must balance the way the live Nginx does.
upstream() { awk '/^ *upstream api \{/ { on = 1 } on { print } on && /^ *\}/ { exit }' "$1"; }
[[ -n "$(upstream "$DEPLOY_DIR/nginx.conf")" ]] || die "deploy/nginx.conf has no \"upstream api\" block"
[[ "$(upstream "$DEPLOY_DIR/nginx.conf")" == "$(upstream "$CHECK_DIR/nginx.bench.conf")" ]] \
  || die "the \"upstream api\" block of deploy/check/nginx.bench.conf differs from deploy/nginx.conf: copy it over, so the bench balances as the live server does"
ok "the bench balances as the live Nginx does"

# Docker refuses a container whose limit of memory and swap together is
# under its limit of memory, and it says so only when that container is
# created, after the test data is loaded. Found here, it costs nothing.
uneven="$(awk '/^ *mem_limit:/ { m = $2; n = NR; getline; if ($1 != "memswap_limit:" || $2 != m) printf "line %d ", n }' "$CHECK_DIR/docker-compose.bench.yml")"
[[ -z "$uneven" ]] || die "deploy/check/docker-compose.bench.yml, ${uneven% }: memswap_limit must follow mem_limit and equal it"

# Room for the bench. In memory: its database with shared_buffers of 3 GB,
# two API instances and the load tools. On disk: the test data and its log,
# which grow with the number of listings. The live database writes to the
# same disk, so the bench is not started on a disk it could fill.
memory="$(memory_free)"
[[ "$memory" -ge 14 ]] || refuse "only $memory GB of memory is free and the bench needs 14: run it when the server has room"
disk_need=$((15 + listings / 100000))
disk_free="$(df --output=avail -BG "$(docker info --format '{{.DockerRootDir}}')" | awk 'NR == 2 { sub("G", ""); print $1 + 0 }')"
[[ "$disk_free" -ge "$disk_need" ]] || refuse "only $disk_free GB of disk is free and a bench of $listings listings needs $disk_need: bm status shows what fills it"
# The server must be quiet. A part that ran just before this one (the tests)
# leaves the load average high for a few minutes, and that is waited for.
busy_now() { awk -v cpus="$(nproc)" '{ printf "%.2f", $1 / cpus }' /proc/loadavg; }
busy="$(busy_now)" waited=0
while ! at_most "$busy" 0.60 && [[ "$waited" -lt 300 ]]; do
  [[ "$waited" -gt 0 ]] || echo "    waiting up to 5 minutes for the server to become quiet (load $busy per processor)"
  sleep 15
  waited=$((waited + 15))
  busy="$(busy_now)"
done
at_most "$busy" 0.60 || refuse "the server is busy (load $busy per processor): run the load check at a quiet time"
if service_running nginx; then
  live_rate="$(metric 'sum(rate(bm_http_requests_total[2m]))')"
  if [[ -z "$live_rate" ]]; then
    note "$part" "monitoring did not say how many requests the live API was serving; the run went by the server's load average alone"
  elif ! at_most "$live_rate" 25; then
    refuse "the live API is serving $(printf '%.0f' "$live_rate") requests per second: run the load check at a quiet time"
  fi
fi
ok "$memory GB of memory and $disk_free GB of disk are free, and the server is quiet"

CHECK_TAG="$(check_image)"

# The bench is a Compose project of its own. Its name is given on every
# call and Compose's environment variables are taken away, so that no
# setting of the shell can point these commands at the live project.
BENCH_PROJECT="bricksmela-check"
bench_dir=''
bench_compose() {
  env -u COMPOSE_PROJECT_NAME -u COMPOSE_FILE -u COMPOSE_PROFILES -u COMPOSE_PROJECT_DIRECTORY -u COMPOSE_ENV_FILES "$@"
}
bench() {
  bench_compose BM_VERSION="$version" BENCH_ENV="$bench_dir/bench.env" CHECK_TAG="$CHECK_TAG" RUN_DIR="$RUN_DIR" K6_IMAGE="$K6_IMAGE" \
    docker compose --project-name "$BENCH_PROJECT" --profile tool --project-directory "$CHECK_DIR" -f "$CHECK_DIR/docker-compose.bench.yml" "$@"
}
# Removes every container, network and volume of the bench. The second
# command needs no file of this run: it goes by the project's name alone.
bench_down() {
  bench down --volumes --remove-orphans --timeout 5 \
    || bench_compose docker compose --project-name "$BENCH_PROJECT" down --volumes --remove-orphans --timeout 5
}
# Runs however the part ends, also when the terminal is gone: nothing in it
# may stop it before the bench is removed.
cleanup() {
  trap - EXIT INT TERM HUP
  trap '' PIPE
  set +e
  step "Removing the bench" 2> /dev/null
  # What the bench's services said goes with the run: a stage that shows
  # errors is explained there, and the bench is gone after this.
  [[ -z "$bench_dir" ]] || bench logs --no-color --timestamps --tail 400 api1 api2 nginx postgres redis > "$RUN_DIR/load-bench.log" 2>&1
  bench_down > "$RUN_DIR/load-down.log" 2>&1 \
    || warn "the bench was not removed cleanly: docker compose -p $BENCH_PROJECT down --volumes" 2> /dev/null
  [[ -z "$bench_dir" ]] || rm -rf "$bench_dir"
}
trap cleanup EXIT
trap 'exit 130' INT TERM HUP

# What a run that was killed left behind. No other run is under way: this
# one holds the lock.
rm -rf "$STATE_DIR"/check-bench.*
# The bench's settings: keys and a database password made for this run. The
# folder is readable by root only and is removed with the bench.
bench_dir="$(mktemp -d "$STATE_DIR/check-bench.XXXXXX")"
chmod 700 "$bench_dir"
password="$(openssl rand -hex 24)"
cat > "$bench_dir/bench.env" <<SETTINGS
POSTGRES_DB=bricksmela_check
POSTGRES_USER=bricksmela
POSTGRES_PASSWORD=$password
BM_ENV=test
BM_HTTP_ADDR=:8080
BM_PPROF_ADDR=0.0.0.0:6060
BM_TRUST_CLOUDFLARE=true
BM_DATABASE_URL=postgres://bricksmela:$password@postgres:5432/bricksmela_check?sslmode=disable
BM_REDIS_URL=redis://redis:6379/0
BM_TOKEN_SEED=$(openssl rand -hex 32)
BM_FIELD_KEY=$(openssl rand -base64 32)
BM_INDEX_KEY=$(openssl rand -base64 32)
SETTINGS
chmod 600 "$bench_dir/bench.env"
bench_down > /dev/null 2>&1 || true

step "Starting the bench: version $version, $listings listings"
bench up --detach --wait postgres redis > "$RUN_DIR/load-up.log" 2>&1 \
  || die "the bench's PostgreSQL or Redis did not start: $RUN_DIR/load-up.log"
bench run --rm migrate >> "$RUN_DIR/load-up.log" 2>&1 \
  || die "the migrations did not apply to the bench's database: $RUN_DIR/load-up.log"
bench run --rm tool seed -listings "$listings" || die "the test listings could not be loaded"
bench up --detach api1 api2 nginx >> "$RUN_DIR/load-up.log" 2>&1 \
  || die "the bench's API did not start: $RUN_DIR/load-up.log"

# Waits until an instance of the bench answers its readiness check.
bench_ready() {
  local attempt
  for attempt in $(seq 1 60); do
    if bench run --rm --entrypoint curl tool -fsS -o /dev/null "http://$1:8080/readyz" > /dev/null 2>&1; then return 0; fi
    sleep 2
  done
  return 1
}
for api in api1 api2; do
  bench_ready "$api" || die "$api of the bench did not become ready: docker compose -p $BENCH_PROJECT logs $api"
done
ok "two API instances behind Nginx, ready"
if [[ "$(image_commit "$version")" != "$(repo_commit)" ]]; then
  note "$part" "the bench ran the image in service (commit $(image_commit "$version")), and the checkout is at commit $(repo_commit)"
fi

# One stage of the check program against the bench. 0: its checks passed,
# 1: one failed, anything else: it could not run.
failed=0
stage() {
  local status=0
  bench run --rm tool load "$@" -dir /run-dir -base http://nginx:8080/v1 \
    -metrics http://api1:6060/metrics,http://api2:6060/metrics || status=$?
  [[ "$status" -le 1 ]] || die "the stage \"$1\" could not run; the lines above say why"
  [[ "$status" -eq 0 ]] || failed=1
}
# A value an earlier stage of this run recorded; nothing when it did not run.
load_value() {
  [[ -f "$RUN_DIR/$part.tsv" ]] || return 0
  awk -F'\t' -v name="$1" '$1 == "V" && $2 == name { v = $3 } END { print v }' "$RUN_DIR/$part.tsv"
}

# What Docker says about the bench's own containers: which were stopped for
# running out of memory, and which are no longer running. It is asked before
# the failover stage, which stops and starts a container itself and so
# wipes that record, and again at the end.
killed=() stopped=()
inspect_bench() {
  local service id
  for service in api1 api2 postgres redis nginx; do
    id="$(bench ps --all --quiet "$service" 2> /dev/null | head -n 1 || true)"
    if [[ -z "$id" ]]; then
      [[ " ${stopped[*]:-} " == *" $service "* ]] || stopped+=("$service")
      continue
    fi
    if [[ "$(docker inspect --format '{{.State.OOMKilled}}' "$id" 2> /dev/null || true)" == true ]]; then
      [[ " ${killed[*]:-} " == *" $service "* ]] || killed+=("$service")
    fi
    if [[ "$(docker inspect --format '{{.State.Status}}' "$id" 2> /dev/null || true)" != running ]]; then
      [[ " ${stopped[*]:-} " == *" $service "* ]] || stopped+=("$service")
    fi
  done
}

# held_back prints, for each service of the bench, the microseconds its
# processes have stood still because the service had used up its processor
# limit (cpus in the Compose file), as the kernel counts them for the
# container. A system that keeps those counts elsewhere prints nothing.
held_back() {
  local service id file
  for service in api1 api2 postgres redis nginx; do
    id="$(bench ps --all --quiet "$service" 2> /dev/null | head -n 1 || true)"
    [[ -n "$id" ]] || continue
    for file in "/sys/fs/cgroup/system.slice/docker-$id.scope/cpu.stat" "/sys/fs/cgroup/docker/$id/cpu.stat"; do
      [[ -r "$file" ]] || continue
      printf '%s %s\n' "$service" "$(awk '$1 == "throttled_usec" { print $2 }' "$file")"
      break
    done
  done
}

if wanted ramp; then
  step "Ramp: 100 to 5,000 requests per second, $step_seconds s each"
  held_before="$(held_back)"
  stage ramp -step-seconds "$step_seconds" -listings "$listings"
  # Which service stood at its processor limit, and for how long: with the
  # share of the whole server's processors in use at each step, this says
  # where the limit of the last step was.
  held="$(printf '%s\n---\n%s\n' "$held_before" "$(held_back)" | awk '
    $1 == "---" { after = 1; next }
    NF < 2 { next }
    !after { was[$1] = $2; next }
    ($1 in was) { printf "%s%s %.1f s", sep, $1, ($2 - was[$1]) / 1000000; sep = ", " }')"
  if [[ -n "$held" ]]; then
    printf '    %-9s  Stood still at its processor limit during the ramp: %s\n' "" "$held"
    note "$part" "during the ramp each service stood still at its processor limit (cpus in docker-compose.bench.yml, the same as the live services) for: $held"
  fi
  # The last step may have overloaded the bench: its queues empty first.
  sleep 15
fi

# The steady stages run at a rate the bench is known to hold.
capacity="$(load_value load.capacity_rps)"
rate="$soak_rate"
if [[ -n "$capacity" ]]; then
  capacity="${capacity%.*}"
  [[ "$capacity" -ge 100 ]] || capacity=100
  if [[ "$rate" -gt "$capacity" ]]; then
    note "$part" "the soak was asked for at $rate requests per second and ran at $capacity, the highest rate the ramp held"
    rate="$capacity"
  fi
fi

if wanted soak; then
  step "Soak: $rate requests per second for $soak_minutes minute(s)"
  stage soak -rate "$rate" -seconds $((soak_minutes * 60))
fi

if wanted k6; then
  step "k6: $rate requests per second for $k6_seconds s, sent by a second tool"
  title="k6 at $rate requests per second for $k6_seconds s"
  if ! docker image inspect "$K6_IMAGE" > /dev/null 2>&1 && ! docker pull --quiet "$K6_IMAGE" > "$RUN_DIR/k6-pull.log" 2>&1; then
    # Without k6 the run still has the built-in generator's figures, and the
    # certificate says that the second tool was not there to confirm them.
    record "$part" capacity k6 warn "the image $K6_IMAGE could not be fetched: $RUN_DIR/k6-pull.log" "a run of k6" "$title"
  else
    # k6 reads its script from standard input and writes its summary to
    # standard output: it is given no folder of the server.
    status=0
    bench run --rm -T k6 run --quiet --no-usage-report --no-color \
      -e "BASE=http://nginx:8080/v1" -e "RATE=$rate" -e "DURATION=$k6_seconds" - \
      < "$CHECK_DIR/k6-mix.js" > "$RUN_DIR/k6-summary.json" 2> "$RUN_DIR/k6.log" || status=$?
    if [[ "$status" -eq 0 ]]; then
      stage k6 -rate "$rate" -seconds "$k6_seconds" -summary k6-summary.json
    else
      tail -n 5 "$RUN_DIR/k6.log" >&2 || true
      record "$part" capacity k6 fail "k6 ended with status $status: $RUN_DIR/k6.log" "a complete run" "$title"
      failed=1
    fi
  fi
fi

if wanted crowd; then
  step "Crowd: $users users online at once for $crowd_seconds s"
  stage crowd -users "$users" -seconds "$crowd_seconds"
fi

if wanted spike; then
  # Above what the bench holds, so that it has to refuse work and recover.
  if [[ -z "$spike_rate" ]]; then
    spike_rate=2000
    if [[ -n "$capacity" ]]; then
      spike_rate=$((capacity * 2))
      [[ "$spike_rate" -ge 200 ]] || spike_rate=200
      [[ "$spike_rate" -le 5000 ]] || spike_rate=5000
    fi
  fi
  step "Spike: straight to $spike_rate requests per second for $spike_seconds s, then recovery"
  stage spike -rate "$spike_rate" -seconds "$spike_seconds"
fi

inspect_bench

if wanted failover; then
  step "Failover: api2 is killed at $rate requests per second and started again"
  status=0
  bench run --rm -T tool load failover -rate "$rate" -seconds 45 -dir /run-dir -base http://nginx:8080/v1 \
    -metrics http://api1:6060/metrics,http://api2:6060/metrics &
  driver=$!
  sleep 15
  # A stage in which nothing was killed would measure a healthy bench and
  # call it a failover: it is stopped instead.
  if ! bench kill api2 > /dev/null 2>&1; then
    kill "$driver" 2> /dev/null || true
    wait "$driver" 2> /dev/null || true
    die "api2 of the bench could not be killed, so the failover stage measured nothing"
  fi
  sleep 10
  bench start api2 > /dev/null 2>&1 || warn "api2 of the bench could not be started again"
  wait "$driver" || status=$?
  [[ "$status" -le 1 ]] || die "the stage \"failover\" could not run; the lines above say why"
  [[ "$status" -eq 0 ]] || failed=1
  if bench_ready api2; then
    stage recovered -rate "$rate"
  else
    record "$part" balance failover.recovered fail "api2 did not become ready again" "ready within two minutes" "After the restart, every instance takes work again"
    failed=1
  fi
fi

if wanted limiter; then
  step "Limiter: one install asks 3,000 times in a row"
  stage limiter
fi

inspect_bench
if [[ ${#killed[@]} -eq 0 ]]; then
  record "$part" stability load.memory-kills pass "none" "" "No service of the bench was stopped for running out of memory"
else
  record "$part" stability load.memory-kills fail "${killed[*]}" "none" "No service of the bench was stopped for running out of memory"
  failed=1
fi
if [[ ${#stopped[@]} -eq 0 ]]; then
  record "$part" stability load.running pass "all five" "" "Every service of the bench was still running after the load"
else
  record "$part" stability load.running fail "not running: ${stopped[*]}" "all five" "Every service of the bench was still running after the load"
  failed=1
fi
bench logs --no-color --tail 2000 api1 api2 > "$RUN_DIR/load-api.log" 2>&1 || true

close_run "$part"
[[ "$failed" -eq 0 ]] || exit 1
