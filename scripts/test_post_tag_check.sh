#!/usr/bin/env bash
# Tests post-tag-check.sh against a fake gh. No network. The accepted case is
# covered by internal/releasesignature/checkrelease, which has a test key; here
# a signature by any other key must be refused.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

cat >"$work/gh" <<'EOT'
#!/usr/bin/env bash
if [ "$1" = api ]; then
  [ -n "${FAKE_RELEASE:-}" ] || exit 1
  printf '%s\n' "$FAKE_RELEASE"
  exit 0
fi
# gh release download <tag> --repo <repo> --dir <dir> ...
dir=
while [ $# -gt 0 ]; do
  [ "$1" = --dir ] && dir=$2
  shift
done
printf '%064d  urnetwork-provider-v1.tar.gz\n' 0 >"$dir/SHA256SUMS"
# 64 zero bytes: well formed, and signed by nobody
head -c 64 /dev/zero | base64 -w0 >"$dir/SHA256SUMS.sig"
EOT
chmod +x "$work/gh"
export PATH="$work:$PATH"

failures=0
check() { # <name> <wanted exit> <wanted message> <fake release>
  local got=0 out
  out=$(FAKE_RELEASE=$4 bash "$here/post-tag-check.sh" owner/repo v1 2>&1) || got=$?
  if [ "$got" = "$2" ] && grep -qF -- "$3" <<<"$out"; then
    echo "ok   $1"
  else
    echo "FAIL $1: exit $got, want $2: $out"
    failures=1
  fi
}

tarball=$'urnetwork-provider-v1.tar.gz\tsha256:'$(printf '%064d' 0)
signed=$'published\n'$tarball$'\nSHA256SUMS\t\nSHA256SUMS.sig\t'
check "bad signature fails" 1 "signature verification failed" "$signed"
check "missing signature fails" 1 "has no SHA256SUMS.sig" $'published\nSHA256SUMS\t'
check "missing list fails" 1 "has no SHA256SUMS" $'published\nSHA256SUMS.sig\t'
check "draft fails" 1 "not published" $'draft\nSHA256SUMS\t\nSHA256SUMS.sig\t'
check "unreadable release fails" 1 "cannot read release" ""
exit "$failures"
