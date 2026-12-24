#!/usr/bin/env bash
# Run before the Release step. A rerun on a signed tag builds new archives and a
# new SHA256SUMS and overwrites the old ones, but not SHA256SUMS.sig. Every
# updater would then refuse the release, so stop instead.
#
#   bash .github/scripts/refuse-signed-release.sh <owner/repo> <tag>
set -euo pipefail
[ $# -eq 2 ] || { echo "usage: $0 <owner/repo> <tag>" >&2; exit 2; }
repo=$1
tag=$2

if ! out=$(gh release view "$tag" --repo "$repo" --json assets --jq '.assets[].name' 2>&1); then
  # No release yet is the normal first run.
  if grep -qF 'release not found' <<<"$out"; then
    exit 0
  fi
  echo "cannot read release $tag of $repo, so it may be signed: $out" >&2
  exit 1
fi
if grep -qxF 'SHA256SUMS.sig' <<<"$out"; then
  echo "release $tag of $repo is already signed; this run would replace the signed files." >&2
  echo "To rebuild it, delete SHA256SUMS.sig from the release first, then sign again." >&2
  exit 1
fi
