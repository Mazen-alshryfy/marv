# syntax=docker/dockerfile:1@sha256:572cebbc2b15e6f84c077742952674889cb63cd5e9b80abdffcbe587b6f19183

# Digest-pinned bases: the CI job containers (_build-test.yaml, _audit.yaml and
# ci.yaml's lint job) carry the same golang digest, so tests run against the
# exact toolchain that builds the shipped binary. `scripts/lint.sh` fails
# if the four references ever differ; bump them together.
#
# --platform=$BUILDPLATFORM runs the Go compiler natively on the builder host
# and cross-compiles via GOOS/GOARCH (CGO_ENABLED=0), so multi-arch builds
# (linux/amd64, linux/arm64) need no QEMU or arm64 builder.
FROM --platform=$BUILDPLATFORM golang:1.27-bookworm@sha256:ce59b41415e2524ae99926fe1f37ce48ba8c194dcbd2a56a65436cdcefa2bd34 AS builder
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY cmd/ ./cmd/
COPY internal/ ./internal/

# Bare ARGs (no defaults): BuildKit only injects automatic platform values
# when a stage ARG has no default.
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=""
RUN CGO_ENABLED=0 GOOS=${TARGETOS:?} GOARCH=${TARGETARCH:?} \
    go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/marv ./cmd/marv

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=builder /out/marv /usr/local/bin/marv

EXPOSE 8080 9090
ENTRYPOINT ["/usr/local/bin/marv"]
CMD ["-config", "/etc/marv/marv.yaml"]
