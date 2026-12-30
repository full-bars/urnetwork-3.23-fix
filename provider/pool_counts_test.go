package main

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// The pool and the direct state come from one registry pass, so direct changing
// between two reads cannot move a count.
func TestPaceCountsWhileDirectChanges(t *testing.T) {
	connect.ResetProxyHealthForTesting()
	t.Cleanup(connect.ResetProxyHealthForTesting)
	for i, key := range []string{directProxyKey, "a:1", "b:1", "c:1", "d:1", "e:1"} {
		connect.RegisterProxy(i, key, key)
	}
	connect.NoteLiveProxyHealth("a:1", "up", time.Time{})

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			connect.NoteLiveProxyHealth(directProxyKey, "up", time.Time{})
			connect.NoteLiveProxyHealth(directProxyKey, "dead", time.Time{})
		}
	}()
	defer func() { close(stop); wg.Wait() }()

	for i := 0; i < 20000; i++ {
		up, total, connecting := paceCounts()
		if up != 1 || total != 5 || connecting != 4 {
			t.Fatalf("read %d: up %d total %d connecting %d, want 1/5/4", i, up, total, connecting)
		}
	}
}

// The heartbeat report says itself whether direct is in its up count. A state
// read later must not change it.
func TestProxyDisplayCountsIgnoreLaterDirectState(t *testing.T) {
	report := connect.ProxyHealthReport{Up: 1}
	later := map[string]connect.ProxyHealthStatus{directProxyKey: {Health: "up"}, "a:1": {Health: "up"}}
	if c := proxyDisplayCounts(report, later); c.up != 1 {
		t.Fatalf("up = %d, want 1", c.up)
	}
}

// A wait under the reconnect budget is named apart from connecting.
func TestSnapshotNamesReconnectWaits(t *testing.T) {
	px := SnapshotProxies{Up: 1, Connecting: 13, LoginFailing: 1, ReconnectWait: 10}
	summary := proxySummaryCounts(px, nil)
	for _, want := range []string{"Total proxies:      14", "Connecting:         2", "Waiting to retry:   10", "Failing to log in:  1"} {
		if !strings.Contains(summary, want) {
			t.Fatalf("summary lacks %q:\n%s", want, summary)
		}
	}
	if line := proxyActivityCounts(px, nil); !strings.Contains(line, "Connecting: 2 ") || !strings.Contains(line, "Waiting to retry: 10") {
		t.Fatalf("activity = %s", line)
	}
}

func TestStateFileCountsProxiesOnly(t *testing.T) {
	report := connect.ProxyHealthReport{
		Up: 2, DirectUp: true,
		Connecting: []string{"proxy[2] (b:1)"},
		Parked:     []string{"proxy[3] (c:1)", "proxy[4] (d:1)"},
		Dead:       []string{"proxy[5] (e:1)"},
		Degraded:   []string{"proxy[0] (direct)"},
	}
	out := formatStateFile(report, time.Unix(0, 0))
	want := "Up: 1 | Down: 1 (dropped 0, dead 1) | Connecting: 1 | Waiting to reconnect: 2 | Held by the platform: 0"
	if !strings.Contains(out, want) {
		t.Fatalf("header lacks %q:\n%s", want, out)
	}
}
