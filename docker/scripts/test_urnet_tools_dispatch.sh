#!/bin/bash
# Offline contract test for the container urnet-tools dispatcher.
set -u

REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
dispatcher="$REPO/docker/scripts/urnet-tools-dispatch.sh"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
pass=0
fail=0

t() {
  name="$1"; shift
  rc=0
  out="$("$@" 2>&1)" || rc=$?
  if [ "$rc" -eq 0 ]; then
    printf 'ok - %s\n' "$name"
    pass=$((pass + 1))
  else
    printf 'not ok - %s (rc=%s, out=%s)\n' "$name" "$rc" "$out" >&2
    fail=$((fail + 1))
  fi
}

eq() {
  expected="$1"; actual="$2"
  [ "$expected" = "$actual" ]
}

has_cr() {
  LC_ALL=C grep -q "$(printf '\r')" "$1"
}

export dispatcher tmp
export -f eq has_cr

cat > "$tmp/wrapper" <<'B'
#!/bin/sh
case "${1:-}" in
  reinstall|uninstall|self-update|updates)
    echo "not supported in Docker" >&2
    exit 1
    ;;
  *)
    printf 'wrapper\n'
    printf '<%s>\n' "$@"
    exit "${STUB_EXIT:-0}"
    ;;
esac
B
cat > "$tmp/go" <<'B'
#!/bin/sh
printf 'go\n'
printf '<%s>\n' "$@"
exit "${STUB_EXIT:-0}"
B
chmod +x "$tmp/wrapper" "$tmp/go"

run() {
  env URNET_TOOLS_WRAPPER="$tmp/wrapper" URNET_TOOLS_GO_BINARY="$tmp/go" "$dispatcher" "$@"
}
export -f run

t "repo dispatcher is executable" test -x "$dispatcher"
t "repo dispatcher has LF endings" bash -c '! has_cr "$1"' _ "$dispatcher"

t "top routes to Go" bash -c 'eq "$(run top)" "go
<top>"'
t "direct routes to Go" bash -c 'eq "$(run direct status)" "go
<direct>
<status>"'
t "usage routes to Go" bash -c 'eq "$(run usage 24h)" "go
<usage>
<24h>"'
t "sn-status routes to Go" bash -c 'eq "$(run sn-status)" "go
<sn-status>"'
t "rename routes to Go" bash -c 'eq "$(run rename mybox)" "go
<rename>
<mybox>"'
t "proxy paste routes to Go" bash -c 'eq "$(run proxy paste --file=x)" "go
<proxy>
<paste>
<--file=x>"'
t "proxy audit routes to Go" bash -c 'eq "$(run proxy audit status)" "go
<proxy>
<audit>
<status>"'

t "proxy summary stays on wrapper" bash -c 'eq "$(run proxy summary)" "wrapper
<proxy>
<summary>"'
t "proxy exclude stays on wrapper" bash -c 'eq "$(run proxy exclude 1.2.3.4)" "wrapper
<proxy>
<exclude>
<1.2.3.4>"'
t "session stays on wrapper" bash -c 'eq "$(run session load f)" "wrapper
<session>
<load>
<f>"'
t "set stays on wrapper" bash -c 'eq "$(run set h3 on)" "wrapper
<set>
<h3>
<on>"'
t "optimize stays on wrapper" bash -c 'eq "$(run optimize)" "wrapper
<optimize>"'
t "logs dump stays on wrapper" bash -c 'eq "$(run logs dump)" "wrapper
<logs>
<dump>"'
t "-v stays on wrapper" bash -c 'eq "$(run -v)" "wrapper
<-v>"'

