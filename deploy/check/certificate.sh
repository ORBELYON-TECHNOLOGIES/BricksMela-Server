#!/usr/bin/env bash
# bm check certificate: the certificate of a run.
#
# The certificate grades what the parts of a run found, in eight areas:
# correctness, security, speed, smoothness, capacity under load, stability,
# load balance and failover, and server health. It gives each a score, an
# overall score with a grade, and a verdict:
#
#   CERTIFIED               every area measured, nothing failed, nothing
#                           needs attention, score of 90 or more
#   CERTIFIED WITH REMARKS  every area measured, nothing failed, 75 or more
#   NOT CERTIFIED           a check failed, or the score is under 75
#   INCOMPLETE              an area was not measured (a quick run, one part)
#
# It also sets the measurements beside targets that Google, Amazon and
# others have published (response-time guidance, service level agreements,
# the Apdex standard), each with its source. Those are published numbers,
# not measurements of those companies' systems, and the certificate lists
# what a single server cannot have, whatever it measures.
#
#   bm check certificate          the certificate of the latest run
#   bm check certificate <run>    of the run with this name (bm check history)
#
# The file is certificate.md in the folder of the run.
. "$(dirname "$(readlink -f "$0")")/lib.sh"
as_root "$@"
[[ $# -le 1 ]] || die "usage: bm check certificate [run]"

# Runs that hold findings, oldest first.
runs() {
  local dir
  for dir in "$CHECK_STATE"/*/; do
    [[ -n "$(find "$dir" -maxdepth 1 -name '*.tsv' ! -name scores.tsv -print -quit 2> /dev/null)" ]] || continue
    basename "$dir"
  done | sort
}

# Called by the master, the certificate of its run is built. Called by
# hand, the certificate of a finished run is shown, and built first when
# the run has none yet (its parts were started one by one).
if [[ -z "${BM_CHECK_RUN:-}" ]]; then
  run="${1:-$(runs | tail -n 1)}"
  [[ -n "$run" ]] || die "no run has been made yet: bm check"
  [[ "$run" =~ ^[0-9]{8}-[0-9]{6}$ && -d "$CHECK_STATE/$run" ]] || die "there is no run \"$run\": bm check history lists them"
  if [[ -s "$CHECK_STATE/$run/summary.txt" ]]; then
    cat "$CHECK_STATE/$run/summary.txt"
    printf '    Certificate: %s\n' "$CHECK_STATE/$run/certificate.md"
    exit 0
  fi
  BM_CHECK_RUN="$run"
fi
open_run

step "Certificate"
previous="$(runs | awk -v run="$BM_CHECK_RUN" '$0 < run' | while read -r name; do
  [[ ! -f "$CHECK_STATE/$name/scores.tsv" ]] || echo "$name"
done | tail -n 1)"
CHECK_TAG="$(check_image)"
arguments=(check certificate -dir /run-dir -server "$(hostname)" -address "$(public_url)"
  -version "$(release_version)" -commit "$(release_current_commit)" -run "$BM_CHECK_RUN" -profile "$BM_CHECK_PROFILE")
if [[ -n "$previous" ]]; then
  CHECKER_ARGS=(--volume "$CHECK_STATE/$previous:/previous:ro")
  arguments+=(-previous /previous)
fi
# The summary takes its place only when the certificate was written: a run
# without one must not look as if it had one.
status=0
rm -f "$RUN_DIR/summary.txt"
checker none "${arguments[@]}" > "$RUN_DIR/summary.part" || status=$?
if [[ "$status" -gt 1 || ! -s "$RUN_DIR/summary.part" || ! -s "$RUN_DIR/certificate.md" ]]; then
  rm -f "$RUN_DIR/summary.part"
  die "the certificate could not be written: the run's findings are in $RUN_DIR"
fi
mv "$RUN_DIR/summary.part" "$RUN_DIR/summary.txt"
cat "$RUN_DIR/summary.txt"
printf '    Certificate: %s\n' "$RUN_DIR/certificate.md"
readable_runs
exit "$status"
