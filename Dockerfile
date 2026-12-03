# syntax=docker/dockerfile:1

FROM golang:1.27-bookworm AS builder
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY cmd/ ./cmd/
COPY internal/ ./internal/

ARG TARGETOS=linux
ARG TARGETARCH=amd64
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w" -o /out/marv ./cmd/marv

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=builder /out/marv /usr/local/bin/marv

EXPOSE 8080 9090
ENTRYPOINT ["/usr/local/bin/marv"]
CMD ["-config", "/etc/marv/marv.yaml"]
