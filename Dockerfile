# --- Build Stage ---
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine AS builder

# Supported Docker image platforms are linux/amd64 and linux/arm64 only.
# TARGETVARIANT (for example arm/v7 or arm/v6) is not wired because release.yml
# ships no arm/v6 binary and the container runtime scripts support amd64 and
# arm64 only.
ARG TARGETARCH
ARG VERSION=v.unknown
# upstream-style app_version reported to the backend (scripts/compute-app-version.sh); empty falls back to VERSION
ARG APP_VERSION=
WORKDIR /app

# Install build dependencies
RUN apk add --no-cache git gcc musl-dev

# Copy module manifests and the local replace trees first so dependency
# download is a separate cacheable layer (only invalidated when go.mod,
# go.sum, third_party or sctp change). go.mod replaces modules with local
# directories under third_party/ and sctp/, and `go mod download` reads their
# go.mod files, so those trees must be present before it runs.
COPY go.mod go.sum ./
COPY third_party ./third_party
COPY sctp ./sctp

# Download modules once (cached across builds unless manifests change)
RUN go mod download

# Copy the rest of the source
COPY . .

# Build for the target architecture with version injection
RUN GOOS=linux GOARCH=$TARGETARCH CGO_ENABLED=0 \
    go build -trimpath \
    -ldflags "-s -w -X main.Version=${VERSION} -X main.AuthVersion=${APP_VERSION}" \
    -o provider_bin ./provider/
RUN GOOS=linux GOARCH=$TARGETARCH CGO_ENABLED=0 \
    go build -trimpath -ldflags "-s -w -X main.Version=${VERSION}" \
    -o urnet-tools-go ./cmd/urnet-tools/

# --- Final Stage ---
FROM alpine:3.25

# Keep license paths consistent with release archives.
COPY LICENSE THIRD_PARTY_LICENSES.md /usr/share/doc/urnetwork/LICENSES/
COPY third_party/go-yamux/LICENSE third_party/go-yamux/LICENSE-BSD /usr/share/doc/urnetwork/LICENSES/third_party/go-yamux/
COPY sctp/LICENSE /usr/share/doc/urnetwork/LICENSES/sctp/
COPY third_party/go-substrate-rpc-client/LICENSE /usr/share/doc/urnetwork/LICENSES/third_party/go-substrate-rpc-client/
COPY third_party/go-substrate-rpc-client/gethrpc/COPYING third_party/go-substrate-rpc-client/gethrpc/COPYING.LESSER third_party/go-substrate-rpc-client/gethrpc/AUTHORS /usr/share/doc/urnetwork/LICENSES/third_party/go-substrate-rpc-client/gethrpc/

ARG TARGETARCH
ARG VERSION=v.unknown
WORKDIR /app

# Install TechRoy's dependencies
RUN apk update && apk add --no-cache \
    tzdata iputils dos2unix \
    jq tar curl htop wget procps \
    iptables net-tools bind-tools \
    ca-certificates \
    ca-certificates-bundle bash \
    gosu libcap-setcap libcap-getcap \
  && rm -rf /var/cache/apk/*

# Copy TechRoy's scripts from our local docker/scripts folder
COPY docker/scripts/*.sh /app/

# Copy our custom compiled binary
COPY --from=builder /app/provider_bin /app/urnetwork_${TARGETARCH}_stable
COPY --from=builder /app/urnet-tools-go /usr/local/bin/urnet-tools-go

# Set permissions
RUN dos2unix /app/*.sh && chmod +x /app/*.sh

# Expose the proxy-health helper on PATH for `docker exec <c> proxy-health`
RUN ln -sf /app/proxy-health.sh /usr/local/bin/proxy-health
RUN ln -sf /app/proxy-traffic.sh /usr/local/bin/proxy-traffic
RUN ln -sf /app/logs.sh /usr/local/bin/logs
RUN ln -sf /app/urnet-tools-dispatch.sh /usr/local/bin/urnet-tools
RUN ln -sf /app/urnet-tools.sh /usr/local/bin/urnet-tools-sh

# update_verify.sh is sourced by urnet-tools-sh for digest verification.
RUN ln -sf /app/update_verify.sh /usr/local/bin/update_verify.sh
RUN ln -sf /app/jwt_verify.sh /usr/local/bin/jwt_verify.sh

# Expose the provider binary on PATH as `provider` for `docker exec <c> provider <cmd>`
RUN ln -sf /app/urnetwork_${TARGETARCH}_stable /usr/local/bin/provider

# Setup volumes
# State volume: fixed path so operators can mount a single known location.
# Under Pelican the panel writes $URNETWORK_STATE_DIR anyway; keeping the
# VOLUME declaration at /root/.urnetwork preserves default-Docker behavior.
VOLUME ["/root/.urnetwork"]

# Local readiness probe: passes while the provider process is alive.
# 3 retries at 30s intervals tolerates planned exit 75 restarts (5s delay)
# and hot swaps without marking the container unhealthy.
HEALTHCHECK --interval=30s --timeout=5s --start-period=30s --retries=3 \
    CMD ["/app/healthcheck.sh"]

ENTRYPOINT ["/app/entrypoint.sh"]
