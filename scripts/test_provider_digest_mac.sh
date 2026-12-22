#!/bin/sh
# Runs the macOS installer's archive digest check against a local file.
set -eu
here=$(cd "$(dirname "$0")" && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
pr_warn() { :; }
pr_err() { :; }
eval "$(sed -n '/^check_provider_digest() {$/,/^}$/p' "$here/Provider_Install_Mac.sh")"
printf 'archive' > "$tmp/a"
good=$(openssl dgst -sha256 "$tmp/a" | awk '{print $NF}')
check_provider_digest "$tmp/a" "sha256:$good" || { echo "FAIL: matching digest refused"; exit 1; }
check_provider_digest "$tmp/a" "" || { echo "FAIL: release without a digest refused"; exit 1; }
if check_provider_digest "$tmp/a" "sha256:0000"; then echo "FAIL: wrong digest accepted"; exit 1; fi
echo "PASS: provider digest check"
