package main

import (
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// billable_today on the [traffic] total line is the fleet-wide sum since
// midnight. A proxy that moved zero bytes this tick must still count its
// earlier-today billable bytes, and earning=yes requires billable bytes to
// move on this tick with a client connected.
func TestFleetBillableTodayIncludesIdleProxies(t *testing.T) {
	idle := &connect.ProxyBandwidth{}
	idle.BillableRx.Store(5000)
	active := &connect.ProxyBandwidth{}
	active.BillableRx.Store(600)
	active.BillableTx.Store(400)
	bw := map[string]*connect.ProxyBandwidth{
		"proxy[1] (active)": active,
		"proxy[2] (idle)":   idle,
	}
	checkpoint := map[string]uint64{
		"proxy[1] (active)": 0,
		"proxy[2] (idle)":   0,
	}

	total, today := fleetBillableToday(bw, checkpoint)
	if total != 6000 {
		t.Fatalf("total billable today = %d, want 6000 (idle proxy dropped)", total)
	}
	if today["proxy[1] (active)"] != 1000 || today["proxy[2] (idle)"] != 5000 {
		t.Fatalf("per-proxy today = %v, want active 1000 and idle 5000", today)
	}
}

func TestFleetBillableTodayAnchorsFirstSightAndRebasesOnReset(t *testing.T) {
	bw := &connect.ProxyBandwidth{}
	bw.BillableRx.Store(777)
	graph := map[string]*connect.ProxyBandwidth{"p": bw}
	checkpoint := map[string]uint64{}

	total, today := fleetBillableToday(graph, checkpoint)
	if total != 0 || today["p"] != 0 {
		t.Fatalf("first sight = (%d, %d), want 0 (restored total is not today's traffic)", total, today["p"])
	}
	if checkpoint["p"] != 777 {
		t.Fatalf("first sight checkpoint = %d, want 777", checkpoint["p"])
	}

	bw.BillableRx.Store(900)
	total, today = fleetBillableToday(graph, checkpoint)
	if total != 123 || today["p"] != 123 {
		t.Fatalf("after growth = (%d, %d), want 123", total, today["p"])
	}

	// A proxy restart hands back a zeroed counter below the checkpoint.
	bw.BillableRx.Store(500)
	total, today = fleetBillableToday(graph, checkpoint)
	if total != 0 || today["p"] != 0 {
		t.Fatalf("after reset = (%d, %d), want 0", total, today["p"])
	}
	if checkpoint["p"] != 500 {
		t.Fatalf("reset checkpoint = %d, want 500", checkpoint["p"])
	}

	bw.BillableRx.Store(800)
	total, today = fleetBillableToday(graph, checkpoint)
	if total != 300 || today["p"] != 300 {
		t.Fatalf("after post-reset growth = (%d, %d), want 300", total, today["p"])
	}
}

func TestTrafficEarning(t *testing.T) {
	for _, tc := range []struct {
		name    string
		delta   uint64
		clients int64
		want    bool
	}{
		{"this tick bytes with clients", 100, 1, true},
		{"this tick bytes without clients", 100, 0, false},
		{"no bytes this tick with clients", 0, 3, false},
		{"nothing at all", 0, 0, false},
	} {
		if got := trafficEarning(tc.delta, tc.clients); got != tc.want {
			t.Errorf("%s: trafficEarning(%d, %d) = %v, want %v", tc.name, tc.delta, tc.clients, got, tc.want)
		}
	}
}

func TestTrafficVelocityComparesAndPrintsRates(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	v := trafficVelocity{lastLog: base.Add(-10 * time.Minute)}
	if line := v.observe(base, 60, 60_000, 0); line != "" {
		t.Fatalf("first tick logged %q", line)
	}
	// Previous tick: 60s at 1 KB/s. Current tick: 10s at 600 KB/s. The old
	// code divided the previous tick's bytes by 10s and reported 6 KB/s.
	line := v.observe(base.Add(60*time.Second), 10, 6_000_000, 0)
	if line == "" {
		t.Fatal("no velocity line on a 600x rate rise")
	}
	for _, want := range []string{"600.0x", "rx=600.0 KB/s", "was rx=1.0 KB/s"} {
		if !strings.Contains(line, want) {
			t.Fatalf("velocity line %q lacks %q", line, want)
		}
	}
	if strings.Contains(line, "was rx=6.0 KB/s") {
		t.Fatalf("velocity line divided the previous tick by the current elapsed: %q", line)
	}

	// Inside the throttle window the state still advances, without logging.
	if got := v.observe(base.Add(70*time.Second), 10, 600_000_000, 0); got != "" {
		t.Fatalf("velocity line inside throttle window: %q", got)
	}
	// Once the window has passed, a drop compares and prints the stored rate.
	drop := v.observe(base.Add(7*time.Minute), 60, 60_000, 0)
	if !strings.Contains(drop, "traffic dropping") || !strings.Contains(drop, "rx=1.0 KB/s") || !strings.Contains(drop, "was rx=60.0 MB/s") {
		t.Fatalf("drop line = %q", drop)
	}
}

func TestFmtBytesUsesBinaryUnits(t *testing.T) {
	for _, tc := range []struct {
		in   uint64
		want string
	}{
		{0, "0 B"},
		{1023, "1023 B"},
		{1024, "1 KiB"},
		{2048, "2 KiB"},
		{1 << 20, "1.0 MiB"},
		{5 << 20, "5.0 MiB"},
		{1 << 30, "1.00 GiB"},
		{3 << 30, "3.00 GiB"},
	} {
		if got := fmtBytes(tc.in); got != tc.want {
			t.Errorf("fmtBytes(%d) = %q, want %q", tc.in, got, tc.want)
		}
	}
	if got := fmtRate(1000); got != "1.0 KB/s" {
		t.Errorf("fmtRate(1000) = %q, want decimal 1.0 KB/s", got)
	}
}

func TestProfitContractFields(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		acquired, denied, utilSum uint64
		want                      string
	}{
		{"nothing happened", 0, 0, 0, ""},
		{"denied only", 0, 4, 0, " contracts=0 denied=4 avg_util=n/a"},
		{"acquired and denied", 4, 1, 200, " contracts=4 denied=1 avg_util=50%"},
		{"acquired only", 3, 0, 300, " contracts=3 denied=0 avg_util=100%"},
	} {
		if got := profitContractFields(tc.acquired, tc.denied, tc.utilSum); got != tc.want {
			t.Errorf("%s: profitContractFields(%d, %d, %d) = %q, want %q", tc.name, tc.acquired, tc.denied, tc.utilSum, got, tc.want)
		}
	}
}

