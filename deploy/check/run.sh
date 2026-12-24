#!/usr/bin/env bash
# bm check: the whole test of the code and the server, in one command, ending
# in a certificate. Run it after every release.
#
#   bm check                 the standard run, about 30 minutes:
#                              health       the live server and its services
#                              features     every route of the API
#                              speed        response times of the live server
#                              security     what an outsider can see and try
#                              code         formatting, static analysis,
#                                           vulnerabilities, every unit and
#                                           integration test
#                              load         ramp to the breaking point, soak,
#                                           k6, a crowd of 10,000 users, spike
#                                           and recovery, failover and limiter,
#                                           on a copy of the stack
#                              certificate  scores, verdict, comparison
#                            The server is looked at before it is made to
#                            work: health and speed are measured at rest, the
#                            tests and the load come after them
#   bm check --quick         without the load part, fewer timing samples;
#                            about 8 minutes. Its certificate is INCOMPLETE
#                            by definition: it does not measure load
#   bm check --full          tests under the race detector, more timing
#                            samples, a 15 minute soak; about 50 minutes
#   bm check --skip <part>   the run without one part (may be repeated)
#
#   bm check code health     several parts, with a certificate of what ran
#   bm check <part> ...      one part by itself, with the options of its
#                            script: deploy/check/<part>.sh explains them
#   bm check history         earlier runs and their scores
#   bm check certificate     the certificate of the latest run again
#
# What a run does to the server. The live services are asked questions as a
# visitor who is not signed in would ask them, one request at a time and
# well under the API's own limits for one visitor; nothing is signed in,
# created, changed or deleted. Two things a run leaves behind in the live
# data, as any visitor does: the listing pages it opens (about 25 a run,
# spread over up to 17 listings) count as views, and its searches (about 60)
# count in the statistics of the places searched. The health part asks
# pgBackRest to check the backup buckets, which archives one segment of the
# write-ahead log, as PostgreSQL does every minute by itself.
#
# The tests and the load never touch the live services: they run in
# containers of their own, with databases of their own that are removed
# when the part ends. Those containers have a quarter of the processor
# weight of a live container and are the first to be stopped if the server
# runs out of memory. The only files written are the findings, in
# /var/lib/bricksmela/check/<run>/; the last 30 runs are kept.
#
# How it ends:
#   0  no check failed, and every part that was asked for ran
#   1  a check failed, or a part broke down
#   3  no check failed, but a part was not run because the server was busy
#      or short of room at that moment: run it again at a quiet time
. "$(dirname "$(readlink -f "$0")")/lib.sh"

PARTS=(health features speed security code load)
is_part() { [[ " ${PARTS[*]} " == *" $1 "* ]]; }

# The area a part's findings mostly belong to: where the failure is booked
# when the part itself breaks down.
area_of() {
  case "$1" in
    code|features) echo correctness ;;
    load) echo capacity ;;
    *) echo "$1" ;;
  esac
}

usage() { sed -n '2,/^[^#]/ { /^#/!d; s/^# \{0,1\}//; p }' "$(readlink -f "$0")"; }

