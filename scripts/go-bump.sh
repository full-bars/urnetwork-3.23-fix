#!/usr/bin/env bash
# go-bump.sh check | apply [version]
#
# check   Print the newest stable patch of the Go minor this repo uses. Exit 0 when the repo is current,
#         10 when a newer patch exists and its golang:<version>-alpine image is published, 11 when a newer
#         patch exists but the image is not published yet.
# apply   Replace the repo's current Go version with <version> (default: the newest patch) in tracked
#         files. It edits the working tree only. It never commits, pushes or opens a PR.
#
# Only patch releases of the minor in go.mod are followed. A new minor (1.28) needs a decision.
# Only the exact current version string is replaced, so older versions in history stay as written.
# History files are skipped: CHANGELOG*, FORK_CHANGES.md, releases/, *.sum, *_test.go, GO127_DIFF.txt.
#
# Test seams: GO_DL_JSON=<file> replaces the go.dev download, GO_IMAGE_CHECK=skip skips the image check.
set -euo pipefail

mode=${1:-check}
cd "$(git rev-parse --show-toplevel)"

current=$(sed -n 's/^go \([0-9][0-9]*\.[0-9][0-9]*\.[0-9][0-9]*\)$/\1/p' go.mod | head -1)
[ -n "$current" ] || { echo "go-bump: no three part go directive in go.mod" >&2; exit 2; }
minor=${current%.*}

latest_patch() {
  local json
  if [ -n "${GO_DL_JSON:-}" ]; then json=$(cat "$GO_DL_JSON"); else json=$(curl -fsS 'https://go.dev/dl/?mode=json&include=all'); fi
  printf '%s' "$json" | python3 -I -c '
import json, re, sys
minor = sys.argv[1]
best = None
for item in json.load(sys.stdin):
    if not item.get("stable"):
        continue
    m = re.fullmatch(r"go(\d+\.\d+)\.(\d+)", item["version"])
    if m and m.group(1) == minor:
        patch = int(m.group(2))
        if best is None or patch > best:
            best = patch
if best is None:
    sys.exit(3)
print("%s.%d" % (minor, best))
' "$minor"
}

image_exists() {
  [ "${GO_IMAGE_CHECK:-}" = skip ] && return 0
  local code
  if ! code=$(curl -sS -o /dev/null -w '%{http_code}' "https://hub.docker.com/v2/repositories/library/golang/tags/$1-alpine"); then
    echo "go-bump: Docker Hub lookup failed" >&2
    return 2
  fi
  case "$code" in
    200) return 0 ;;
    404) return 1 ;;
    *) echo "go-bump: Docker Hub returned HTTP $code" >&2; return 2 ;;
  esac
}

version_gt() { [ "$1" != "$2" ] && [ "$(printf '%s\n%s\n' "$1" "$2" | sort -V | tail -1)" = "$1" ]; }

case "$mode" in
  check)
    latest=$(latest_patch)
    echo "current=$current latest=$latest"
    version_gt "$latest" "$current" || { echo "up to date"; exit 0; }
    if image_exists "$latest"; then
      echo "newer patch $latest is available and its builder image exists"
      exit 10
    else
      rc=$?
      [ "$rc" -eq 1 ] || exit "$rc"
    fi
    echo "newer patch $latest exists but golang:$latest-alpine is not published yet"
    exit 11
    ;;
  apply)
    target=${2:-$(latest_patch)}
    [[ "$target" == "$minor".* ]] || { echo "go-bump: $target is not a patch of $minor (a new minor needs the owner)" >&2; exit 2; }
    version_gt "$target" "$current" || { echo "go-bump: $target is not newer than $current" >&2; exit 2; }
    if image_exists "$target"; then
      :
    else
      rc=$?
      if [ "$rc" -eq 1 ]; then
        echo "go-bump: golang:$target-alpine is not published" >&2
      fi
      exit 2
    fi
    pattern="(^|[^0-9.v])${current//./\\.}([^0-9.]|\$)"
    files=$(git grep -I -l -E "$pattern" -- . \
      ':!CHANGELOG*' ':!FORK_CHANGES.md' ':!releases' ':!*.sum' ':!*_test.go' ':!GO127_DIFF.txt' || true)
    [ -n "$files" ] || { echo "go-bump: nothing to change" >&2; exit 2; }
    printf '%s\n' "$files" | while IFS= read -r f; do
      sed -i -E ":a; s/$pattern/\\1$target\\2/g; ta" "$f"
    done
    left=$(git grep -I -n -E "$pattern" -- . \
      ':!CHANGELOG*' ':!FORK_CHANGES.md' ':!releases' ':!*.sum' ':!*_test.go' ':!GO127_DIFF.txt' || true)
    [ -z "$left" ] || { echo "go-bump: old version still present:" >&2; echo "$left" >&2; exit 2; }
    git diff --stat | tail -30
    echo "go-bump: $current to $target in $(printf '%s\n' "$files" | wc -l) files. Review, run the gates, then commit."
    ;;
  *)
    echo "usage: go-bump.sh check | apply [version]" >&2
    exit 2
    ;;
esac
