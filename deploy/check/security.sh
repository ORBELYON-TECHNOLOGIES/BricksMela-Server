#!/usr/bin/env bash
# bm check security: what an outsider can see and try, checked from outside.
#
#   TLS          the certificate is valid and not about to expire; TLS 1.3 is
#                spoken; TLS 1.0 and 1.1 are refused; plain HTTP redirects
#   headers      the security headers are on every answer
#   hidden       readiness, profiling, metrics and source paths are not
#                reachable from the internet
#   origin       a browser on another site is not allowed to read the API
#   tokens       forged, expired and malformed sign-in tokens are refused
#   input        hostile input (SQL, script, path and header tricks) is
#                refused or treated as text, and never causes a server error
#   limits       an oversized body and oversized headers are refused
#
# These are probes of single requests. Nothing here is a flood, a password
# guess or an attempt to get past a control: the checks ask whether the
# controls answer. The firewall and the server's own hardening are the
# subject of "bm verify".
. "$(dirname "$(readlink -f "$0")")/lib.sh"
as_root "$@"
[[ $# -eq 0 ]] || die "usage: bm check security"
live_part security "Security: what an outsider can see and try"
