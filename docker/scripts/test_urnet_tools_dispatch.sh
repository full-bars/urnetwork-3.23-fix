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
  out_file="$tmp/refuse.out"
  err_file="$tmp/refuse.err"
  rc=0
  run "$@" >"$out_file" 2>"$err_file" || rc=$?
  [ "$rc" -eq 2 ] || { echo "rc=$rc want 2"; return 1; }
  [ ! -s "$out_file" ] || { echo "stdout not empty: $(cat "$out_file")"; return 1; }
  [ -s "$err_file" ] || { echo "stderr empty"; return 1; }
  [ "$(wc -l < "$err_file" | tr -d ' ')" -eq 1 ] || { echo "not one line: $(cat "$err_file")"; return 1; }
  err="$(cat "$err_file")"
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
t "diag routes to Go" bash -c 'eq "$(run diag)" "go
<diag>"'
t "config routes to Go" bash -c 'eq "$(run config --json)" "go
<config>
<--json>"'
t "usage routes to Go" bash -c 'eq "$(run usage 24h)" "go
<usage>
<24h>"'
t "sn-status routes to Go" bash -c 'eq "$(run sn-status)" "go
<sn-status>"'
t "fleet wallet status routes to Go" bash -c 'eq "$(run fleet wallet status)" "go
<fleet>
<wallet>
<status>"'
t "fleet wallet set routes to Go" bash -c 'eq "$(run fleet wallet set)" "go
<fleet>
<wallet>
<set>"'
t "rename routes to Go with container force" bash -c 'eq "$(run rename mybox)" "go
<rename>
<mybox>
<-f>"'
t "status routes to Go" bash -c 'eq "$(run status --brief)" "go
<status>
<--brief>"'
t "set routes a new key to Go with container force" bash -c 'eq "$(run set log-level quiet)" "go
<set>
<log-level>
<quiet>
<-f>"'
t "set routes a legacy key to Go with container force" bash -c 'eq "$(run set node-name probe)" "go
<set>
<node-name>
<probe>
<-f>"'
t "unset routes to Go with container force" bash -c 'eq "$(run unset log-level)" "go
<unset>
<log-level>
<-f>"'
t "get routes to Go without force" bash -c 'eq "$(run get log-level)" "go
<get>
<log-level>"'
t "extender status routes to Go" bash -c 'eq "$(run extender status)" "go
<extender>
<status>"'
t "wallet status routes to Go" bash -c 'eq "$(run wallet status)" "go
<wallet>
<status>"'
t "proxy paste routes to Go" bash -c 'eq "$(run proxy paste --file=x)" "go
<proxy>
<paste>
<--file=x>"'
t "proxy audit routes to Go" bash -c 'eq "$(run proxy audit status)" "go
<proxy>
<audit>
<status>"'
t "proxy scan routes to Go" bash -c 'eq "$(run proxy scan)" "go
<proxy>
<scan>"'
t "proxy doctor routes to Go" bash -c 'eq "$(run proxy doctor --json)" "go
<proxy>
<doctor>
<--json>"'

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
t "set help routes to Go with container force" bash -c 'eq "$(run set help)" "go
<set>
<help>
<-f>"'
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
t "--user before logs is refused" bash -c 'refuses "--user selects a provider on the host" --user urnet logs'
t "--unit after session load is refused" bash -c 'refuses "--unit selects a provider on the host" session load f --unit x'
t "--unit=value after session load is refused" bash -c 'refuses "--unit selects a provider on the host" session load f --unit=x'
t "--user after logs is refused" bash -c 'refuses "--user selects a provider on the host" logs --user urnet'
t "--state-dir after update is refused" bash -c 'refuses "--state-dir selects a provider on the host" update --tag v1 --state-dir /tmp'
t "--tag before proxy summary is refused" bash -c 'refuses "--tag is not an option of '"'"'proxy summary'"'"'" --tag v1 proxy summary'
t "--no-logo before idle-update is refused" bash -c 'refuses "--no-logo is not an option of '"'"'idle-update'"'"'" --no-logo idle-update'
t "--force before session status is refused" bash -c 'refuses "--force is not an option of '"'"'session status'"'"'" --force session status'
t "--force=value before session load is refused" bash -c 'refuses "--force does not take a value" --force=false session load f'
t "-f=value before session load is refused" bash -c 'refuses "-f does not take a value" -f=false session load f'
t "--force= before session load is refused" bash -c 'refuses "--force does not take a value" --force= session load f'
t "-f= before session load is refused" bash -c 'refuses "-f does not take a value" -f= session load f'
t "--force=true before session load is refused" bash -c 'refuses "--force does not take a value" --force=true session load f'
t "--unit after proxy clear is refused" bash -c 'refuses "--unit selects a provider on the host" proxy clear --unit other'
t "--pid before proxy summary is refused" bash -c 'refuses "--pid selects a provider on the host" --pid 123 proxy summary'
t "--pid=value before proxy summary is refused" bash -c 'refuses "--pid selects a provider on the host" --pid=123 proxy summary'
t "--pid after logs is refused" bash -c 'refuses "--pid selects a provider on the host" logs --pid 123'
t "--pid=value after logs is refused" bash -c 'refuses "--pid selects a provider on the host" logs --pid=123'
t "status keeps a leading host selector for Go" bash -c 'eq "$(run --user urnet status)" "go
<--user>
<urnet>
<status>"'
t "status keeps a trailing host selector for Go" bash -c 'eq "$(run status --user urnet)" "go
<status>
<--user>
<urnet>"'
t "status keeps a trailing --pid for Go" bash -c 'eq "$(run status --pid 123)" "go
<status>
<--pid>
<123>"'
t "status keeps --interval for Go" bash -c 'eq "$(run status --interval 5s)" "go
<status>
<--interval>
<5s>"'

