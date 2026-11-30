#!/bin/bash
# Offline contract test for the container urnet-tools dispatcher.
#
# The dispatcher chooses between the Docker shell wrapper and the Go client.
# The wrapper reads its first argument as the operation, so a command that
# stays on the wrapper is given the operation first; a leading flag it cannot
# honour is refused with one line. These cases check the argument list the
# dispatcher hands to each side, with both sides stubbed so the test needs no
# image and no network. The real wrapper is exercised by
# test_urnet_tools_dispatch_wrapper.sh.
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

# refuses <expected-fragment> <args...>: one line on stderr naming the flag,
# exit 2, nothing on stdout, and neither side is called.
refuses() {
  want="$1"; shift
  out="$(run "$@" 2>/dev/null)"
  rc=$?
  [ "$rc" -eq 2 ] || { echo "rc=$rc want 2"; return 1; }
  [ -z "$out" ] || { echo "stdout not empty: $out"; return 1; }
  err="$(run "$@" 2>&1 >/dev/null)"
  [ "$(printf '%s\n' "$err" | grep -c .)" -eq 1 ] || { echo "not one line: $err"; return 1; }
  case "$err" in
    *"$want"*) return 0 ;;
  esac
  echo "message lacks '$want': $err"
  return 1
}
export -f refuses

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

# The wrapper reads its first argument as the operation, so the dispatcher
# puts the operation first and moves a flag the operation parses after it.
t "leading --tag reaches update after the operation" bash -c 'eq "$(run --tag v1 update)" "wrapper
<update>
<--tag>
<v1>"'
t "leading --tag=value reaches update as two words" bash -c 'eq "$(run --tag=v1 update)" "wrapper
<update>
<--tag>
<v1>"'
t "leading --tag value keeps spaces" bash -c 'eq "$(run --tag "a b" update)" "wrapper
<update>
<--tag>
<a b>"'
t "leading --force reaches session load after the operation" bash -c 'eq "$(run --force session load f)" "wrapper
<session>
<load>
<f>
<--force>"'
t "leading -f reaches session load after the operation" bash -c 'eq "$(run -f session load f)" "wrapper
<session>
<load>
<f>
<--force>"'
t "leading idle-update options reach the operation" bash -c 'eq "$(run --threshold 5120 --window 300 idle-update)" "wrapper
<idle-update>
<--threshold>
<5120>
<--window>
<300>"'
t "moved leading --tag keeps trailing --tag last" bash -c 'eq "$(run --tag v2 update --tag v1)" "wrapper
<update>
<--tag>
<v2>
<--tag>
<v1>"'
t "moved leading idle-update flags keep trailing flags last" bash -c 'eq "$(run --threshold 10 --window 20 idle-update --window 60)" "wrapper
<idle-update>
<--threshold>
<10>
<--window>
<20>
<--window>
<60>"'

# A flag the target command does not parse is refused in one line, never
# dropped silently.
t "-f before update is refused" bash -c 'refuses "-f is not an option of '"'"'update'"'"'" -f update'
t "--bogus before update is refused" bash -c 'refuses "--bogus is not an option of '"'"'update'"'"'" --bogus update'
t "--unit before proxy summary is refused" bash -c 'refuses "--unit selects a provider on the host" --unit x proxy summary'
t "--unit=value before proxy summary is refused" bash -c 'refuses "--unit selects a provider on the host" --unit=x proxy summary'
t "--user before status is refused" bash -c 'refuses "--user selects a provider on the host" --user urnet status'
t "--unit after session load is refused" bash -c 'refuses "--unit selects a provider on the host" session load f --unit x'
t "--unit=value after session load is refused" bash -c 'refuses "--unit selects a provider on the host" session load f --unit=x'
t "--user after status is refused" bash -c 'refuses "--user selects a provider on the host" status --user urnet'
t "--state-dir after update is refused" bash -c 'refuses "--state-dir selects a provider on the host" update --tag v1 --state-dir /tmp'
t "--tag before proxy summary is refused" bash -c 'refuses "--tag is not an option of '"'"'proxy summary'"'"'" --tag v1 proxy summary'
t "--no-logo before idle-update is refused" bash -c 'refuses "--no-logo is not an option of '"'"'idle-update'"'"'" --no-logo idle-update'
t "--force before session status is refused" bash -c 'refuses "--force is not an option of '"'"'session status'"'"'" --force session status'
t "--force=value before session load is refused" bash -c 'refuses "--force does not take a value" --force=false session load f'
t "-f=value before session load is refused" bash -c 'refuses "-f does not take a value" -f=false session load f'
t "--force=true before session load is refused" bash -c 'refuses "--force does not take a value" --force=true session load f'
t "--unit after proxy clear is refused" bash -c 'refuses "--unit selects a provider on the host" proxy clear --unit other'

