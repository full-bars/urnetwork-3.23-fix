package connect

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func seriesTotals(n int, f func(i int) uint64) map[string]uint64 {
	out := map[string]uint64{}
	for i := 0; i < n; i++ {
		out[fmt.Sprintf("p%03d", i)] = f(i)
	}
	return out
}

func sortedKeep(keep map[string]bool) string {
	var out []string
	for k := range keep {
		out = append(out, k)
	}
	return strings.Join(out, ",")
}

// The top N earners are the members, and every proxy is a member without a limit.
func TestProxySeriesSelectsTopEarners(t *testing.T) {
	s := newProxySeriesSelector()
	now := time.Unix(1_000_000, 0)
	totals := seriesTotals(50, func(i int) uint64 { return uint64(i) * 1000 }) // p049 earns most
	keep, st := s.selectKeys(now, totals, 10)
	if len(keep) != 10 || st.Tracked != 50 || st.Exported != 10 {
		t.Fatalf("selected %d, stats %+v", len(keep), st)
	}
	for i := 40; i < 50; i++ {
		if !keep[fmt.Sprintf("p%03d", i)] {
			t.Fatalf("p%03d is a top earner but is not a member: %s", i, sortedKeep(keep))
		}
	}
	all, _ := newProxySeriesSelector().selectKeys(now, totals, -1)
	if len(all) != 50 {
		t.Fatalf("no limit selected %d, want 50", len(all))
	}
	none, _ := newProxySeriesSelector().selectKeys(now, totals, 0)
	if len(none) != 0 {
		t.Fatalf("limit 0 selected %d, want 0", len(none))
	}
}

// Lowering the limit to 0 must stop exporting every per-proxy series at once
// and clear member flags, even for proxies admitted less than a day ago.
func TestProxySeriesZeroLimitClearsExistingMembers(t *testing.T) {
	s := newProxySeriesSelector()
	now := time.Unix(1_000_000, 0)
	totals := seriesTotals(20, func(i int) uint64 { return uint64(i+1) * 1000 })

	keep, st := s.selectKeys(now, totals, 5)
	if len(keep) != 5 || st.Exported != 5 {
		t.Fatalf("initial limit 5: selected %d, stats %+v", len(keep), st)
	}

	keep, st = s.selectKeys(now.Add(time.Hour), totals, 0)
	if len(keep) != 0 || st.Exported != 0 {
		t.Fatalf("limit 0 after positive limit: selected %d (exported=%d), want 0", len(keep), st.Exported)
	}
	for k, state := range s.state {
		if state.member {
			t.Fatalf("proxy %s kept member=true after limit 0", k)
		}
	}
}

// A member that slips just below the cutoff is kept, so its series does not come
// and go. It leaves only after a day and only when its rank is well past N.
func TestProxySeriesMembershipIsSticky(t *testing.T) {
	s := newProxySeriesSelector()
	now := time.Unix(1_000_000, 0)
	totals := seriesTotals(50, func(i int) uint64 { return uint64(i) * 1000 })
	s.selectKeys(now, totals, 10) // members: p040..p049

	// p040 stops earning while p039 and p038 overtake it, so it ranks 11th and 12th.
	now = now.Add(time.Hour)
	totals["p039"] += 5000
	totals["p038"] += 5000
	keep, _ := s.selectKeys(now, totals, 10)
	if !keep["p040"] {
		t.Fatalf("p040 left the members after dropping a few ranks: %s", sortedKeep(keep))
	}
	if !keep["p039"] || !keep["p038"] {
		t.Fatalf("the new earners were not admitted at once: %s", sortedKeep(keep))
	}

	// Many proxies overtake p040, but it was admitted less than a day ago.
	now = now.Add(time.Hour)
	for i := 0; i < 30; i++ {
		totals[fmt.Sprintf("p%03d", i)] += 500_000
	}
	keep, _ = s.selectKeys(now, totals, 10)
	if !keep["p040"] {
		t.Fatalf("p040 was evicted before the minimum membership time")
	}
	// A day later it is far past 1.25 x N and goes.
	now = now.Add(25 * time.Hour)
	keep, _ = s.selectKeys(now, totals, 10)
	if keep["p040"] {
		t.Fatalf("p040 stayed a member far below the cutoff after a day")
	}
}

// A proxy that goes away is forgotten, and a counter that restarts counts from its
// new value instead of producing a huge delta.
func TestProxySeriesForgetsGoneProxiesAndHandlesRestarts(t *testing.T) {
	s := newProxySeriesSelector()
	now := time.Unix(1_000_000, 0)
	s.selectKeys(now, map[string]uint64{"a": 1000, "b": 2000}, -1)
	now = now.Add(time.Minute)
	s.selectKeys(now, map[string]uint64{"a": 1500}, -1)
	if _, ok := s.state["b"]; ok {
		t.Fatalf("b stayed tracked after it left the pool")
	}
	now = now.Add(time.Minute)
	s.selectKeys(now, map[string]uint64{"a": 10}, -1) // restart: counter went down
	if got := s.state["a"].lastTotal; got != 10 {
		t.Fatalf("lastTotal = %d after a restart, want 10", got)
	}
}

