#!/bin/bash
# A zero exit alone cannot distinguish completion from an early return.
set -eu
awk -v prefix="$2" '
  /^FAIL:/ { failed=1 }
  /^===== SUMMARY =====/ { summary=NR }
  /^PASS=[1-9][0-9]* FAIL=0 SKIP=[0-9]+ TIER1_FAIL=0$/ { totals=NR }
  END {
    if (failed || !summary || totals != summary+1 || NR <= totals ||
        index($0, prefix "SHAKEDOWN END ") != 1) exit 1
  }
' "$1"
