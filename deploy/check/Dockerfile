# The image "bm check" works with: the Go toolchain of the release build,
# the static checkers, and the source of the checked-out commit with its
# tests. It is built on the server by deploy/check/lib.sh, from the top of
# the repository:
#   docker build --file deploy/check/Dockerfile --tag bricksmela-check:<commit> .
#
# The base image is the one the release is built with (Dockerfile at the top
# of the repository): the tests run on the compiler that builds the product.
# The checkers are open source and pinned to a version; the Go module
# checksum database verifies what is downloaded.
#   staticcheck   MIT            honnef.co/go/tools
#   gosec         Apache-2.0     github.com/securego/gosec
#   govulncheck   BSD-3-Clause   golang.org/x/vuln
FROM golang:1.27.5-trixie@sha256:9e90ede802d84ae4c908cea5ebd9751386bd5c925d94e51c45b38844341e4e50
ENV GOBIN=/usr/local/bin
RUN go install honnef.co/go/tools/cmd/staticcheck@v0.8.2 \
 && go install github.com/securego/gosec/v2/cmd/gosec@v2.30.0 \
 && go install golang.org/x/vuln/cmd/govulncheck@v1.10.0
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# The "nodynamic" tag is the one the release is built with (see the top
# Dockerfile); the checks must compile what is shipped.
ENV GOFLAGS=-tags=nodynamic
RUN go build -o /usr/local/bin/check ./cmd/check
