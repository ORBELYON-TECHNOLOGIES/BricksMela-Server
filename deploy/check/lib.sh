#!/usr/bin/env bash
# Shared by the scripts of "bm check": where a run keeps its files, how a
# finding is written down and printed, and how the check image is built and
# started. It is sourced, never run:
#   . "$(dirname "$0")/lib.sh"
#
# A run is a folder under /var/lib/bricksmela/check, named after the time it
# started. Each part leaves one file there, <part>.tsv, one finding per line
# (internal/check/result.go describes the lines); the certificate is built
# from those files. A part that is run by itself gets a run of its own.
CHECK_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
. "$(dirname "$CHECK_DIR")/ops/lib.sh"

CHECK_STATE="$STATE_DIR/check"
CHECK_IMAGE="bricksmela-check"
# The network the live services share (docker-compose.yml, "private").
LIVE_NETWORK="bricksmela_private"
# k6, the second load tool of "bm check load", by version and digest.
K6_IMAGE="grafana/k6:2.4.0@sha256:d41bb79cd8de5a7ad619b53570e3712633e8bff0937010a5c6c57a4747e7a276"

# How a part ends

# A part ends with 0 when every check passed and with 1 when a check failed.
# Two more endings keep "the server failed a check" apart from "the check
# did not happen": 2 when the part broke down, and 3 when it was not started
# because the server had no room for it at that moment. The master books the
# first as a failure and the second as not measured.
die() { printf '%serror%s  %s\n' "$c_red" "$c_off" "$*" >&2; exit 2; }
refuse() { printf '    %snot run%s  %s\n' "$c_yellow" "$c_off" "$*" >&2; exit 3; }
# A command that fails where no failure is expected ends the part as broken
# down, whatever that command's own exit code was: 1 stays reserved for "a
# check failed".
trap 'printf "%sstopped%s  %s, line %s\n" "$c_red" "$c_off" "${BASH_SOURCE[0]##*/}" "$LINENO" >&2; exit 2' ERR

# Who runs it

# The check containers write the findings as root with every capability
# dropped, which works only in a folder that root owns. So every part runs
# as root; started by another user it starts itself again under sudo.
as_root() {
  [[ "$(id -u)" -eq 0 ]] && return 0
  exec sudo -- bash "$(readlink -f "$0")" "$@"
}

# The run

# The master sets these for the parts it starts. A part started by itself
# opens a run of its own.
open_run() {
  if [[ -z "${BM_CHECK_RUN:-}" ]]; then
    BM_CHECK_RUN="$(date -u +%Y%m%d-%H%M%S)"
    BM_CHECK_STANDALONE=1
  fi
  : "${BM_CHECK_PROFILE:=standard}"
  RUN_DIR="$CHECK_STATE/$BM_CHECK_RUN"
  mkdir -p "$RUN_DIR"
  chown 0:0 "$CHECK_STATE" "$RUN_DIR"
  export BM_CHECK_RUN BM_CHECK_PROFILE
}

# The findings stay root's, and everyone on the server may read them: they
# hold measurements and no secret.
readable_runs() { chmod -R a+rX "$CHECK_STATE" 2> /dev/null || true; }

# Ends a part that was started by itself: the findings are made readable and
# the place of the part's file is printed. Inside a master run the master
# does both, once.
close_run() {
  local part="$1"
  [[ -n "${BM_CHECK_STANDALONE:-}" ]] || return 0
  readable_runs
  printf '    Findings: %s\n' "$RUN_DIR/$part.tsv"
  hint "The certificate of a whole run:  bm check"
}

# Room on the server

# Memory the server can give away at this moment, in whole GB.
memory_free() { awk '/^MemAvailable:/ { printf "%d", $2 / 1048576 }' /proc/meminfo; }

# Findings

# One clean field: no tab and no line break.
field() { printf '%s' "$*" | tr '\t\r\n' '   '; }

