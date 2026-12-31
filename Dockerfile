# syntax=docker/dockerfile:1@sha256:572cebbc2b15e6f84c077742952674889cb63cd5e9b80abdffcbe587b6f19183
FROM --platform=$BUILDPLATFORM golang:1.26-alpine@sha256:4d2cf55d41880773be5cf6ad35fbdd53d3555d44e476a7892594482eac973bbe AS builder

ARG TARGETOS=linux
ARG TARGETARCH=amd64

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
    go build -trimpath -ldflags="-s -w" -o /out/gphotos-takeout-sync ./cmd/gphotos-takeout-sync

FROM alpine:3.25@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc

LABEL org.opencontainers.image.title="gphotos-takeout-sync" \
      org.opencontainers.image.description="Mirror a Google Photos library into a self-hosted Immich server via scheduled Google Takeout, rclone, and immich-go." \
      org.opencontainers.image.source="https://github.com/jasonm4130-labs/gphotos-takeout-sync" \
      org.opencontainers.image.licenses="MIT"

SHELL ["/bin/ash", "-o", "pipefail", "-c"]

ARG TARGETARCH=amd64

# Pinned tool versions (Renovate-tracked via the comment annotations below).
# renovate: datasource=github-releases depName=simulot/immich-go
ARG IMMICH_GO_VERSION=0.32.0
# renovate: datasource=github-releases depName=aptible/supercronic
ARG SUPERCRONIC_VERSION=0.2.52
ARG SUPERCRONIC_SHA256_AMD64=5adff01c5a797663948e656d2b61d10932369ee437eb5cb54fa872b2960f222b
ARG SUPERCRONIC_SHA256_ARM64=c0576a8eb092e3f79108ed0a2155a25c7766af78456e5a6070e54757ef513bfe

RUN apk add --no-cache \
      bash \
      ca-certificates \
      rclone \
      su-exec \
      tini \
      tzdata \
    && apk add --no-cache --virtual .build-deps curl

# immich-go — verified against the release's own checksums.txt.
WORKDIR /tmp
RUN set -eux; \
    case "${TARGETARCH}" in \
      amd64) IMMICH_ARCH="x86_64" ;; \
      arm64) IMMICH_ARCH="arm64" ;; \
      *) echo "unsupported TARGETARCH: ${TARGETARCH}" >&2; exit 1 ;; \
    esac; \
    curl -fsSL -O \
      "https://github.com/simulot/immich-go/releases/download/v${IMMICH_GO_VERSION}/immich-go_Linux_${IMMICH_ARCH}.tar.gz"; \
    curl -fsSL -O \
      "https://github.com/simulot/immich-go/releases/download/v${IMMICH_GO_VERSION}/checksums.txt"; \
    grep "immich-go_Linux_${IMMICH_ARCH}.tar.gz" checksums.txt | sha256sum -c -; \
    tar -xzf "immich-go_Linux_${IMMICH_ARCH}.tar.gz" immich-go; \
    install -m 0755 immich-go /usr/local/bin/immich-go; \
    rm -rf /tmp/*
WORKDIR /

# supercronic — verified against the per-arch binary SHA-256.
RUN set -eux; \
    case "${TARGETARCH}" in \
      amd64) SUPERCRONIC_SHA256="${SUPERCRONIC_SHA256_AMD64}" ;; \
      arm64) SUPERCRONIC_SHA256="${SUPERCRONIC_SHA256_ARM64}" ;; \
      *) echo "unsupported TARGETARCH: ${TARGETARCH}" >&2; exit 1 ;; \
    esac; \
    curl -fsSL -o /usr/local/bin/supercronic \
      "https://github.com/aptible/supercronic/releases/download/v${SUPERCRONIC_VERSION}/supercronic-linux-${TARGETARCH}"; \
    echo "${SUPERCRONIC_SHA256}  /usr/local/bin/supercronic" | sha256sum -c -; \
    chmod 0755 /usr/local/bin/supercronic; \
    apk del .build-deps

COPY --from=builder --chmod=0755 /out/gphotos-takeout-sync /usr/local/bin/gphotos-takeout-sync
COPY --chmod=0755 sync.sh /usr/local/bin/sync.sh
COPY --chmod=0755 entrypoint.sh /usr/local/bin/entrypoint.sh

ENV SYNC_SOURCE=drive \
    IMMICH_SERVER=http://immich-server:2283 \
    RCLONE_REMOTE=gdrive:Takeout \
    CRON_SCHEDULE="0 4 5 */2 *" \
    WORK_DIR=/work \
    STAGE_DIR=/work/stage \
    STAGE_FLUSH_BYTES=4294967296 \
    STAGE_HARD_CAP_BYTES=7516192768 \
    IMMICH_CONCURRENT_TASKS=4 \
    LOCAL_PATH=/backfill \
    DRY_RUN=0 \
    PUID=99 \
    PGID=100 \
    UMASK=002

VOLUME ["/work"]

HEALTHCHECK --interval=5m --timeout=10s --start-period=30s --retries=3 \
  CMD ["/bin/sh", "-c", "pidof supercronic >/dev/null 2>&1 || exit 1"]

ENTRYPOINT ["/sbin/tini", "--", "/usr/local/bin/entrypoint.sh"]
CMD ["cron"]
