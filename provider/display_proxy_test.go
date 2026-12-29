package main

import (
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

func TestSavedUpRequiresThisProcessToReachSameIdentity(t *testing.T) {
	connect.ResetProxyHealthForTesting()
	t.Cleanup(connect.ResetProxyHealthForTesting)
	connect.SetSavedProxyUp([]string{"a", "b", "b", "direct"})
	connect.NoteLiveProxyHealth("c", "up", time.Time{})
	connect.NoteLiveProxyHealth("a", "up", time.Time{})
	connect.NoteLiveProxyHealth("a", "offline", time.Time{})
	p, _ := productionSnapshotSources().pool()
	if p.Up != 1 || p.SavedUnreached != 1 {
		t.Fatalf("pool %+v", p)
	}
	connect.NoteLiveProxyHealth("b", "up", time.Time{})
	if connect.SavedProxyUnreached() != 0 {
		t.Fatal("reached proxy still counted as saved only")
	}
}

func TestProxyHealthMetricDoesNotPromoteSavedGrades(t *testing.T) {
	connect.ResetProxyHealthForTesting()
	t.Cleanup(connect.ResetProxyHealthForTesting)
	state := &ProxyState{Proxies: map[string]ProxyEntry{"a": {Health: "up"}, "b": {Health: "up"}, "c": {Health: "dead"}}}
	connect.NoteLiveProxyHealth("b", "dead", time.Time{})
	connect.NoteLiveProxyHealth("c", "up", time.Time{})
	got := renderProxyStateMetrics(state)
	for _, want := range []string{`urnet_proxy_health{status="up"} 1`, `urnet_proxy_health{status="last_known_up"} 1`, `urnet_proxy_health{status="dead"} 1`} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %s in %s", want, got)
		}
	}
	if state.Proxies["c"].Health != "dead" {
		t.Fatal("scrape rewrote saved health")
	}
}

func TestSavedUpDropsProxiesNoLongerConfigured(t *testing.T) {
	connect.ResetProxyHealthForTesting()
	t.Cleanup(connect.ResetProxyHealthForTesting)
	connect.SetSavedProxyUp([]string{"kept", "removed"})
	connect.RetainSavedProxyUp(func(key string) bool { return key == "kept" })
	if n := connect.SavedProxyUnreached(); n != 1 {
		t.Fatalf("saved unreached = %d, want 1", n)
	}
}
