#!/usr/bin/env bash
# Partition the module's packages, and the provider package's tests, into
# disjoint test shards.
#
# Balance, not hashing: the root package and ./provider carry roughly three
# quarters of the test files between them, and ./provider alone spends about
# 820s of a 900s per-package budget under -race on a stock runner (main run
# 46224066229: `FAIL .../provider 818.316s`), so one shard testing it whole sat
# one runner-variance step away from `panic: test timed out after 15m0s`.
# The shards are therefore:
#   shard 0  the root package
#   shard 1  the provider package, odd positions of its sorted test list
#   shard 2  every other package, INCLUDING any package added later
#   shard 3  the provider package, even positions of its sorted test list
# A package under ./provider/ gets no test filter and lands in shard 2, so a
# future subpackage can never be silently cut down to half its tests.
#
# The split is by test name, not by file: `go test` can only select tests with
# -run, and -run takes a regex over the names. The two halves are generated from
# `go test -list` on every call, so a new test joins one of them with no edit
# here, and `--verify` proves the union of the halves equals the full list: the
# failure mode this guards against is a test that runs in no shard at all.
set -euo pipefail

SHARD_COUNT=4
SEP='|'
# Safe ceiling for one -run value: the kernel's MAX_ARG_STRLEN is 128KB.
MAX_SELECTOR=120000

mod=$(go list -m)
all=$(go list ./... | LC_ALL=C sort)
provider_pkg="$mod/provider"

# Package assignment. Prefix matching via awk index(), not grep -E: the module
# path contains dots that would otherwise need escaping in a regex.
shard_pkgs() {
  printf '%s\n' "$all" | awk -v mod="$mod" -v idx="$1" '
    {
      pkg = $0
      if (pkg == mod)                           s = 0
      else if (pkg == mod "/provider")          s = (idx == 1 || idx == 3) ? idx : -1
      else                                      s = 2
      if (s == idx) print pkg
    }'
}

# Every name -run can select in the provider package. -list compiles the test
# binary, so a package that does not build fails here loudly instead of quietly
# yielding an empty half.
provider_test_names() {
  go test -list '.*' "$provider_pkg" |
    grep -E '^(Test|Example|Fuzz|Benchmark)' |
    LC_ALL=C sort
}

# $1 = 1 takes odd positions (1st, 3rd, ...), $1 = 3 takes even positions.
provider_test_half() {
  local want=0
  [ "$1" = 1 ] && want=1
  provider_test_names | awk -v want="$want" 'NR % 2 == want'
}

# The -run value for a provider shard: an anchored alternation of the half's
# names. Names are checked against [A-Za-z0-9_]+ first, so nothing in a test
# name can change the meaning of the regex.
run_regex() {
  local idx=$1 names bad count selector
  names=$(provider_test_half "$idx")
  if [ -z "$names" ]; then
    echo "FAIL: provider shard $idx resolved to no tests" >&2
    exit 1
  fi
  bad=$(printf '%s\n' "$names" | grep -Ev '^[A-Za-z0-9_]+$' || true)
  if [ -n "$bad" ]; then
    echo "FAIL: test names that are not plain identifiers for shard $idx:" >&2
    printf '%s\n' "$bad" >&2
    exit 1
  fi
  count=$(printf '%s\n' "$names" | wc -l | tr -d ' ')
  printf '%s: %s of the provider tests\n' "shard $idx" "$count" >&2
  selector=$(printf '%s\n' "$names" | paste -sd "$SEP" - | sed 's/^/^(/; s/$/)$/')
  # The selector travels as one argv entry and the kernel caps a single
  # argument at 128KB. Say what to do instead of failing in exec later.
  if [ "${#selector}" -gt "$MAX_SELECTOR" ]; then
    echo "FAIL: shard $idx selector is ${#selector} bytes, over the ${MAX_SELECTOR}-byte safe argument size: split the provider tests over more shards" >&2
    exit 1
  fi
  printf '%s\n' "$selector"
}

if [ "${1:-}" = "--verify" ]; then
  assigned=$( for i in $(seq 0 $((SHARD_COUNT - 1))); do shard_pkgs "$i"; done )
  union=$(printf '%s\n' "$assigned" | LC_ALL=C sort -u)
  if [ "$union" != "$all" ]; then
    echo "FAIL: shard partition does not cover every package"
    diff <(printf '%s\n' "$all") <(printf '%s\n' "$union") || true
    exit 1
  fi
  # The provider package is the one package deliberately in two shards, each
  # with half of its tests. Anything else listed twice is a partition bug.
  dupes=$(printf '%s\n' "$assigned" | LC_ALL=C sort | uniq -d)
  if [ "$dupes" != "$provider_pkg" ]; then
    echo "FAIL: unexpected package assigned to more than one shard:"
    diff <(printf '%s\n' "$provider_pkg") <(printf '%s\n' "$dupes") || true
    exit 1
  fi

  full=$(provider_test_names)
  half1=$(provider_test_half 1)
  half3=$(provider_test_half 3)
  if [ -z "$half1" ] || [ -z "$half3" ]; then
    echo "FAIL: a provider test shard is empty (shard 1: $(printf '%s\n' "$half1" | grep -c . || echo 0), shard 3: $(printf '%s\n' "$half3" | grep -c . || echo 0))"
    exit 1
  fi
  both=$(printf '%s\n%s\n' "$half1" "$half3" | LC_ALL=C sort)
  if [ "$both" != "$full" ]; then
    echo "FAIL: provider test shards do not cover every test"
    diff <(printf '%s\n' "$full") <(printf '%s\n' "$both") || true
    exit 1
  fi
  overlap=$(printf '%s\n' "$both" | uniq -d)
  if [ -n "$overlap" ]; then
    echo "FAIL: provider test in more than one shard:"
    printf '%s\n' "$overlap"
    exit 1
  fi

  echo "shard partition covers all $(printf '%s\n' "$all" | wc -l | tr -d ' ') packages and all $(printf '%s\n' "$full" | wc -l | tr -d ' ') provider tests, no overlap"
  exit 0
fi

if [ "${1:-}" = "--run" ]; then
  idx="${2:?usage: test_shard.sh --run <shard-index>}"
  # Only a shard whose whole package list is the provider package takes a
  # filter: -run would otherwise trim every other package in the shard too.
  if [ "$(shard_pkgs "$idx")" = "$provider_pkg" ]; then
    run_regex "$idx"
  fi
  exit 0
fi

shard_pkgs "${1:?usage: test_shard.sh <shard-index>|--run <shard-index>|--verify}"
