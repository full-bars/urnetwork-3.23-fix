#!/bin/bash
# Exercise the shakedown probes without Docker or a provider.
set -eu
cd "$(dirname "$0")"
source <(sed -n '/^provider_pid() {$/,/^}$/p; /^running_version() {$/,/^}$/p' docker-shakedown.sh)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir "$tmp/42"
touch "$tmp/provider" "$tmp/previous"
ln -s "$tmp/provider" "$tmp/42/exe"
docker() {
  [[ $1 == exec && $2 == fixture ]] || return 1
  if [[ $3 == pgrep ]]; then printf '%s\n' "$pids"; return; fi
  [[ $3 == bash && $4 == -c ]] || return 1
  local probe=${5//\/proc\//$tmp/}
  probe=${probe//\/usr\/local\/bin\/provider/$tmp/provider}
  provider() { echo "$mock_version"; return "$rc"; }
  set -- "$7"
  eval "$probe"
}
reject() {
  if running_version fixture 42; then echo "unexpected confirmation: $1" >&2; exit 1; fi
}
pids=42
mock_version=v3.23.0-fix.37.4
rc=0
[[ $(running_version fixture 42) == "$mock_version" ]]
rc=1
reject "failed version command"
rc=0
pids=$'42\n43'
reject "ambiguous process"
pids=43
reject "restarted process"
pids=42
ln -sfn "$tmp/previous" "$tmp/42/exe"
reject "only disk updated"
ln -sfn "$tmp/provider" "$tmp/42/exe"
for mock_version in "" dev v3.23.0-fix.37.4-dirty v3.23.0-fix.37.4-beta; do
  reject "unknown or prerelease version"
done
for GITHUB_REF_TYPE in tag branch; do
  source <(sed -n '/^          export IS_TAG_TRIGGER=/,/^          if .*GITHUB_REF_TYPE/p' ../workflows/docker-shakedown.yml)
  if [[ $GITHUB_REF_TYPE == tag ]]; then [[ $IS_TAG_TRIGGER == 1 ]]; else [[ $IS_TAG_TRIGGER == 0 ]]; fi
done
grep -q 'sudo --preserve-env=[^ ]*IS_TAG_TRIGGER ' ../workflows/docker-shakedown.yml