# record <part> <category> <id> <status> <measured> <wanted> <title>
# Writes one finding and prints it. A pass earns the whole weight, a warning
# half of it, a failure nothing; a skipped check counts on neither side.
record() {
  local part="$1" category="$2" id="$3" status="$4" measured="$5" wanted="$6" title="$7" points word colour
  case "$status" in
    pass) points=1 word=ok colour="$c_green" ;;
    warn) points=0.5 word=attention colour="$c_yellow" ;;
    fail) points=0 word=FAILED colour="$c_red" ;;
    skip) points=0 word=skipped colour='' ;;
    *) die "record: \"$status\" is not pass, warn, fail or skip" ;;
  esac
  printf 'R\t%s\t%s\t%s\t%s\t1\t%s\t%s\t%s\n' "$(field "$category")" "$(field "$id")" "$status" "$points" \
    "$(field "$measured")" "$(field "$wanted")" "$(field "$title")" >> "$RUN_DIR/$part.tsv"
  local line="$title"
  [[ -z "$measured" ]] || line+=": $measured"
  if [[ "$status" == warn || "$status" == fail ]] && [[ -n "$wanted" ]]; then line+=" (wanted $wanted)"; fi
  printf '    %s%-9s%s  %s\n' "$colour" "$word" "$c_off" "$line"
}

# value <part> <name> <number>: a measurement the certificate reads by name.
value() { printf 'V\t%s\t%s\n' "$(field "$2")" "$(field "$3")" >> "$RUN_DIR/$1.tsv"; }

# note <part> <text>: a remark printed under the part on the certificate.
note() { printf 'N\t%s\n' "$(field "$2")" >> "$RUN_DIR/$1.tsv"; }

# Whether a number is at most, or at least, another (they may have decimals).
at_most() { awk -v a="$1" -v b="$2" 'BEGIN { exit !(a + 0 <= b + 0) }'; }
at_least() { awk -v a="$1" -v b="$2" 'BEGIN { exit !(a + 0 >= b + 0) }'; }

# grade_low <part> <category> <id> <value> <good> <bad> <unit> <title>
# For a number that is better when lower: a pass up to good, a failure from
# bad, a warning between the two.
grade_low() {
  local status=warn
  if at_most "$4" "$5"; then status=pass; elif at_least "$4" "$6"; then status=fail; fi
  record "$1" "$2" "$3" "$status" "$4 $7" "at most $5 $7" "$8"
}

# How many checks of a part failed.
failed_in() {
  [[ -f "$RUN_DIR/$1.tsv" ]] || { echo 0; return; }
  awk -F'\t' '$1 == "R" && $4 == "fail" { n++ } END { print n + 0 }' "$RUN_DIR/$1.tsv"
}

# The check image

# The image holds the Go toolchain, the static checkers and the source of
# the checked-out commit with its tests (deploy/check/Dockerfile). It is
# named after the commit, so it is built once for a commit; a checkout with
# changes that are not committed, or whose commit cannot be read, is built
# again every time. Git only reads here: it may not rewrite its index.
check_image() {
  local commit tag changes
  commit="$(repo_commit)"
  tag="$CHECK_IMAGE:$commit"
  changes="$(git --no-optional-locks -c "safe.directory=$REPO_DIR" -C "$REPO_DIR" status --porcelain 2> /dev/null || echo unreadable)"
  if [[ -n "$changes" || ! "$commit" =~ ^[0-9a-f]{7,40}$ ]]; then
    tag="$CHECK_IMAGE:uncommitted"
    docker image rm "$tag" > /dev/null 2>&1 || true
  fi
  if ! docker image inspect "$tag" > /dev/null 2>&1; then
    step "Building the check image for commit $commit (a few minutes the first time)" >&2
    # BuildKit reads the Dockerfile's own ignore file, which keeps the tests
    # in the image and the deploy folder with its secrets out of it.
    DOCKER_BUILDKIT=1 docker build --file "$CHECK_DIR/Dockerfile" --tag "$tag" "$REPO_DIR" > "$RUN_DIR/check-image.log" 2>&1 \
      || die "the check image did not build: $RUN_DIR/check-image.log says why"
    # Images of earlier commits are of no use to anyone.
    docker image ls "$CHECK_IMAGE" --format '{{.Repository}}:{{.Tag}}' | grep -vxF "$tag" | xargs -r docker image rm > /dev/null 2>&1 || true
  fi
  printf '%s\n' "$tag"
}

