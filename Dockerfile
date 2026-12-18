# syntax=docker/dockerfile:1
#
# Container images for transcode-worker.
#
#   docker build -t transcode-worker .                                  # worker (default, last stage)
#   docker build --target fake-orchestrator -t fake-orchestrator .      # dev/test orchestrator
#   docker build --build-arg VERSION=v1.2.3 ...                         # stamp a version
#   docker buildx build --platform linux/amd64,linux/arm64 ...          # multi-arch (Go cross-compiles natively)
#
# Each binary has its own build stage, so `--target fake-orchestrator` never
# compiles the worker (and vice versa).
#
# Running the worker image:
#   docker run -d --init --name transcode-worker \
#     -e WORKER_ORCHESTRATOR_URL=http://192.168.1.10:8080 -e WORKER_WORKER_ID=my-pc \
#     -e WORKER_BUSY_CPU_PERCENT=0 -e WORKER_BUSY_RAM_PERCENT=0 \
#     -v /mnt/nas:/nas -v transcode-state:/var/lib/transcode-worker \
#     transcode-worker
#   * Keep /var/lib/transcode-worker on a volume: it holds undelivered results
#     and the job-in-progress marker that make restarts lossless.
#   * The busy thresholds are disabled above because a container sees the whole
#     host's CPU/RAM; leave them on when you run the binary directly on a PC.
#   * VAAPI/QSV: add `--device /dev/dri --group-add <render gid>`.
#   * --init (or compose `init: true`) gives the worker a tiny init as PID 1.
#     The image does not bundle tini to avoid running two inits under compose.

ARG GO_VERSION=1.26
ARG ALPINE_VERSION=3.25

# ---------------------------------------------------------------------------
# Go toolchain + module download. Runs on the build machine's architecture
# and cross-compiles for the target, so arm64 images do not need QEMU for Go.
# ---------------------------------------------------------------------------
FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-alpine${ALPINE_VERSION} AS deps
WORKDIR /src
ENV CGO_ENABLED=0 \
    GOTOOLCHAIN=local
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod,id=transcode-gomod \
    go mod download

FROM deps AS build-base
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
ARG COMMIT=
ARG DATE=
ENV GOOS=${TARGETOS} \
    GOARCH=${TARGETARCH}
# Linker flags shared by both binary stages (strip symbols, stamp the version).
RUN mkdir -p /out && printf '%s' "-s -w \
-X github.com/ArthurCRodrigues/transcode-worker/internal/version.Version=${VERSION} \
-X github.com/ArthurCRodrigues/transcode-worker/internal/version.Commit=${COMMIT} \
-X github.com/ArthurCRodrigues/transcode-worker/internal/version.Date=${DATE}" > /ldflags
# A plain COPY (not a bind mount) so the same Dockerfile also builds with
# Podman/Buildah on SELinux hosts. The layer stays in the builder only.
COPY . .

# GOARM comes from TARGETVARIANT (v6/v7) for 32-bit ARM, e.g. older Raspberry Pis.
FROM build-base AS build-worker
ARG TARGETVARIANT
RUN --mount=type=cache,target=/go/pkg/mod,id=transcode-gomod \
    --mount=type=cache,target=/root/.cache/go-build,id=transcode-gobuild \
    if [ "$GOARCH" = arm ] && [ -n "$TARGETVARIANT" ]; then export GOARM="${TARGETVARIANT#v}"; fi; \
    go build -trimpath -buildvcs=false -ldflags "$(cat /ldflags)" -o /out/transcode-worker ./cmd/transcode-worker

FROM build-base AS build-fake-orchestrator
ARG TARGETVARIANT
RUN --mount=type=cache,target=/go/pkg/mod,id=transcode-gomod \
    --mount=type=cache,target=/root/.cache/go-build,id=transcode-gobuild \
    if [ "$GOARCH" = arm ] && [ -n "$TARGETVARIANT" ]; then export GOARM="${TARGETVARIANT#v}"; fi; \
    go build -trimpath -buildvcs=false -ldflags "$(cat /ldflags)" -o /out/fake-orchestrator ./cmd/fake-orchestrator

# ---------------------------------------------------------------------------
# Runtime base: Alpine with a fixed non-root user (uid/gid 10001), so volume
# permissions are predictable across rebuilds and machines.
# ---------------------------------------------------------------------------
FROM alpine:${ALPINE_VERSION} AS runtime-base
ARG VERSION=dev
LABEL org.opencontainers.image.source="https://github.com/ArthurCRodrigues/transcode-worker" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.version="${VERSION}"
RUN apk add --no-cache ca-certificates tzdata \
 && addgroup -S -g 10001 transcode \
 && adduser -S -D -H -u 10001 -G transcode -h /var/lib/transcode-worker -s /sbin/nologin transcode \
 && mkdir -p /nas \
 && chown 10001:10001 /nas

# ---------------------------------------------------------------------------
# fake-orchestrator: in-memory orchestrator for the home lab, demos and CI.
# Jobs live in memory: restarting the container forgets them.
# ---------------------------------------------------------------------------
FROM runtime-base AS fake-orchestrator
LABEL org.opencontainers.image.title="transcode-worker fake orchestrator" \
      org.opencontainers.image.description="In-memory orchestrator for trying transcode-worker at home and in tests"
COPY --from=build-fake-orchestrator /out/fake-orchestrator /usr/local/bin/fake-orchestrator
USER 10001:10001
EXPOSE 8080
STOPSIGNAL SIGTERM
ENTRYPOINT ["fake-orchestrator"]
CMD ["--addr", ":8080", "--nas", "/nas"]

# ---------------------------------------------------------------------------
# worker (default target): the daemon plus ffmpeg/ffprobe. Alpine's ffmpeg
# ships libx264, so software H.264 always works.
# ---------------------------------------------------------------------------
FROM runtime-base AS worker
LABEL org.opencontainers.image.title="transcode-worker" \
      org.opencontainers.image.description="Home transcoding worker: pulls jobs from the orchestrator and publishes HLS to the NAS"
RUN apk add --no-cache ffmpeg \
 && mkdir -p /var/lib/transcode-worker /tmp/transcode-worker \
 && chown 10001:10001 /var/lib/transcode-worker /tmp/transcode-worker \
 && chmod 0750 /var/lib/transcode-worker /tmp/transcode-worker
COPY --from=build-worker /out/transcode-worker /usr/local/bin/transcode-worker
ENV WORKER_NAS_MOUNT_PATH=/nas \
    WORKER_STATE_DIR=/var/lib/transcode-worker \
    WORKER_TEMP_DIR=/tmp/transcode-worker \
    WORKER_LOG_FORMAT=text
WORKDIR /var/lib/transcode-worker
USER 10001:10001
STOPSIGNAL SIGTERM
ENTRYPOINT ["transcode-worker"]
CMD ["run"]
