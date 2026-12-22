#!/bin/bash
set -eu
cd "$(dirname "$0")"
check() { bash check-shakedown-report.sh - "$1"; }
reject() { if check "$1"; then echo "accepted incomplete or failed report" >&2; exit 1; fi; }
for prefix in '' 'DOCKER '; do
  report="===== SUMMARY =====
PASS=1 FAIL=0 SKIP=2 TIER1_FAIL=0
${prefix}SHAKEDOWN END 2026-12-22T12:00:00Z"
  check "$prefix" <<< "$report"
  reject "$prefix" <<< ""
  reject "$prefix" <<< "${report#*$'\n'}"
  reject "$prefix" <<< "${report%$'\n'*}"
  reject "$prefix" <<< "${report/FAIL=0/FAIL=1}"
  reject "$prefix" <<< "FAIL: earlier failure
$report"
done
