#!/bin/bash
set -eu
cd "$(dirname "$0")"
source <(sed -n '/^memory_limit_matches() {$/,/^}$/p; /^kernel_cursor() {$/,/^}$/p' shakedown.sh)
memory_limit_matches 1G 1073741824
if memory_limit_matches 1G infinity || memory_limit_matches 2G ""; then exit 1; fi
journalctl() {
  [[ $* == *'-n 1 --show-cursor' ]] || return 2
  echo "$journal"
  return "$rc"
}
rc=0
journal='-- cursor: a=1'
[[ $(kernel_cursor) == a=1 ]]
rc=1
if kernel_cursor; then exit 1; fi
rc=0
journal=empty
if kernel_cursor; then exit 1; fi

# Source only the final check. No service or journal access.
id() { echo 1000; }
date() { echo 10; }
runuser() { return "$stop"; }
j() { echo "$journal"; return "$read_rc"; }
bad() { echo "FAIL $1"; }
t1bad() { bad "$1"; }
ok() { echo "PASS $1"; }
shutdown_result() {
  set +e
  source <(sed -n '/^STOP_T0=/,/^# .*Summary ---/p' shakedown.sh)
}
stop=1
read_rc=1
result=$(shutdown_result)
[[ $result == *"FAIL provider stop failed"* && $result == *"FAIL shutdown journal scan failed"* ]]
stop=0
read_rc=0
result=$(shutdown_result)
[[ $result == *"PASS provider stopped cleanly"* && $result == *"PASS no panic"* ]]
journal='panic: broken'
[[ $(shutdown_result) == *"FAIL panic/fatal"* ]]
