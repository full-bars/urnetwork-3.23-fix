#!/bin/bash
# Integration test for the container urnet-tools dispatcher against the REAL
# Docker wrapper.
#
# The contract test stubs both sides, so it can only show the arguments the
# dispatcher would pass. This test runs docker/scripts/urnet-tools.sh itself,
# so a leading flag is proven to reach the operation it names. Every command
# here is harmless without an image: `set` writes one state file under a
# temporary HOME, and `update` runs with PELICAN=yes, where the wrapper stops
# before any download or process work. The Go client is stubbed, so a wrong
# route shows up as `go` on stdout.
#
# The scripts directory is copied to a temporary path so the wrapper keeps its
# helper beside it and can carry an exec bit (the file is 0644 in the repo and
# the image sets the bit at build time). The copy is compared with the repo
# file, so the test runs the real wrapper and not a stand-in.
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

cp -R "$REPO/docker/scripts" "$tmp/scripts"
chmod +x "$tmp/scripts/urnet-tools.sh"
wrapper="$tmp/scripts/urnet-tools.sh"
repo_wrapper="$REPO/docker/scripts/urnet-tools.sh"
cat > "$tmp/go" <<'B'
#!/bin/sh
printf 'go\n'
printf '<%s>\n' "$@"
B
chmod +x "$tmp/go"
mkdir -p "$tmp/home"
export dispatcher tmp wrapper repo_wrapper

run() {
  env HOME="$tmp/home" PELICAN="${PELICAN_STUB:-}" \
    URNET_TOOLS_WRAPPER="$wrapper" URNET_TOOLS_GO_BINARY="$tmp/go" \
    "$dispatcher" "$@"
}
export -f run

t "the wrapper under test is the repo wrapper" bash -c 'cmp -s "$wrapper" "$repo_wrapper"'
t "the wrapper under test is executable" test -x "$wrapper"

# Control: set goes to the Go client, which talks to the provider control
# socket. The shell wrapper itself must refuse set so a direct call cannot
# write a wrong-named file and report success.
t "set routes to Go with container force" bash -c 'out="$(run set node-name probe)"; [ "$out" = "$(printf "go\n<set>\n<node-name>\n<probe>\n<-f>")" ]'
t "set did not write a wrapper state file" bash -c '! test -e "$1/.urnetwork/node-name" && ! test -e "$1/.urnetwork/self-heal"' _ "$tmp/home"
rc=0
out="$(HOME="$tmp/home" URNET_TOOLS_WRAPPER="$wrapper" "$wrapper" set node-name probe 2>&1)" || rc=$?
t "real wrapper set refuses instead of writing a no-op file" bash -c '[ "$1" -ne 0 ] && printf "%s" "$2" | grep -q "Go client"' _ "$rc" "$out"

# A leading flag with a value reaches the operation it names. Under PELICAN
# the update stops before the network, and its message shows which operation
# ran.
t "leading --tag value reaches update" bash -c 'out="$(PELICAN_STUB=yes run --tag v9 update 2>&1)"; case "$out" in *"runtime updates are disabled under Pelican"*) exit 0 ;; esac; echo "$out"; exit 1'
t "leading --tag=value reaches update" bash -c 'out="$(PELICAN_STUB=yes run --tag=v9 update 2>&1)"; case "$out" in *"runtime updates are disabled under Pelican"*) exit 0 ;; esac; echo "$out"; exit 1'
t "leading flag does not send the call to the Go client" bash -c 'out="$(PELICAN_STUB=yes run --tag v9 update 2>&1)"; case "$out" in *go*) echo "routed to the Go client: $out"; exit 1 ;; esac'

# A leading boolean flag the operation does not parse is refused in one line.
t "leading -f before update is refused" bash -c 'out="$(run -f update 2>&1)"; rc=$?; [ "$rc" -eq 2 ] || { echo "rc=$rc"; exit 1; }; [ "$(printf "%s\n" "$out" | grep -c .)" -eq 1 ] || { echo "$out"; exit 1; }; case "$out" in *"-f is not an option of '"'"'update'"'"'"*) exit 0 ;; esac; echo "$out"; exit 1'
t "leading --force before update is refused" bash -c 'out="$(run --force update 2>&1)"; rc=$?; [ "$rc" -eq 2 ] || { echo "rc=$rc"; exit 1; }; case "$out" in *"--force is not an option of '"'"'update'"'"'"*) exit 0 ;; esac; echo "$out"; exit 1'