# checker <network> <command...>: runs the check image with the folder of the
# run mounted at /run-dir. The container may gain no privilege and holds no
# secret; the Go build cache is kept between runs in a volume.
#
# The live services come first: the container has a quarter of their
# processor weight, so it gets the processor only when they leave it free,
# and when the server runs out of memory it is the first to be stopped.
checker() {
  local network="$1"
  shift
  docker run --rm --network "$network" --cap-drop ALL --security-opt no-new-privileges \
    --cpus 4 --cpu-shares 256 --memory 8g --memory-swap 8g --oom-score-adj 800 \
    --volume "$RUN_DIR:/run-dir" --volume bricksmela-check-cache:/root/.cache/go-build \
    "${CHECKER_ARGS[@]}" "$CHECK_TAG" "$@"
}
CHECKER_ARGS=()

# The public address of the API, from the settings file.
public_url() {
  local url
  url="$(sed -n 's/^BM_PUBLIC_BASE_URL=//p' "$ENV_FILE" | tail -n 1)"
  [[ -n "$url" ]] || die "BM_PUBLIC_BASE_URL is not set: bm env set BM_PUBLIC_BASE_URL https://api.example.com"
  printf '%s\n' "${url%/}"
}

# What a part of the live server needs before it can say anything.
require_service() {
  service_running api1 || service_running api2 \
    || die "the API is not in service, so there is nothing to check: bm release"
}

# How often the speed part times each address, by profile.
samples() {
  case "$BM_CHECK_PROFILE" in
    quick) echo 10 ;;
    full) echo 60 ;;
    *) echo 30 ;;
  esac
}

# live_part <part> <heading> [flags of the check program]
# The parts that question the server from outside (features, security,
# speed) differ only in what the check program asks. It runs on the live
# services' network, so it reaches the public address through Cloudflare, as
# a visitor does, and each API instance directly. It is a visitor who is
# not signed in: it reads, and what it sends that is not a read is refused
# by the API by design. Like any visitor's, its searches and the listing
# pages it opens are counted in the statistics (run.sh says how many). The
# part ends here, with 0 or with 1 when a check failed.
live_part() {
  local part="$1" heading="$2" status=0
  shift 2
  open_run
  rm -f "$RUN_DIR/$part.tsv"
  require_service
  step "$heading"
  CHECK_TAG="$(check_image)"
  checker "$LIVE_NETWORK" check "$part" -dir /run-dir -public "$(public_url)" \
    -instances http://api1:8080,http://api2:8080 -run "$BM_CHECK_RUN" "$@" || status=$?
  [[ "$status" -le 1 ]] || die "the $part checks could not run; the lines above say why"
  close_run "$part"
  exit "$status"
}

# Text as it is written into a form or a URL.
urlencode() {
  local text="$1" out='' char i
  for ((i = 0; i < ${#text}; i++)); do
    char="${text:i:1}"
    case "$char" in
      [a-zA-Z0-9.~_-]) out+="$char" ;;
      *) out+="$(printf '%%%02X' "'$char")" ;;
    esac
  done
  printf '%s' "$out"
}

# A query to VictoriaMetrics, asked from the Nginx container, which is on the
# private network and has wget. Prints the one value, or nothing when the
# query has no result or monitoring does not answer.
metric() {
  compose exec -T nginx wget -q -O - --post-data "query=$(urlencode "$1")" http://victoriametrics:8428/api/v1/query 2> /dev/null \
    | sed -n 's/.*"value":\[[0-9.e+]*,"\([^"]*\)"\].*/\1/p' | head -n 1 || true
}
