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

// Direct is reported by its own state and is in none of the proxy counts. The
// node state and the baseline series still see it.
func TestSnapshotNeverCountsDirectAsAProxy(t *testing.T) {
	for _, tc := range []struct{ health, state string }{{"up", "up"}, {"offline", "dropped"}, {"dead", "dead"}, {"connecting", "connecting"}, {"", "none"}} {
		connect.ResetProxyHealthForTesting()
		t.Cleanup(connect.ResetProxyHealthForTesting)
		connect.NoteLiveProxyHealth("a", "up", time.Time{})
		if tc.health == "connecting" {
			connect.RegisterProxy(0, "direct", "direct")
		} else if tc.health != "" {
			connect.NoteLiveProxyHealth("direct", tc.health, time.Now())
		}
		p, _ := productionSnapshotSources().pool()
		if p.Up != 1 || p.total() != 1 || p.DirectState != tc.state {
			t.Errorf("direct %q: %+v", tc.health, p)
		}
		want := 2
		if tc.health == "" {
			want = 1
		}
		if got := p.withDirect().total(); got != want {
			t.Errorf("direct %q: with direct %d, want %d", tc.health, got, want)
		}
	}
	if got := diagVerdictLine(diagStats{ProxiesKnown: true, DirectState: "up"}, time.Now()); got != "no proxies: the direct connection is up" {
		t.Errorf("direct only verdict = %q", got)
	}
}
