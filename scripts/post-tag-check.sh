#!/usr/bin/env bash
# Run after a release is published and signed. It downloads SHA256SUMS and
# SHA256SUMS.sig, verifies the signature with the public keys built into the
# updaters, and compares the signed list with the asset digests of the release.
# CI cannot run it: the signature is uploaded after the release workflow ends.
# It needs gh and go, and runs the check from this checkout.
#
#   bash scripts/post-tag-check.sh <owner/repo> <tag>
set -euo pipefail
[ $# -eq 2 ] || { echo "usage: $0 <owner/repo> <tag>" >&2; exit 2; }
repo=$1
tag=$2
root=$(cd "$(dirname "$0")/.." && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# First line: draft or published. Every later line: name, tab, digest.
if ! info=$(gh api "repos/$repo/releases/tags/$tag" \
  --jq '(if .draft then "draft" else "published" end), (.assets[] | [.name, (.digest // "")] | @tsv)'); then
  echo "FAIL: cannot read release $tag of $repo" >&2
  exit 1
fi
if [ "${info%%$'\n'*}" != published ]; then
  echo "FAIL: release $tag of $repo is not published" >&2
  exit 1
fi
printf '%s\n' "$info" >"$work/assets"

missing=0
for asset in SHA256SUMS SHA256SUMS.sig; do
  if ! cut -f1 "$work/assets" | grep -qxF -- "$asset"; then
    echo "FAIL: release $tag of $repo has no $asset" >&2
    missing=1
  fi
done
[ "$missing" -eq 0 ] || exit 1

if ! gh release download "$tag" --repo "$repo" --dir "$work" \
  --pattern SHA256SUMS --pattern SHA256SUMS.sig; then
  echo "FAIL: cannot download the signature files of release $tag of $repo" >&2
  exit 1
fi
(cd "$root" && GOWORK=off go run ./internal/releasesignature/checkrelease \
  "$tag" "$work/SHA256SUMS" "$work/SHA256SUMS.sig" "$work/assets")
echo "ok: release $tag of $repo is signed and its SHA256SUMS matches the assets"