func TestTrafficPeakUsesRates(t *testing.T) {
	var p trafficPeak
	// Fast short tick: 600 B/s.
	p.observe(1, 600, 0)
	// Long slow tick moved more raw bytes (12000) but only 200 B/s.
	p.observe(60, 12_000, 0)
	if p.rx != 600 {
		t.Fatalf("peak rx = %v B/s, want 600 (raw-bytes comparison would lower it to 200)", p.rx)
	}
	// A new transmit high updates only tx, and rx keeps its peak.
	p.observe(10, 6000, 12_000)
	if p.rx != 600 || p.tx != 1200 {
		t.Fatalf("peaks = (rx %v, tx %v) B/s, want (600, 1200)", p.rx, p.tx)
	}
	// Sub-second elapsed is clamped to 1s, matching the rate display.
	p.observe(0, 100, 0)
	if p.rx != 600 || p.tx != 1200 {
		t.Fatalf("clamped observe changed peaks: rx %v tx %v", p.rx, p.tx)
	}
}

func TestTrafficVelocitySkipsSmallOrGentleChanges(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	v := trafficVelocity{lastLog: base.Add(-10 * time.Minute)}
	v.observe(base, 60, 6000, 0) // 100 B/s
	// 4x ratio but the rate change is only 300 B/s, below the 100 KiB floor.
	if line := v.observe(base.Add(60*time.Second), 10, 4000, 0); line != "" {
		t.Fatalf("small rate change logged %q", line)
	}
	v.rxRate, v.txRate = 1_000_000, 0
	v.lastLog = base.Add(-10 * time.Minute)
	// Large bytes but only 2.5x, below the 3x ratio.
	if line := v.observe(base.Add(2*time.Minute), 10, 25_000_000, 0); line != "" {
		t.Fatalf("2.5x change logged %q", line)
	}
}

func TestBillableTickDeltaSkipsFirstSightAndKeepalive(t *testing.T) {
	prev := map[string]uint64{}
	cur := map[string]uint64{"p": 1000}
	if got := addProxyDeltas(prev, cur); got != 0 {
		t.Fatalf("first sight delta = %d, want 0", got)
	}
	cur["p"] = 1600
	if got := addProxyDeltas(prev, cur); got != 600 {
		t.Fatalf("growth delta = %d, want 600", got)
	}
	// Same billable total on the next tick: keepalive I/O must not make the
	// line say earning=yes.
	if got := addProxyDeltas(prev, cur); got != 0 {
		t.Fatalf("keepalive delta = %d, want 0", got)
	}
}
