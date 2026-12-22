#!/bin/bash
# Section AB's cmd_reachable reports a command that can't reach the control
# socket, and not a command that prints a proxy's own dial error.
set -eu
root=$(cd "$(dirname "$0")" && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
export REPORT="$tmp/report"

{
  # Darwin has no timeout(1); the commands here end by themselves.
  printf '%s\n' 'timeout() { shift; "$@"; }' 'ok() { echo "PASS: $1"; }' 'bad() { echo "FAIL: $1"; }'
  sed -n '/^SOCKET_DIAL_FAILED=/p; /^cmd_reachable() {$/,/^}$/p' "$root/shakedown.sh"
} > "$tmp/functions"
source "$tmp/functions"

says() { printf '%s\n' "$1"; return "$2"; }
expect() {
  local want="$1" name="$2" out
  shift 2
  out=$(cmd_reachable "$name" says "$@" || true)
  case "$out" in
    "$want: "*) ;;
    *) echo "$name: want $want, got: $out" >&2; exit 1 ;;
  esac
}
expect PASS "proxy health" 'proxy[3] down: dial tcp 203.0.113.7:1080: connect: connection refused' 0
expect PASS "status" 'proxy[3] unreachable: SOCKS connection refused' 0
expect FAIL "history" 'dial unix /home/urnet/.urnetwork/provider.sock: connect: no such file or directory' 0
expect FAIL "metrics" 'dial unix /home/urnet/.urnetwork/provider.sock: connect: connection refused' 0
expect FAIL "summary" 'no provider' 1
printf '%s\n' 'section AB cases passed'
