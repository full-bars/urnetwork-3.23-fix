#!/usr/bin/env bash
set -euo pipefail
# go mod tidy may download modules that the module cache lacks. The version
# check and the build run with GOPROXY=off, so a missing module fails there.

root=$(cd "$(dirname "$0")/.." && pwd)
base=${1:-26e11bf5936f939513e48fe1e40acc24897df5bf}
old_quic=v0.64.1
new_quic=v0.66.0
tmp=$(mktemp -d)
server_pid=
cleanup() {
  if [[ -n "$server_pid" ]]; then kill "$server_pid" 2>/dev/null || true; wait "$server_pid" 2>/dev/null || true; fi
  rm -rf "$tmp"
}
trap cleanup EXIT
mkdir -p "$tmp/base" "$tmp/old" "$tmp/new"
git -C "$root" archive "$base" | tar -x -C "$tmp/base"
for side in old new; do cp "$root"/testdata/interop/{main.go,go.mod,go.sum} "$tmp/$side/"; done
build_side() {
  local side=$1 source=$2 version=$3
  (cd "$tmp/$side"; GOWORK=off go mod edit -replace "github.com/urnetwork/connect=$source" -require "github.com/quic-go/quic-go@$version"; GOWORK=off go mod tidy; actual=$(GOPROXY=off GOWORK=off go list -m -f '{{.Version}}' github.com/quic-go/quic-go); [[ "$actual" == "$version" ]] || { echo "expected quic-go $version, got $actual" >&2; exit 1; }; GOPROXY=off GOWORK=off go build -buildvcs=false -p 2 -o "$tmp/$side-bin" .)
}
build_side old "$tmp/base" "$old_quic"
build_side new "$root" "$new_quic"
run_case() {
  local label=$1 srv=$2 cli=$3 carrier=$4 scenario=$5 port=
  "$tmp/$srv-bin" -mode server -carrier "$carrier" -scenario "$scenario" >"$tmp/server.out" 2>"$tmp/server.err" &
  server_pid=$!
  for _ in $(seq 1 100); do
    if grep -q '^READY ' "$tmp/server.out"; then port=$(awk '/^READY / {print $2; exit}' "$tmp/server.out"); break; fi
    if ! kill -0 "$server_pid" 2>/dev/null; then break; fi
    sleep 0.1
  done
  if [[ -z "$port" ]]; then cat "$tmp/server.err"; echo "FAIL $label: server did not become ready"; return 1; fi
  echo "Testing $label"
  "$tmp/$cli-bin" -mode client -carrier "$carrier" -scenario "$scenario" -port "$port" -payload "interop-$label"
  kill "$server_pid" 2>/dev/null || true
  wait "$server_pid" 2>/dev/null || true
  server_pid=
}
run_case quic-new-old old new quic echo
run_case quic-old-new new old quic echo
run_case quic-new-new new new quic echo
run_case dns-new-old old new dns echo
run_case dns-old-new new old dns echo
run_case dns-new-new new new dns echo
for scenario in slow 429-seconds 429-date refuse-secret early-refuse; do
  run_case "$scenario-new-old" old new quic "$scenario"
  run_case "$scenario-old-new" new old quic "$scenario"
done
echo 'All 16 interop cases passed'
