#!/usr/bin/env bash
# bm check features: every route of the API answers as it is specified to.
#
#   routes       each of the API's routes is called once without signing in:
#                an open route must answer, a route behind a sign-in must
#                refuse, and none may answer with a server error. The list of
#                routes is internal/check/routes.tsv, which a test holds to
#                the router, so a new route cannot be left out
#   data         the public answers hold what the apps need: configuration,
#                plans, legal texts, places, and a real search and listing
#                when the server has listings
#   refusals     wrong input is refused with the right error, in the API's
#                error format, with a request ID
#   unusual      odd but legal requests (long values, strange encodings,
#                wrong methods, unknown fields) never cause a server error
#   instances    both API instances answer, and answer the same
#
# The checks sign in as nobody, so they cannot read private data, and every
# write they attempt is refused before it reaches the database. The complete
# sign-in, payment and messaging flows are exercised by the integration
# tests of "bm check code", against a throwaway database.
. "$(dirname "$(readlink -f "$0")")/lib.sh"
as_root "$@"
[[ $# -eq 0 ]] || die "usage: bm check features"
live_part features "Features: every route, through the public address and on each instance"
