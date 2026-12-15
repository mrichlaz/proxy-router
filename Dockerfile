# syntax=docker/dockerfile:1
#
# proxy-router: mihomo (Clash Meta) + Go rotation wrapper.
# Multi-arch (linux/amd64, linux/arm64). mihomo and its sha256 are pinned below.

FROM golang:1.27.5-alpine AS build
ARG TARGETOS=linux
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w" -o /out/proxy-router .

FROM alpine:3.25
ARG TARGETARCH
ARG MIHOMO_VERSION=v1.19.35
# sha256 of the pinned release assets (mihomo-linux-<arch>-<version>.gz)
ARG MIHOMO_SHA256_ARM64=c905e5b269be631c0b0335ea23e26693d168f01ffc6bedcd818f6e7fa86fcf94
ARG MIHOMO_SHA256_AMD64=1230ba33f77f9da3a79583a4ebaacf12c4fb61884a4e9f178e96ced3f685f72a

RUN apk add --no-cache ca-certificates \
 && case "${TARGETARCH}" in \
      arm64) sha="${MIHOMO_SHA256_ARM64}" ;; \
      amd64) sha="${MIHOMO_SHA256_AMD64}" ;; \
      *) echo "unsupported TARGETARCH: ${TARGETARCH}" >&2; exit 1 ;; \
    esac \
 && wget -q -O /tmp/mihomo.gz \
      "https://github.com/MetaCubeX/mihomo/releases/download/${MIHOMO_VERSION}/mihomo-linux-${TARGETARCH}-${MIHOMO_VERSION}.gz" \
 && echo "${sha}  /tmp/mihomo.gz" | sha256sum -c - \
 && gzip -dc /tmp/mihomo.gz > /usr/local/bin/mihomo \
 && chmod 0755 /usr/local/bin/mihomo \
 && rm -f /tmp/mihomo.gz \
 && /usr/local/bin/mihomo -v

COPY --from=build /out/proxy-router /usr/local/bin/proxy-router

ENV DATA_DIR=/data \
    MIHOMO_BIN=/usr/local/bin/mihomo \
    MIXED_PORT=7890 \
    CONTROL_PORT=7891 \
    CONTROLLER_PORT=9090 \
    MAX_NODES=2000 \
    REFRESH_INTERVAL=3h \
    PROBE_INTERVAL=60s

RUN mkdir -p /data && chown 65534:65534 /data
USER 65534:65534
EXPOSE 7890 7891
ENTRYPOINT ["/usr/local/bin/proxy-router"]
