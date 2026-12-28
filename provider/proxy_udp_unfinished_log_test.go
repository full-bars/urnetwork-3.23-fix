package main

import (
	"errors"
	"strings"
	"testing"

	"github.com/urnetwork/connect"
)

// A check that learned no UDP exit must not report a working relay.
func TestUnfinishedUDPCheckDoesNotClaimAWorkingRelay(t *testing.T) {
	settings := &connect.ProxySettings{Address: "198.51.100.7:1080"}
	for _, reason := range []error{errStunCheckCutShort, errStunUnconfirmed} {
		out := captureTlog(t, func() {
			logProxyUDPResult(settings, nil, proxyUDPResult{Status: proxyUDPUnknown, Err: reason})
		})
		if !strings.Contains(out, "udp check not finished ("+reason.Error()+")") || strings.Contains(out, "relay works") {
			t.Fatalf("log for %q = %q", reason, out)
		}
	}
	out := captureTlog(t, func() {
		logProxyUDPResult(settings, nil, proxyUDPResult{Status: proxyUDPUnknown, UDPExit: "192.0.2.2", Err: errors.New("no answer")})
	})
	if !strings.Contains(out, "udp relay works (exit 192.0.2.2)") {
		t.Fatalf("log with an exit = %q", out)
	}
}
