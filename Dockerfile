# syntax=docker/dockerfile:1.7
#
# Dockerfile
# Multi-architecture build supporting AMD64 and ARM64
# Uses QEMU emulation for cross-platform builds with CGO
#
# Used by:
#   - compose.yaml                         (local development)
#   - .github/workflows/ci.yaml            (Docker Build & Test)
#   - .github/workflows/docker-publish.yml (release images, linux/amd64 + linux/arm64)
#   - .github/workflows/deploy-gitops.yml  (gitops-platform: cts-api / snowflake-emulator, linux/amd64)

# Stage 1: Build
# Note: Do NOT use --platform=$BUILDPLATFORM here
# CGO requires native compilation, QEMU will emulate the target platform
FROM golang:1.26-bookworm AS builder

WORKDIR /src

RUN --mount=type=bind,source=go.mod,target=go.mod,ro \
    --mount=type=bind,source=go.sum,target=go.sum,ro \
    --mount=type=cache,target=/go/pkg/mod \
    go mod download

# Build the application with CGO for DuckDB
# Native build on each platform (emulated via QEMU for cross-platform)
RUN --mount=type=bind,source=.,target=/src,ro \
    --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=1 go build \
      -trimpath \
      -buildvcs=false \
      -ldflags="-s -w" \
      -o /snowflake-emulator \
      ./cmd/server

# Stage 2: Runtime
FROM debian:bookworm-slim

ARG VERSION=dev
ARG COMMIT=unknown

LABEL org.opencontainers.image.title="snowflake-emulator" \
      org.opencontainers.image.description="Snowflake emulator backed by DuckDB" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${COMMIT}" \
      org.opencontainers.image.licenses="MIT"

# Install runtime dependencies, health check tools and an init process
# (tini forwards SIGTERM so DuckDB can close its database file cleanly on `docker stop`)
RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates \
    curl \
    tini \
    && rm -rf /var/lib/apt/lists/*

# Create non-root user for security.
# UID/GID 10001 match the gitops-platform StatefulSet (apps/cts-api/base/snowflake-emulator.yaml):
#   runAsUser: 10001, runAsGroup: 10001, fsGroup: 10001, readOnlyRootFilesystem: true
RUN groupadd -g 10001 snowflake \
    && useradd -u 10001 -g 10001 -d /nonexistent -s /usr/sbin/nologin --no-create-home snowflake

WORKDIR /app

COPY --from=builder --chmod=0755 /snowflake-emulator .

RUN mkdir -p /data/stages \
    && chown -R 10001:10001 /data

USER 10001:10001

# Defaults match README / Makefile: in-memory DB.
# For persistence (compose.yaml, Kubernetes): DB_PATH=/data/snowflake.db + a volume on /data
# HOME=/tmp: the only writable path besides /data when the root filesystem is read-only
ENV PORT=8080 \
    DB_PATH=":memory:" \
    STAGE_DIR="/data/stages" \
    HOME=/tmp

EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=10s --start-period=5s --retries=3 \
    CMD curl -f http://localhost:${PORT}/health || exit 1

ENTRYPOINT ["/usr/bin/tini", "--", "./snowflake-emulator"]
