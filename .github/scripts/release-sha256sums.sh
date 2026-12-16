#!/usr/bin/env bash
set -euo pipefail
shopt -s nullglob
assets=(urnetwork-provider-*.tar.gz urnetwork-monitoring-*.tar.gz urnetwork-miner-*.tar.gz urnet-tools-* urnet-docker-*)
((${#assets[@]})) || { echo "no release assets" >&2; exit 1; }
LC_ALL=C sha256sum -- "${assets[@]}" > SHA256SUMS
