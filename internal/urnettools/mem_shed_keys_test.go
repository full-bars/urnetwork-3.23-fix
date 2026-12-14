package urnettools

import (
	"strings"
	"testing"
)

// `urnet-tools set mem-shed off` must travel as the value "off". Clearing the key falls back to
// the shadow default, so the kill switch would leave the shed logging and never turn it off.
func TestMemShedOffIsSentAsAValueNotAClear(t *testing.T) {
	for _, key := range []string{"mem-shed", "mem_shed"} {
		c, ok := canonicalControlKey(key)
		if !ok || c != "mem_shed" {
			t.Fatalf("canonicalControlKey(%q) = %q, %v; want mem_shed", key, c, ok)
		}
		if treatsOffAsClear(c) {
			t.Errorf("%q must send off as a value: clearing it reverts to shadow, not off", key)
		}
	}
}

// The new tuning keys appear in `urnet-tools set help`.
func TestSetHelpListsTheMetricsAndMemShedKeys(t *testing.T) {
	for _, key := range []string{"mem-shed", "metrics-proxy-series", "metrics-cache-seconds"} {
		found := false
		for _, line := range setKeyHelps {
			if strings.HasPrefix(strings.TrimSpace(line), key+" ") {
				found = true
			}
		}
		if !found {
			t.Errorf("setKeyHelps has no %s line", key)
		}
	}
}