history() {
  local dir found=false verdict score
  printf '    %-16s  %-24s  %s\n' "Run" "Verdict" "Score"
  for dir in "$CHECK_STATE"/*/; do
    [[ -f "$dir/scores.tsv" ]] || continue
    found=true
    verdict="$(awk -F'\t' '$1 == "verdict" { print $2 }' "$dir/scores.tsv")"
    score="$(awk -F'\t' '$1 == "overall" { print $2 }' "$dir/scores.tsv")"
    printf '    %-16s  %-24s  %s\n' "$(basename "$dir")" "${verdict:-unknown}" "${score:-none}"
  done
  $found || echo "    no run has been made yet: bm check"
}

case "${1:-}" in
  help|-h|--help) usage; exit 0 ;;
esac
as_root "$@"

profile=standard chosen=() skipped=()
case "${1:-}" in
  history)
    [[ $# -eq 1 ]] || die "usage: bm check history"
    history
    exit 0
    ;;
  certificate)
    shift
    exec bash "$CHECK_DIR/certificate.sh" "$@"
    ;;
esac

# The profile may stand anywhere; what is left decides between one part with
# its own options and a run of several parts.
rest=()
while [[ $# -gt 0 ]]; do
  case "$1" in
    --quick) profile=quick ;;
    --full) profile=full ;;
    --skip)
      is_part "${2:-}" || die "--skip takes a part: ${PARTS[*]}"
      skipped+=("$2")
      shift
      ;;
    *) rest+=("$1") ;;
  esac
  shift
done
export BM_CHECK_PROFILE="$profile"

if [[ ${#rest[@]} -gt 0 ]]; then
  is_part "${rest[0]}" || die "\"${rest[0]}\" is not a part of the check (${PARTS[*]}): bm check help"
  several=true
  for word in "${rest[@]:1}"; do
    is_part "$word" || several=false
  done
  if [[ ${#rest[@]} -eq 1 ]] || ! $several; then
    [[ ${#skipped[@]} -eq 0 ]] || die "--skip belongs to a run of several parts"
    exec bash "$CHECK_DIR/${rest[0]}.sh" "${rest[@]:1}"
  fi
  chosen=("${rest[@]}")
fi

[[ -f "$ENV_FILE" ]] || die "deploy/bricksmela.env is missing: bm env init"

# The parts of this run, in the order they are always run.
selected=()
for part in "${PARTS[@]}"; do
  if [[ ${#chosen[@]} -gt 0 ]]; then
    [[ " ${chosen[*]} " == *" $part "* ]] || continue
  elif [[ "$profile" == quick && "$part" == load ]]; then
    continue
  fi
  [[ " ${skipped[*]:-} " != *" $part "* ]] || continue
  selected+=("$part")
done
[[ ${#selected[@]} -gt 0 ]] || die "no part is left to run"

# A release in the middle of a run would spoil both.
deploy_lock
export BM_CHECK_RUN
BM_CHECK_RUN="$(date -u +%Y%m%d-%H%M%S)"
open_run
started=$SECONDS

step "BricksMela check, run $BM_CHECK_RUN"
echo "    server      $(hostname)"
echo "    in service  $(release_current || true) (commit $(release_current_commit || true))"
echo "    checkout    $(source_version) (commit $(repo_commit))"
echo "    profile     $profile"
echo "    parts       ${selected[*]}"
echo "    findings    $RUN_DIR"

# A part that broke down is written into its findings as a failure, and one
# that was not started as not measured: neither is ever a pass. A part that
# claims a failed check, or success, without the findings to show for it
# broke down as well.
broken=() refused=()
for part in "${selected[@]}"; do
  echo
  status=0
  bash "$CHECK_DIR/$part.sh" || status=$?
  case "$status" in
    0) [[ -s "$RUN_DIR/$part.tsv" ]] || status=2 ;;
    1) [[ "$(failed_in "$part")" -gt 0 ]] || status=2 ;;
  esac
  if [[ "$status" -eq 3 ]]; then
    refused+=("$part")
    record "$part" "$(area_of "$part")" "$part.completed" skip "the server had no room for it: the line above says why" "" "The $part part ran"
  elif [[ "$status" -gt 1 ]]; then
    broken+=("$part")
    record "$part" "$(area_of "$part")" "$part.completed" fail "the part stopped before its end" "a complete run" "The $part part ran to its end"
  fi
done

echo
verdict=0
bash "$CHECK_DIR/certificate.sh" || verdict=$?

# The last 30 runs are kept.
find "$CHECK_STATE" -mindepth 1 -maxdepth 1 -type d -name '20*' | sort | head -n -30 | while read -r old; do
  rm -rf "$old"
done
readable_runs

elapsed=$((SECONDS - started))
printf '    The run took %d min %02d s.\n' $((elapsed / 60)) $((elapsed % 60))
[[ ${#broken[@]} -eq 0 ]] || printf '    %sDid not run to the end:%s %s\n' "$c_red" "$c_off" "${broken[*]}"
[[ ${#refused[@]} -eq 0 ]] || printf '    %sNot run, the server had no room:%s %s\n' "$c_yellow" "$c_off" "${refused[*]}"
failures=0
for part in "${selected[@]}"; do
  failures=$((failures + $(failed_in "$part")))
done
if [[ "$failures" -gt 0 || "$verdict" -ne 0 ]]; then
  exit 1
fi
[[ ${#refused[@]} -eq 0 ]] || exit 3
