package main

import (
	"fmt"
	"strings"
	"sync/atomic"
)

var authOutcomeCounts [4]atomic.Uint64

const (
	authOK = iota
	authRejected
	authRateLimited
	authError
)

func authOutcomeMetrics() string {
	var b strings.Builder
	b.WriteString("# HELP urnet_auth_outcomes_total Provider authentication attempts by outcome.\n# TYPE urnet_auth_outcomes_total counter\n")
	for i, name := range []string{"ok", "rejected", "rate_limited", "error"} {
		fmt.Fprintf(&b, "urnet_auth_outcomes_total{result=%q} %d\n", name, authOutcomeCounts[i].Load())
	}
	b.WriteString("# HELP urnet_identity_recovery_total Provider identity recovery events.\n# TYPE urnet_identity_recovery_total counter\n")
	for event, count := range identityRecoveryStatus() {
		fmt.Fprintf(&b, "urnet_identity_recovery_total{event=%q} %d\n", event, count)
	}
	return b.String()
}
