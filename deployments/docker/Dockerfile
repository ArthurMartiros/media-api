# syntax=docker/dockerfile:1
#
# Production image for media-api.
#
#   docker build -f deployments/docker/Dockerfile -t media-api:local .
#
# - Multi-stage: the runtime image contains only a static binary on
#   distroless/static (no shell, no package manager, no dev tools).
# - Runs as the distroless "nonroot" user (65532).
# - Never contains private keys: .dockerignore allow-lists Go sources only,
#   and the CloudFront key is mounted at runtime (read-only secret) or read
#   from AWS Secrets Manager.
# - Reproducible: base images pinned by digest, -trimpath, no VCS stamping,
#   empty build ID.

ARG GO_IMAGE=golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280
ARG RUNTIME_IMAGE=gcr.io/distroless/static-debian13:nonroot@sha256:aafe993665bf6200db38a02c11a9351e782a84b6a45e7f33b6695638c88e3931

FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS build
WORKDIR /src

ENV CGO_ENABLED=0 \
    GOTOOLCHAIN=local \
    GOFLAGS=-mod=readonly

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download && go mod verify

COPY cmd/api ./cmd/api
COPY internal ./internal
COPY pkg ./pkg

ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    GOOS=$TARGETOS GOARCH=$TARGETARCH go build \
      -trimpath -buildvcs=false \
      -ldflags="-s -w -buildid= -X main.version=${VERSION}" \
      -o /out/media-api ./cmd/api

FROM ${RUNTIME_IMAGE}
ARG VERSION=dev
LABEL org.opencontainers.image.title="media-api" \
      org.opencontainers.image.description="Authenticated CloudFront signed-cookie issuer for private HLS video" \
      org.opencontainers.image.version="${VERSION}"

COPY --from=build /out/media-api /usr/local/bin/media-api

USER 65532:65532
EXPOSE 8080
ENV APP_PORT=8080

# The binary implements its own probe (distroless has no curl/wget).
HEALTHCHECK --interval=30s --timeout=3s --start-period=10s --retries=3 \
  CMD ["/usr/local/bin/media-api", "healthcheck"]

# Exec form: the Go process is PID 1 and receives SIGTERM directly; it
# drains in-flight requests for APP_SHUTDOWN_TIMEOUT_SECONDS.
ENTRYPOINT ["/usr/local/bin/media-api"]
