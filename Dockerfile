# BricksMela API, worker and migrate in one small image (section 32).
# Build: docker build --build-arg BM_VERSION=<version> -t bricksmela-backend:<version> .
FROM golang:1.27.5-trixie AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# Static binaries, no cgo, symbols stripped. -trimpath and an empty build ID
# keep the build machine's paths out of the binaries and make two builds of
# the same source and version identical. The version is written into the
# binaries: they report it at start and as bm_build_info on /metrics, so
# what runs can be compared with what was meant to be deployed.
#
# The "nodynamic" tag belongs to the WebP library (github.com/gen2brain/webp).
# Without it the library looks for a system libwebp at run time, and the code
# that does the looking makes every program ask for the system loader
# (ld-linux), which the final image does not have: the programs then fail to
# start with "no such file or directory". With the tag the library uses its
# built-in Go encoder, which is what it falls back to anyway when no system
# libwebp is installed.
ARG BM_VERSION=dev
ENV CGO_ENABLED=0
RUN go build -trimpath -buildvcs=false -tags nodynamic \
      -ldflags="-s -w -buildid= -X bricksmela/backend/internal/platform/config.buildVersion=${BM_VERSION}" \
      -o /out/ ./cmd/api ./cmd/worker ./cmd/migrate
# Stop the build here if a program is not static, instead of finding out when
# its container will not start. A static program has no INTERP header.
RUN for program in /out/*; do \
      headers="$(readelf --program-headers --wide "$program")" || exit 1; \
      case "$headers" in *INTERP*) \
        echo "$program is not a static program: it cannot start in the final image" >&2; exit 1 ;; \
      esac; \
    done

# Distroless: no shell, no package manager, runs as an unprivileged user.
FROM gcr.io/distroless/static-debian13:nonroot
COPY --from=build /out/ /app/
USER nonroot:nonroot
EXPOSE 8080
ENTRYPOINT ["/app/api"]
