#!/usr/bin/env bash
# Run after a release is published and signed. It fails when the release has no
# SHA256SUMS or no SHA256SUMS.sig. CI cannot run it: the signature is uploaded
# after the release workflow ends. It does not verify the signature.
#
#   bash scripts/post-tag-check.sh <owner/repo> <tag>
set -euo pipefail
[ $# -eq 2 ] || { echo "usage: $0 <owner/repo> <tag>" >&2; exit 2; }
repo=$1
tag=$2

# First line: draft or published. Every later line: one asset name.
if ! info=$(gh release view "$tag" --repo "$repo" --json isDraft,assets \
  --jq '(if .isDraft then "draft" else "published" end), .assets[].name'); then
  echo "FAIL: cannot read release $tag of $repo" >&2
  exit 1
fi
if [ "${info%%$'\n'*}" != published ]; then
  echo "FAIL: release $tag of $repo is not published" >&2
  exit 1
fi

missing=0
for asset in SHA256SUMS SHA256SUMS.sig; do
  if ! grep -qxF -- "$asset" <<<"$info"; then
    echo "FAIL: release $tag of $repo has no $asset" >&2
    missing=1
  fi
done
[ "$missing" -eq 0 ] || exit 1
echo "ok: release $tag of $repo has SHA256SUMS and SHA256SUMS.sig"
