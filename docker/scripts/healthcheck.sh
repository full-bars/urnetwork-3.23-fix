#!/bin/sh
# Local container readiness check for Docker HEALTHCHECK.
# Passes while the provider process is running and fails when it is absent.
# Planned exit 75 restarts sleep 5s, and hotswap keeps a successor running;
# Docker retries=3 at interval=30s requires 60s+ of absence before unhealthy.
set -eu

APP_DIR="${APP_DIR:-/app}"
PATTERN="^${APP_DIR}/urnetwork_[^ ]* (auth-)?provide([[:space:]]|$)"

if ! command -v pgrep >/dev/null 2>&1; then
    echo "healthcheck: pgrep unavailable" >&2
    exit 1
fi

if pgrep -f "$PATTERN" >/dev/null 2>&1; then
    exit 0
fi

exit 1
