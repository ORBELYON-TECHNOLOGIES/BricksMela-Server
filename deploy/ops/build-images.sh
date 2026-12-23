#!/usr/bin/env bash
# Builds the images of the checked-out source. Their version is the VERSION
# file at the top of the repository:
#   bricksmela-backend:<version>   API, worker and migrate (Dockerfile)
#   bricksmela-safety:<version>    photo safety service (safety/Dockerfile)
#   bricksmela-postgres:18-3.7     PostgreSQL + PostGIS + pgBackRest (deploy/postgres)
#
#   bm build             builds the version of the checkout
#   bm build --replace   builds it again, from the commit now checked out
#
# "bm release" calls this. Building changes nothing that is running:
# "bm deploy" puts the version into service. A version that is built is not
# built again by accident: --replace says that the code under its number is
# meant to change, which is for the time before the version is public.
# After that a fix raises the number in the VERSION file.
. "$(dirname "$0")/lib.sh"
require_docker "$@"

usage="usage: bm build [--replace]   (the version is the VERSION file of the checkout)"
replace=false
[[ $# -le 1 ]] || die "$usage"
case "${1:-}" in
  "") ;;
  --replace) replace=true ;;
  *) die "$usage" ;;
esac

version="$(source_version)"
commit="$(repo_commit)"
if ! $replace && docker image inspect "bricksmela-backend:$version" >/dev/null 2>&1; then
  die "version $version is already built, from commit $(image_commit "$version"):  bm deploy  puts it into service,  bm build --replace  builds it again from commit $commit"
fi
if [[ -n "$(git -c "safe.directory=$REPO_DIR" -C "$REPO_DIR" status --porcelain 2>/dev/null)" ]]; then
  warn "the checkout has changes that are not committed: this image will not match commit $commit"
fi

step "Building $version from commit $commit"
cd "$REPO_DIR"
docker build --label "org.opencontainers.image.revision=$commit" --tag "bricksmela-backend:$version" .
docker build --label "org.opencontainers.image.revision=$commit" --tag "bricksmela-safety:$version" safety
# The database image keeps one name across versions. Docker's build record
# (provenance) is new on every build and would give an unchanged image a new
# ID, and Compose restarts a service whose image ID changed: without it the
# database restarts only when deploy/postgres itself changed.
docker build --provenance=false --tag "$POSTGRES_IMAGE" deploy/postgres

step "Built"
docker image ls --filter 'reference=bricksmela-*'
hint "Put it into service:  bm deploy"
