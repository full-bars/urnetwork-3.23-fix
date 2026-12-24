#!/usr/bin/env bash
# Tests refuse-signed-release.sh against a fake gh. No network.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

cat >"$work/gh" <<'EOT'
#!/usr/bin/env bash
if [ -n "${FAKE_ERROR:-}" ]; then
  echo "$FAKE_ERROR" >&2
  exit 1
fi
printf '%s\n' "${FAKE_ASSETS:-}"
EOT
chmod +x "$work/gh"
export PATH="$work:$PATH"

failures=0
check() { # <name> <wanted exit> <assets> <gh error>
  local got=0
  FAKE_ASSETS=$3 FAKE_ERROR=$4 bash "$here/refuse-signed-release.sh" owner/repo v1 >/dev/null 2>&1 || got=$?
  if [ "$got" = "$2" ]; then
    echo "ok   $1"
  else
    echo "FAIL $1: exit $got, want $2"
    failures=1
  fi
}

check "a new tag may publish" 0 "" "release not found"
check "an unsigned release may be rebuilt" 0 $'urnet-tools-linux-amd64\nSHA256SUMS' ""
check "a signed release is refused" 1 $'SHA256SUMS\nSHA256SUMS.sig' ""
check "an unreadable release is refused" 1 "" "HTTP 502: Bad Gateway"
exit "$failures"