# --interval refreshes Go live views. It is not a provider selector, so a
# refusal on a wrapper command names it as the view option it is.
t "--interval before logs is refused as a view option" bash -c 'refuses "--interval refreshes the Go top view" --interval 5s logs'
t "--interval after logs is refused as a view option" bash -c 'refuses "--interval refreshes the Go top view" logs --interval 5s'
t "--interval=value after logs is refused as a view option" bash -c 'refuses "--interval refreshes the Go top view" logs --interval=5s'
t "--interval before top keeps the Go route" bash -c 'eq "$(run --interval 500ms top)" "go
<--interval>
<500ms>
<top>"'
t "--interval refusal names the command without its value" bash -c 'out=$(run logs --interval 5s 2>&1) || true; case "$out" in *"urnet-tools logs'\'' without it"*) exit 0 ;; esac; echo "$out"; exit 1'
t "--selector refusal after a flag value names the command alone" bash -c 'out=$(run update --tag v1 --state-dir /tmp 2>&1) || true; case "$out" in *"urnet-tools update'\'' without it"*) exit 0 ;; esac; echo "$out"; exit 1'
t "repeated leading --tag is refused" bash -c 'refuses "--tag is repeated" --tag first --tag second update'
t "empty leading --tag= before update reports missing value" bash -c 'refuses "--tag requires a value" --tag= update'
t "empty leading --threshold= before idle-update reports missing value" bash -c 'refuses "--threshold requires a value" --threshold= idle-update'
t "empty leading --window= before idle-update reports missing value" bash -c 'refuses "--window requires a value" --window= idle-update'

# A Go-only command keeps its arguments in the original order, because cobra
# accepts the persistent flags before the command word.
t "top keeps a leading selector" bash -c 'eq "$(run --unit x top)" "go
<--unit>
<x>
<top>"'
t "theme value before top keeps top the command" bash -c 'eq "$(run --theme neon top)" "go
<--theme>
<neon>
<top>"'
t "sn-status keeps a leading selector" bash -c 'eq "$(run --user=urnet sn-status --json)" "go
<--user=urnet>
<sn-status>
<--json>"'
t "--pid value before top keeps top the command" bash -c 'eq "$(run --pid 123 top)" "go
<--pid>
<123>
<top>"'
t "proxy audit moves a leading selector after its subcommand" bash -c 'eq "$(run --unit c proxy audit status)" "go
<proxy>
<audit>
<--unit>
<c>
<status>"'
t "proxy audit preserves trailing selector precedence" bash -c 'eq "$(run --unit stale proxy audit status --unit current)" "go
<proxy>
<audit>
<--unit>
<stale>
<status>
<--unit>
<current>"'
t "proxy audit normalizes leading --no-logo with selector" bash -c 'eq "$(run --no-logo --unit c proxy audit status)" "go
<proxy>
<audit>
<--no-logo>
<--unit>
<c>
<status>"'
t "proxy paste moves a leading selector after its subcommand" bash -c 'eq "$(run --unit=c proxy paste --file=x)" "go
<proxy>
<paste>
<--unit=c>
<--file=x>"'
t "proxy paste preserves trailing selector precedence" bash -c 'eq "$(run --unit stale proxy paste --file=x --unit current)" "go
<proxy>
<paste>
<--unit>
<stale>
<--file=x>
<--unit>
<current>"'
t "proxy paste normalizes leading --no-logo with selector" bash -c 'eq "$(run --no-logo --unit=c proxy paste --file=x)" "go
<proxy>
<paste>
<--no-logo>
<--unit=c>
<--file=x>"'
t "proxy scan moves a leading selector after its subcommand" bash -c 'eq "$(run --unit c proxy scan)" "go
<proxy>
<scan>
<--unit>
<c>"'
t "proxy doctor moves a leading selector after its subcommand" bash -c 'eq "$(run --unit c proxy doctor)" "go
<proxy>
<doctor>
<--unit>
<c>"'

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