// Reading billable totals must happen while trafficMu is held so two uncached
// scrapes cannot interleave an older sample after a newer one.
func TestSelectProxySeriesReadsTotalsUnderLock(t *testing.T) {
	pc := &prometheusCounters{}
	now := time.Unix(1_000_000, 0)
	samples := []uint64{100, 200}
	for _, total := range samples {
		pc.selectProxySeries(now, func() map[string]uint64 {
			if pc.trafficMu.TryLock() {
				pc.trafficMu.Unlock()
				t.Fatal("billable totals were read without holding trafficMu")
			}
			return map[string]uint64{"a": total}
		}, -1)
	}
	if got := pc.series.state["a"].lastTotal; got != 200 {
		t.Fatalf("lastTotal = %d, want 200", got)
	}
	if got := pc.series.state["a"].score; got != 200 {
		t.Fatalf("score = %g, want 200", got)
	}
}

// The share gauges describe the lowest earners. Equal earners share equally.
func TestProxySeriesShares(t *testing.T) {
	s := newProxySeriesSelector()
	_, st := s.selectKeys(time.Unix(1, 0), seriesTotals(100, func(i int) uint64 { return 1000 }), 10)
	if st.Share10 < 9.9 || st.Share10 > 10.1 || st.Share50 < 49.9 || st.Share50 > 50.1 {
		t.Fatalf("equal earners: shares %+v, want about 10 and 50", st)
	}
	s = newProxySeriesSelector()
	_, st = s.selectKeys(time.Unix(1, 0), seriesTotals(100, func(i int) uint64 {
		if i < 50 {
			return 0
		}
		return 1000
	}), 10)
	if st.ZeroEarner != 50 || st.Share50 != 0 {
		t.Fatalf("half idle: %+v, want 50 zero earners and a 0 share for the bottom half", st)
	}
}

// A proxy with no billable bytes in the last 24 hours counts as a zero earner
// even though its decayed score stays positive for days, and stops counting as
// one as soon as new billable bytes arrive.
func TestProxySeriesZeroEarnersWindow(t *testing.T) {
	s := newProxySeriesSelector()
	t0 := time.Unix(1_000_000, 0)
	totals := map[string]uint64{"earned": 1000, "never": 0}

	_, st := s.selectKeys(t0, totals, 10)
	if st.ZeroEarner != 1 {
		t.Fatalf("at t0: ZeroEarner = %d, want 1", st.ZeroEarner)
	}

	// Still inside the 24h window: earned is not a zero earner yet.
	_, st = s.selectKeys(t0.Add(23*time.Hour), totals, 10)
	if st.ZeroEarner != 1 {
		t.Fatalf("at 23h: ZeroEarner = %d, want 1", st.ZeroEarner)
	}

	// At 24h and at 7d with no new bytes, earned is a zero earner despite a positive score.
	_, st = s.selectKeys(t0.Add(24*time.Hour), totals, 10)
	if st.ZeroEarner != 2 {
		t.Fatalf("at 24h: ZeroEarner = %d, want 2", st.ZeroEarner)
	}
	_, st = s.selectKeys(t0.Add(7*24*time.Hour), totals, 10)
	if st.ZeroEarner != 2 {
		t.Fatalf("at 7d: ZeroEarner = %d, want 2", st.ZeroEarner)
	}

	// New billable bytes clear zero-earner status immediately.
	totals["earned"] = 1001
	_, st = s.selectKeys(t0.Add(7*24*time.Hour+time.Minute), totals, 10)
	if st.ZeroEarner != 1 {
		t.Fatalf("after earning again: ZeroEarner = %d, want 1", st.ZeroEarner)
	}
}

// The scrape shows only the selected proxies, leaves out zero gauges, and keeps
// the aggregate counters.
func TestPrometheusLimitsPerProxySeries(t *testing.T) {
	const base = 770000
	for i := 0; i < 6; i++ {
		bw := RegisterProxyBandwidth(base + i)
		bw.BillableRx.Store(uint64(1000 * (i + 1)))
		defer UnregisterProxy(base + i)
	}
	savedProm := globalProm.series
	globalProm.series = nil
	SetProxySeriesLimitFunc(func() int { return 2 })
	defer func() { SetProxySeriesLimitFunc(nil); globalProm.series = savedProm }()

	rec := httptest.NewRecorder()
	PrometheusHandler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	body := rec.Body.String()
	count := strings.Count(body, "urnet_proxy_billable_bytes_total{proxy=")
	if exported := metricValue(t, body, "urnet_proxy_series_exported"); exported != 2 {
		t.Fatalf("urnet_proxy_series_exported = %v, want 2", exported)
	}
	if count != 4 { // 2 proxies x in and out
		t.Fatalf("billable per-proxy lines = %d, want 4", count)
	}
	if strings.Contains(body, "urnet_proxy_clients{proxy=") {
		t.Fatalf("a zero urnet_proxy_clients sample was written")
	}
	for _, want := range []string{"urnet_proxy_series_tracked ", "urnet_proxy_zero_earners ", `urnet_proxy_earnings_share{bottom="25"}`, "urnet_billable_bytes_total{direction=\"in\"}"} {
		if !strings.Contains(body, want) {
			t.Fatalf("scrape is missing %q", want)
		}
	}
}

func metricValue(t *testing.T, body, name string) float64 {
	t.Helper()
	for _, line := range strings.Split(body, "\n") {
		if rest, ok := strings.CutPrefix(line, name+" "); ok {
			var v float64
			if _, err := fmt.Sscanf(rest, "%g", &v); err != nil {
				t.Fatalf("bad value for %s: %q", name, rest)
			}
			return v
		}
	}
	t.Fatalf("metric %s not found", name)
	return 0
}