# A host provider selector has no meaning in the container and is refused.
t "leading --unit value before proxy summary is refused" bash -c 'out="$(run --unit mynet proxy summary 2>&1)"; rc=$?; [ "$rc" -eq 2 ] || { echo "rc=$rc"; exit 1; }; case "$out" in *"--unit selects a provider on the host"*) exit 0 ;; esac; echo "$out"; exit 1'
t "leading --unit=value before proxy summary is refused" bash -c 'out="$(run --unit=mynet proxy summary 2>&1)"; rc=$?; [ "$rc" -eq 2 ] || { echo "rc=$rc"; exit 1; }; case "$out" in *"--unit selects a provider on the host"*) exit 0 ;; esac; echo "$out"; exit 1'
t "trailing --unit value after session load is refused" bash -c 'out="$(run session load f --unit mynet 2>&1)"; rc=$?; [ "$rc" -eq 2 ] || { echo "rc=$rc"; exit 1; }; case "$out" in *"--unit selects a provider on the host"*) exit 0 ;; esac; echo "$out"; exit 1'

# The install and tool-update refusals come from the real wrapper, so these
# checks run against it rather than against the stub in the contract test.
t "reinstall is refused by the real wrapper" bash -c 'out=$(run reinstall 2>&1); rc=$?; [ "$rc" -eq 1 ] || { echo "rc=$rc"; exit 1; }; [ "$(printf "%s\n" "$out" | grep -c .)" -eq 1 ] || { echo "$out"; exit 1; }; case "$out" in *"reinstall"*"is not supported in Docker or should be handled"*) exit 0 ;; esac; echo "$out"; exit 1'
t "uninstall -f is refused by the real wrapper" bash -c 'out=$(run uninstall -f 2>&1); rc=$?; [ "$rc" -eq 1 ] || { echo "rc=$rc"; exit 1; }; [ "$(printf "%s\n" "$out" | grep -c .)" -eq 1 ] || { echo "$out"; exit 1; }; case "$out" in *"uninstall"*"is not supported in Docker or should be handled"*) exit 0 ;; esac; echo "$out"; exit 1'
t "self-update is refused by the real wrapper" bash -c 'out=$(run self-update 2>&1); rc=$?; [ "$rc" -eq 1 ] || { echo "rc=$rc"; exit 1; }; [ "$(printf "%s\n" "$out" | grep -c .)" -eq 1 ] || { echo "$out"; exit 1; }; case "$out" in *"self-update"*"is not supported in Docker or should be handled"*) exit 0 ;; esac; echo "$out"; exit 1'
t "install refusal does not reach the Go client" bash -c 'out=$(run reinstall 2>&1) || true; printf "%s\n" "$out" | grep -qx go && { echo "$out"; exit 1; }; exit 0'

# An unknown leading flag is refused, never dropped.
t "unknown leading flag before update is refused" bash -c 'out="$(run --bogus update 2>&1)"; rc=$?; [ "$rc" -eq 2 ] || { echo "rc=$rc"; exit 1; }; case "$out" in *"--bogus is not an option of '"'"'update'"'"'"*) exit 0 ;; esac; echo "$out"; exit 1'
t "refusal says what to run instead" bash -c 'out="$(run --bogus update 2>&1)"; case "$out" in *"run '"'"'urnet-tools update'"'"' without it"*) exit 0 ;; esac; echo "$out"; exit 1'
t "refusal prints nothing on stdout" bash -c 'out="$(run --bogus update 2>/dev/null)"; [ -z "$out" ] || { echo "$out"; exit 1; }'
t "refusal never runs the operation" bash -c 'out="$(PELICAN_STUB=yes run -f update 2>&1)"; case "$out" in *Pelican*) echo "update ran: $out"; exit 1 ;; esac'
t "wrapper is not told the flag is an operation" bash -c 'out="$(run -f update 2>&1)"; case "$out" in *"Operation"*) echo "$out"; exit 1 ;; esac'

printf 'PASS=%s FAIL=%s\n' "$pass" "$fail"
test "$fail" -eq 0
