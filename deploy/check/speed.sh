#!/usr/bin/env bash
# bm check speed: how fast the live server answers, one request at a time.
#
# Each of the busiest read addresses is called a number of times, one call
# after the other with a pause between them, through the public address (the
# way a visitor's phone does) and on each API instance directly:
#
#   time to answer     the median, p95 and p99 a visitor sees, Cloudflare and
#                      the network included
#   the API's own time what the API reports in its Server-Timing header, held
#                      against the targets of the specification
#   a first request    one on a new connection, TLS handshake included
#   smoothness         how far the slowest answers are from the usual one,
#                      and the Apdex score
#   instances          whether the two instances are equally fast
#
# This is not a load test: at most one request is in flight, and the number
# of requests stays far below the API's limits for one visitor. What the
# server does under load is measured by "bm check load", on a copy.
#
#   bm check speed               30 calls per address
#   bm check speed --samples 60  another number, 5 to 200
. "$(dirname "$(readlink -f "$0")")/lib.sh"
as_root "$@"

count=''
while [[ $# -gt 0 ]]; do
  case "$1" in
    --samples)
      [[ "${2:-}" =~ ^[0-9]+$ ]] && (($2 >= 5 && $2 <= 200)) || die "--samples takes a number from 5 to 200"
      count="$2"
      shift 2
      ;;
    *) die "usage: bm check speed [--samples N]" ;;
  esac
done
: "${BM_CHECK_PROFILE:=standard}"
live_part speed "Speed: one request at a time, through the public address and on each instance" -samples "${count:-$(samples)}"