# A Go-only command keeps its arguments in the original order, because cobra
# accepts the persistent flags before the command word.
t "top keeps a leading selector" bash -c 'eq "$(run --unit x top)" "go
<--unit>
<x>
<top>"'
t "sn-status keeps a leading selector" bash -c 'eq "$(run --user=urnet sn-status --json)" "go
<--user=urnet>
<sn-status>
<--json>"'
t "proxy audit keeps a leading selector" bash -c 'eq "$(run --unit c proxy audit status)" "go
<--unit>
<c>
<proxy>
<audit>
<status>"'
t "proxy paste keeps a leading selector" bash -c 'eq "$(run --unit c proxy paste --file=x)" "go
<--unit>
<c>
<proxy>
<paste>
<--file=x>"'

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
t "help as option value keeps update on wrapper" bash -c 'eq "$(run --tag help update)" "wrapper
<update>
<--tag>
<help>"'
t "audit as proxy argument keeps proxy exclude on wrapper" bash -c 'eq "$(run proxy exclude audit)" "wrapper
<proxy>
<exclude>
<audit>"'
t "exit code propagates from wrapper" bash -c 'STUB_EXIT=7; export STUB_EXIT; run status --brief >/dev/null 2>&1; [ $? -eq 7 ]'
t "exit code propagates from Go" bash -c 'STUB_EXIT=9; export STUB_EXIT; run top >/dev/null 2>&1; [ $? -eq 9 ]'

t "Dockerfile does not keep old symlink" bash -c '! grep -qE "^RUN ln -sf /app/urnet-tools\\.sh /usr/local/bin/urnet-tools$" "$1"' _ "$REPO/Dockerfile"
t "Dockerfile symlinks dispatcher after normalization" bash -c 'a=$(grep -n "^RUN dos2unix /app/\\*\\.sh && chmod +x /app/\\*\\.sh$" "$1" | cut -d: -f1); b=$(grep -n "^RUN ln -sf /app/urnet-tools-dispatch\\.sh /usr/local/bin/urnet-tools$" "$1" | cut -d: -f1); [ -n "$a" ] && [ -n "$b" ] && [ "$b" -gt "$a" ]' _ "$REPO/Dockerfile"
t "Go client kept as urnet-tools-go" grep -q 'urnet-tools-go /usr/local/bin/urnet-tools-go' "$REPO/Dockerfile"
t "shell wrapper alias exists" grep -q 'ln -sf /app/urnet-tools.sh /usr/local/bin/urnet-tools-sh' "$REPO/Dockerfile"
t "CI runs dispatcher test" grep -q './docker/scripts/test_urnet_tools_dispatch.sh' "$REPO/.github/workflows/build.yml"
t "CI runs dispatcher wrapper test" grep -q './docker/scripts/test_urnet_tools_dispatch_wrapper.sh' "$REPO/.github/workflows/build.yml"

printf 'PASS=%s FAIL=%s\n' "$pass" "$fail"
test "$fail" -eq 0
