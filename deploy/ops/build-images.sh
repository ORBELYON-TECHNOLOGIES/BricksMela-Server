#!/usr/bin/env bash
# Builds the images of one version from the checked-out source:
#   bricksmela-backend:<version>   API, worker and migrate (Dockerfile)
#   bricksmela-safety:<version>    photo safety service (safety/Dockerfile)
#   bricksmela-postgres:18-3.7     PostgreSQL + PostGIS + pgBackRest (deploy/postgres)
#
#   bm build 1.4.0
#
# Building changes nothing that is running: "bm deploy 1.4.0" puts it into
# service. A version is built once: the same number always means the same
# code, so a fix gets a new number.
. "$(dirname "$0")/lib.sh"
require_docker "$@"

version="${1:-}"
[[ -n "$version" ]] || die "usage: bm build <version>"
valid_version "$version"
if docker image inspect "bricksmela-backend:$version" >/dev/null 2>&1; then
  die "version $version is already built: choose the next number (in service: $(release_current))"
fi

commit="$(repo_commit)"
if [[ -n "$(git -c "safe.directory=$REPO_DIR" -C "$REPO_DIR" status --porcelain 2>/dev/null)" ]]; then
  warn "the checkout has changes that are not committed: this image will not match commit $commit"
fi

step "Building $version from commit $commit"
cd "$REPO_DIR"
docker build --build-arg "BM_VERSION=$version" --label "org.opencontainers.image.revision=$commit" \
  --tag "bricksmela-backend:$version" .
docker build --label "org.opencontainers.image.revision=$commit" --tag "bricksmela-safety:$version" safety
# The database image keeps one tag across versions. Docker's build record
# (provenance) is new on every build and would give an unchanged image a new
# ID, and Compose restarts a service whose image ID changed: without it the
# database restarts only when deploy/postgres itself changed.
docker build --provenance=false --tag "$POSTGRES_IMAGE" deploy/postgres

step "Built"
docker image ls --filter 'reference=bricksmela-*'
echo "    Put it into service:  bm deploy $version"
