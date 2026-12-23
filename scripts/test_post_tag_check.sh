#!/usr/bin/env bash
# Tests post-tag-check.sh against a fake gh. No network.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

cat >"$work/gh" <<'EOF'
#!/usr/bin/env bash
[ -n "${FAKE_RELEASE:-}" ] || exit 1
printf '%s\n' "$FAKE_RELEASE"
EOF
chmod +x "$work/gh"
export PATH="$work:$PATH"

failures=0
check() { # <name> <wanted exit> <fake release>
  local got=0
  FAKE_RELEASE=$3 bash "$here/post-tag-check.sh" owner/repo v1 >/dev/null 2>&1 || got=$?
  if [ "$got" = "$2" ]; then
    echo "ok   $1"
  else
    echo "FAIL $1: exit $got, want $2"
    failures=1
  fi
}

check "signed release passes" 0 $'published\nurnet-tools-linux-amd64\nSHA256SUMS\nSHA256SUMS.sig'
check "missing signature fails" 1 $'published\nurnet-tools-linux-amd64\nSHA256SUMS'
check "missing list fails" 1 $'published\nSHA256SUMS.sig'
check "draft fails" 1 $'draft\nSHA256SUMS\nSHA256SUMS.sig'
check "unreadable release fails" 1 ""
exit "$failures"
