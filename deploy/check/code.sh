#!/usr/bin/env bash
# bm check code: the code of the checked-out commit, before or after it goes
# into service.
#
#   formatting     gofmt finds nothing to change
#   go vet         the compiler's own checks
#   staticcheck    bugs and dead code the compiler lets through
#   gosec          patterns that are security faults
#   govulncheck    known vulnerabilities in the code that is called
#   tests          every unit and integration test, with a real PostgreSQL
#
# Everything runs in containers that are removed afterwards: the check image
# (the Go toolchain and the source) and a throwaway PostgreSQL on a network
# of its own. The live services, their database and their network are not
# touched, and the containers have a quarter of a live container's
# processor weight, so the live services are served first. The part is not
# started when the server has under 8 GB of memory to give.
#
#   bm check code           the checks above
#   bm check code --race    the tests under the race detector as well (slower)
#
# BM_CHECK_PROFILE=full does the same as --race.
. "$(dirname "$(readlink -f "$0")")/lib.sh"
as_root "$@"

race=false
for arg in "$@"; do
  case "$arg" in
    --race) race=true ;;
    *) die "usage: bm check code [--race]" ;;
  esac
done
open_run
[[ "$BM_CHECK_PROFILE" != full ]] || race=true
part=code
rm -f "$RUN_DIR/$part.tsv"

# One at a time: the tests of two runs would share the server's room, and a
# release in the middle would be built on a busy server.
deploy_lock

# The tests and their database may take up to 12 GB between them.
free="$(memory_free)"
[[ "$free" -ge 8 ]] || refuse "only $free GB of memory is free and the tests need 8: run them when the server has room"

network="bricksmela-check-code-$BM_CHECK_RUN"
database="bricksmela-check-db-$BM_CHECK_RUN"
cleanup() {
  trap - EXIT INT TERM HUP
  set +e
  docker rm --force --volumes "$database" > /dev/null 2>&1
  docker network rm "$network" > /dev/null 2>&1
}
trap cleanup EXIT
trap 'exit 130' INT TERM HUP
# What a run that was killed left behind. No other run is under way: this
# one holds the lock.
docker ps --all --quiet --filter "name=^bricksmela-check-db-" | xargs -r docker rm --force --volumes > /dev/null 2>&1 || true
docker network ls --quiet --filter "name=^bricksmela-check-code-" | xargs -r docker network rm > /dev/null 2>&1 || true

step "Code: commit $(repo_commit)"
CHECK_TAG="$(check_image)"

# One static check: its output goes to a log in the folder of the run, its
# result into the report.
static() {
  local id="$1" title="$2" log="$RUN_DIR/code-$1.log"
  shift 2
  if checker bridge "$@" > "$log" 2>&1; then
    record "$part" correctness "$id" pass "clean" "" "$title"
  else
    record "$part" correctness "$id" fail "$(grep -c . "$log" || true) lines of findings in $log" "nothing to report" "$title"
  fi
}

# gofmt prints the files it would change and exits with 0 either way.
if checker bridge gofmt -l . > "$RUN_DIR/code-gofmt.log" 2>&1 && [[ ! -s "$RUN_DIR/code-gofmt.log" ]]; then
  record "$part" correctness gofmt pass "clean" "" "Formatting (gofmt)"
else
  record "$part" correctness gofmt fail "$(grep -c . "$RUN_DIR/code-gofmt.log" || true) file(s): $RUN_DIR/code-gofmt.log" "nothing to change" "Formatting (gofmt)"
fi
static vet "The compiler's checks (go vet)" go vet ./...
static staticcheck "Bugs and dead code (staticcheck)" staticcheck ./...

# gosec belongs to security; the other static checks to correctness.
if checker bridge gosec -quiet ./... > "$RUN_DIR/code-gosec.log" 2>&1; then
  record "$part" security gosec pass "clean" "" "Security faults in the code (gosec)"
else
  record "$part" security gosec fail "findings in $RUN_DIR/code-gosec.log" "nothing to report" "Security faults in the code (gosec)"
fi

# govulncheck asks the Go vulnerability database over the internet. Exit
# code 3 means vulnerabilities; any other failure means it could not ask,
# and a run that could not ask does not know: that needs attention.
status=0
checker bridge govulncheck ./... > "$RUN_DIR/code-govulncheck.log" 2>&1 || status=$?
case "$status" in
  0) record "$part" security govulncheck pass "none known" "" "Known vulnerabilities in the code that is called (govulncheck)" ;;
  3) record "$part" security govulncheck fail "listed in $RUN_DIR/code-govulncheck.log" "none" "Known vulnerabilities in the code that is called (govulncheck)" ;;
  *) record "$part" security govulncheck warn "the vulnerability database could not be asked: $RUN_DIR/code-govulncheck.log" "an answer: run this part again" "Known vulnerabilities in the code that is called (govulncheck)" ;;
esac

step "Tests, with a throwaway PostgreSQL"
docker network create --internal "$network" > /dev/null
# Nothing of this database is kept, so it trades safety for speed.
docker run --detach --name "$database" --network "$network" --network-alias postgres \
  --env POSTGRES_HOST_AUTH_METHOD=trust --cpus 3 --cpu-shares 256 --memory 4g --memory-swap 4g --oom-score-adj 800 --shm-size 1g \
  "$POSTGRES_IMAGE" postgres -c fsync=off -c synchronous_commit=off -c full_page_writes=off -c max_connections=300 > /dev/null
ready=false
for _ in $(seq 1 60); do
  if docker exec "$database" pg_isready -h 127.0.0.1 -U postgres > /dev/null 2>&1; then ready=true; break; fi
  sleep 1
done
$ready || die "the throwaway PostgreSQL did not start: docker logs $database"

flags=(-count=1 -json -timeout 40m -coverprofile=/run-dir/code-cover.out)
! $race || flags+=(-race)
CHECKER_ARGS=(--env "BM_TEST_DATABASE_URL=postgres://postgres@postgres:5432/postgres")
# The stream of events says which tests passed. The exit code says whether
# the run reached its end: a run that was stopped half way (out of memory,
# out of disk) leaves events of passed tests only, and must not pass.
ended=0
checker "$network" go test "${flags[@]}" ./... > "$RUN_DIR/code-tests.json" 2> "$RUN_DIR/code-tests.log" || ended=$?
# The check program reads the events and writes the findings: 0 when every
# test passed, 1 when one failed.
CHECKER_ARGS=(--interactive)
status=0
checker none check tests -dir /run-dir -exit "$ended" < "$RUN_DIR/code-tests.json" || status=$?
CHECKER_ARGS=()
[[ "$status" -le 1 ]] || die "the test results could not be read: $RUN_DIR/code-tests.json and code-tests.log"
if $race; then
  note "$part" "the tests ran under the race detector"
else
  note "$part" "the tests ran without the race detector: bm check code --race"
fi

if [[ -s "$RUN_DIR/code-cover.out" ]]; then
  coverage="$(checker none go tool cover -func=/run-dir/code-cover.out 2> /dev/null | awk '$1 == "total:" { sub("%", "", $3); print $3 }' || true)"
  if [[ -n "$coverage" ]]; then
    value "$part" code.coverage_pct "$coverage"
    printf "    %-9s  Statements run by each package's own tests: %s%%\n" "" "$coverage"
  fi
fi

close_run "$part"
[[ "$(failed_in "$part")" -eq 0 ]] || exit 1
