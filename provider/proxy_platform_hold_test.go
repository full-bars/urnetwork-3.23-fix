package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

func TestPlatformHoldCleanupAndJSON(t *testing.T) {
	entry := ProxyEntry{Health: "held", AuthFailures: 100000, Source: "url"}
	state := &ProxyState{Proxies: map[string]ProxyEntry{"proxy:1": entry}}
	dead, inactive, degraded, auth := collectRemoveDeadCandidates(state, removeDeadOptions{degradedDur: time.Hour, authFailMin: 1}, 48*time.Hour)
	if len(dead)+len(inactive)+len(degraded)+len(auth) != 0 {
		t.Fatal("held identity selected for cleanup")
	}
	if !proxyHeldOrConnecting(ProxyURLEntry{}, "proxy:1", map[string]connect.ProxyHealthStatus{"proxy:1": {Health: "held"}}) {
		t.Fatal("held identity was not protected from URL probe eviction")
	}
	data, err := json.Marshal(SnapshotProxies{Up: 1, Degraded: 2, Connecting: 3, Dead: 4, Held: 5, HeldUntilMin: 10, HeldUntilMax: 20})
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"up", "degraded", "connecting", "dead", "held", "held_until_min", "held_until_max"} {
		if _, ok := fields[key]; !ok {
			t.Fatalf("missing key %s", key)
		}
	}
	out := formatStateFile(connect.ProxyHealthReport{Held: []connect.HeldProxy{{Entry: "proxy[1] (proxy:1)", Until: time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)}}}, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	if !strings.Contains(out, "HELD") || !strings.Contains(out, "proxy:1") || strings.Contains(out, "DROPPED") {
		t.Fatalf("unexpected report: %s", out)
	}
}

func TestPlatformHoldTrimRankMatchesUp(t *testing.T) {
	if held, up := healthRank("held"), healthRank("up"); held != up {
		t.Fatalf("trim health rank for held is %d, want up rank %d", held, up)
	}
}