t "update stays on wrapper with leading flag" bash -c 'eq "$(run -f update)" "wrapper
<-f>
<update>"'
t "update stays on wrapper after flag value" bash -c 'eq "$(run --unit c update --tag v1)" "wrapper
<--unit>
<c>
<update>
<--tag>
<v1>"'
t "idle-update stays on wrapper with leading flag" bash -c 'eq "$(run --no-logo idle-update)" "wrapper
<--no-logo>
<idle-update>"'
t "reinstall is refused by wrapper" bash -c 'out=$(run reinstall 2>&1); rc=$?; [ $rc -ne 0 ] && echo "$out" | grep -q "not supported in Docker"'
t "uninstall is refused by wrapper" bash -c 'out=$(run uninstall -f 2>&1); rc=$?; [ $rc -ne 0 ] && echo "$out" | grep -q "not supported in Docker"'
t "self-update is refused by wrapper" bash -c 'out=$(run self-update 2>&1); rc=$?; [ $rc -ne 0 ] && echo "$out" | grep -q "not supported in Docker"'
t "near-miss updates is refused by wrapper" bash -c 'out=$(run updates 2>&1); rc=$?; [ $rc -ne 0 ] && echo "$out" | grep -q "not supported in Docker"'

t "argument preservation with spaces" bash -c 'eq "$(run proxy add "my node")" "wrapper
<proxy>
<add>
<my node>"'
t "argument preservation with empty string" bash -c 'eq "$(run proxy add "")" "wrapper
<proxy>
<add>
<>"'
t "argument preservation with glob chars" bash -c 'eq "$(run proxy add "*")" "wrapper
<proxy>
<add>
<*>"'

t "help form routes to Go" bash -c 'eq "$(run --help)" "go
<--help>"'
t "positional help command routes to Go" bash -c 'eq "$(run help)" "go
<help>"'
t "help as option value stays on wrapper" bash -c 'eq "$(run --unit help update --tag v1)" "wrapper
<--unit>
<help>
<update>
<--tag>
<v1>"'
t "audit as option value keeps proxy summary on wrapper" bash -c 'eq "$(run --unit audit proxy summary)" "wrapper
<--unit>
<audit>
<proxy>
<summary>"'
t "audit as proxy argument keeps proxy exclude on wrapper" bash -c 'eq "$(run proxy exclude audit)" "wrapper
<proxy>
<exclude>
<audit>"'
t "proxy audit after global option routes to Go" bash -c 'eq "$(run --unit c proxy audit status)" "go
<--unit>
<c>
<proxy>
<audit>
<status>"'
t "proxy paste after global option routes to Go" bash -c 'eq "$(run --unit c proxy paste --file=x)" "go
<--unit>
<c>
<proxy>
<paste>
<--file=x>"'
t "exit code propagates from wrapper" bash -c 'STUB_EXIT=7; export STUB_EXIT; run status --brief >/dev/null 2>&1; [ $? -eq 7 ]'
t "exit code propagates from Go" bash -c 'STUB_EXIT=9; export STUB_EXIT; run top >/dev/null 2>&1; [ $? -eq 9 ]'

t "Dockerfile does not keep old symlink" bash -c '! grep -qE "^RUN ln -sf /app/urnet-tools\\.sh /usr/local/bin/urnet-tools$" "$1"' _ "$REPO/Dockerfile"
t "Dockerfile symlinks dispatcher after normalization" bash -c 'a=$(grep -n "^RUN dos2unix /app/\\*\\.sh && chmod +x /app/\\*\\.sh$" "$1" | cut -d: -f1); b=$(grep -n "^RUN ln -sf /app/urnet-tools-dispatch\\.sh /usr/local/bin/urnet-tools$" "$1" | cut -d: -f1); [ -n "$a" ] && [ -n "$b" ] && [ "$b" -gt "$a" ]' _ "$REPO/Dockerfile"
t "Go client kept as urnet-tools-go" grep -q 'urnet-tools-go /usr/local/bin/urnet-tools-go' "$REPO/Dockerfile"
t "shell wrapper alias exists" grep -q 'ln -sf /app/urnet-tools.sh /usr/local/bin/urnet-tools-sh' "$REPO/Dockerfile"
t "CI runs dispatcher test" grep -q './docker/scripts/test_urnet_tools_dispatch.sh' "$REPO/.github/workflows/build.yml"

printf 'PASS=%s FAIL=%s\n' "$pass" "$fail"
test "$fail" -eq 0