t "bare help prints the container menu" bash -c 'out=$(run help); case "$out" in "urnet-tools in this container"*) exit 0 ;; esac; echo "$out"; exit 1'
t "a leading option before help is refused" bash -c 'refuses "--bogus is not an option of '\''help'\''" --bogus help'
t "root --help prints the container menu" bash -c 'out=$(run --help); case "$out" in "urnet-tools in this container"*) exit 0 ;; esac; echo "$out"; exit 1'
t "root -h prints the container menu" bash -c 'out=$(run -h); case "$out" in "urnet-tools in this container"*) exit 0 ;; esac; echo "$out"; exit 1'
t "container help does not call the Go client" bash -c 'out=$(run help); case "$out" in go*) echo "$out"; exit 1 ;; esac'
t "container help advertises no command the container refuses" bash -c 'out=$(run help); ! printf "%s\n" "$out" | grep -qE "reinstall|uninstall|self-update"'
t "container help lists show-ip, history and metrics" bash -c 'out=$(run help); for c in status show-ip history metrics; do printf "%s\n" "$out" | grep -q "^  $c" || { echo "missing $c"; exit 1; }; done'
t "container help lists proxy scan and doctor" bash -c 'out=$(run help); printf "%s\n" "$out" | grep -q "proxy .*scan" && printf "%s\n" "$out" | grep -q "proxy .*doctor"'
t "container help lists extender" bash -c 'out=$(run help); printf "%s\n" "$out" | grep -q "^  extender"'
t "help with a command word routes to Go" bash -c 'eq "$(run help top)" "go
<help>
<top>"'
t "help after a command word routes to Go" bash -c 'eq "$(run top --help)" "go
<top>
<--help>"'
t "idle-update help matches the container's seconds-based options" bash -c 'eq "$(run idle-update --help)" "Usage: urnet-tools idle-update [--threshold BYTES_PER_SECOND] [--window SECONDS]
Defaults: --threshold 5120, --window 300
Both options require non-negative integer values; --window is seconds."'
t "help as option value keeps update on wrapper" bash -c 'eq "$(run --tag help update)" "wrapper
<update>
<--tag>
<help>"'
t "audit as proxy argument keeps proxy exclude on wrapper" bash -c 'eq "$(run proxy exclude audit)" "wrapper
<proxy>
<exclude>
<audit>"'
t "exit code propagates from wrapper" bash -c 'STUB_EXIT=7; export STUB_EXIT; run logs --brief >/dev/null 2>&1; [ $? -eq 7 ]'
t "exit code propagates from Go" bash -c 'STUB_EXIT=9; export STUB_EXIT; run top >/dev/null 2>&1; [ $? -eq 9 ]'

t "Dockerfile does not keep old symlink" bash -c '! grep -qE "^RUN ln -sf /app/urnet-tools\\.sh /usr/local/bin/urnet-tools$" "$1"' _ "$REPO/Dockerfile"
t "Dockerfile symlinks dispatcher after normalization" bash -c 'a=$(grep -n "^RUN dos2unix /app/\\*\\.sh && chmod +x /app/\\*\\.sh$" "$1" | cut -d: -f1); b=$(grep -n "^RUN ln -sf /app/urnet-tools-dispatch\\.sh /usr/local/bin/urnet-tools$" "$1" | cut -d: -f1); [ -n "$a" ] && [ -n "$b" ] && [ "$b" -gt "$a" ]' _ "$REPO/Dockerfile"
t "Go client kept as urnet-tools-go" grep -q 'urnet-tools-go /usr/local/bin/urnet-tools-go' "$REPO/Dockerfile"
t "shell wrapper alias exists" grep -q 'ln -sf /app/urnet-tools.sh /usr/local/bin/urnet-tools-sh' "$REPO/Dockerfile"
t "CI runs dispatcher test" grep -q './docker/scripts/test_urnet_tools_dispatch.sh' "$REPO/.github/workflows/build.yml"
t "CI runs dispatcher wrapper test" grep -q './docker/scripts/test_urnet_tools_dispatch_wrapper.sh' "$REPO/.github/workflows/build.yml"

printf 'PASS=%s FAIL=%s\n' "$pass" "$fail"
test "$fail" -eq 0
