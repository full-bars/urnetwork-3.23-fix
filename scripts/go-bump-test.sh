#!/usr/bin/env bash
# Hermetic regression tests for go-bump.sh; no network or checkout edits.
set -euo pipefail
root=$(git rev-parse --show-toplevel)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/repo/scripts" "$tmp/bin"
cp "$root/scripts/go-bump.sh" "$tmp/repo/scripts/"
cd "$tmp/repo"
git init -q
current="1.""27.5"
target="1.""27.6"
printf 'module fixture\n\ngo %s\n' "$current" > go.mod
printf '%s %s %s\nGo %s.\nKeep %s.1\n' "$current" "$current" "$current" "$current" "$current" > README.md
git add go.mod README.md scripts/go-bump.sh
printf '[{"version":"go%s","stable":true}]\n' "$target" > "$tmp/releases.json"
# The variables belong to the generated stub and expand when it runs.
# shellcheck disable=SC2016
printf '%s\n' '#!/usr/bin/env bash' \
  '[[ " $* " == *" -L "* || " $* " == *" -fsSL "* || " $* " == *" -sSL "* ]] || exit 41' \
  '[[ " $* " == *" --connect-timeout 15 "* && " $* " == *" --max-time 60 "* ]] || exit 41' \
  'if [ "${CURL_FAIL:-0}" = 1 ]; then exit 7; fi' \
  'case "$*" in *go.dev*) [[ "$*" == *"mode=json&include=all"* ]] || exit 42; cat "$GO_TEST_JSON";; *) printf %s "$HTTP_CODE";; esac' > "$tmp/bin/curl"
chmod +x "$tmp/bin/curl"
export PATH="$tmp/bin:$PATH" GO_DL_JSON="$tmp/releases.json"
check_rc() {
  local expected=$1 rc
  shift
  if "$@" >/dev/null 2>&1; then rc=0; else rc=$?; fi
  [ "$rc" -eq "$expected" ] || { echo "expected exit $expected, got $rc" >&2; exit 1; }
}
export HTTP_CODE=200
check_rc 10 bash scripts/go-bump.sh check
export GO_TEST_JSON="$tmp/releases.json"
check_rc 10 env -u GO_DL_JSON bash scripts/go-bump.sh check
export HTTP_CODE=404
check_rc 11 bash scripts/go-bump.sh check
export HTTP_CODE=503
check_rc 2 bash scripts/go-bump.sh check
export CURL_FAIL=1
check_rc 2 bash scripts/go-bump.sh check
unset CURL_FAIL
check_rc 2 env GO_IMAGE_CHECK=skip bash scripts/go-bump.sh apply "$target-rc1"
check_rc 2 env GO_IMAGE_CHECK=skip bash scripts/go-bump.sh apply "1.28.0"
# A sed shim rejects in-place edits that depend on GNU sed.
printf '%s\n' '#!/usr/bin/env bash' 'for arg in "$@"; do case "$arg" in -i*) exit 99;; esac; done' 'exec /usr/bin/sed "$@"' > "$tmp/bin/sed"
chmod +x "$tmp/bin/sed"
GO_IMAGE_CHECK=skip bash scripts/go-bump.sh apply "$target" >/dev/null
expected=$(printf '%s %s %s\nGo %s.\nKeep %s.1' "$target" "$target" "$target" "$target" "$current")
[ "$(cat README.md)" = "$expected" ]
echo "go-bump regression tests passed"
