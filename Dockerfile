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
ARG BM_VERSION=dev
ENV CGO_ENABLED=0
RUN go build -trimpath -buildvcs=false \
      -ldflags="-s -w -buildid= -X bricksmela/backend/internal/platform/config.buildVersion=${BM_VERSION}" \
      -o /out/ ./cmd/api ./cmd/worker ./cmd/migrate

# Distroless: no shell, no package manager, runs as an unprivileged user.
FROM gcr.io/distroless/static-debian13:nonroot
COPY --from=build /out/ /app/
USER nonroot:nonroot
EXPOSE 8080
ENTRYPOINT ["/app/api"]
