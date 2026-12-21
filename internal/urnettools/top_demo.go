package urnettools

import (
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/urnetwork/connect"
)

// Demo mode (`urnet-tools top --demo`, deliberately not in the help text) draws
// the screen from synthetic snapshots so it can be looked at, or captured in
// tmux, on a box with no provider. Every value is a pure function of the clock
// it is given, so the same instant always gives the same picture and tests can
// assert on it. It never discovers providers and never touches real state.

const (
	demoHistoryLen = 600
	demoMiB        = 1 << 20
)

// demoAnchor is the fixed instant demo uptime counts from, so uptime advances
// with the clock without any state.
var demoAnchor = time.Date(2026, 9, 1, 8, 0, 0, 0, time.UTC)

// demoProvider is the one provider a demo session shows.
func demoProvider() Provider {
	return Provider{Unit: "urnetwork-demo.service", User: "demo", Network: "demo", Running: true}
}

// stripDemoFlag removes --demo from args and reports whether it was there. It
// runs before the real flag parsers so they never see it.
func stripDemoFlag(args []string) (demo bool, rest []string) {
	for _, a := range args {
		if a == "--demo" {
			demo = true
			continue
		}
		rest = append(rest, a)
	}
	return demo, rest
}

// demoRateAt is the billable rate in bytes per second at instant t: two
// overlapping waves, and a short quiet spell every 15 minutes so the idle state
// and its hint get drawn too.
func demoRateAt(t time.Time) float64 {
	s := float64(t.Unix())
	if int64(s)%900 >= 780 && int64(s)%900 < 840 {
		return 0
	}
	r := 22*demoMiB + 14*demoMiB*math.Sin(2*math.Pi*s/180) + 5*demoMiB*math.Sin(2*math.Pi*s/37)
	if r < 0 {
		r = 0
	}
	return math.Round(r)
}

// demoRateAtF is demoRateAt at a fractional instant, so the live counters move
// smoothly between whole seconds. It agrees with demoRateAt on whole seconds.
func demoRateAtF(t time.Time) float64 {
	s := float64(t.UnixNano()) / 1e9
	if m := int64(s) % 900; m >= 780 && m < 840 {
		return 0
	}
	return 22*demoMiB + 14*demoMiB*math.Sin(2*math.Pi*s/180) + 5*demoMiB*math.Sin(2*math.Pi*s/37)
}

// demoTotalFactor is how much more total traffic there is than billable in the
// demo: everything moved is billable plus 60%.
const demoTotalFactor = 1.6

// demoV6Share is the share of each demo lane that reads as IPv6, so the
// IPv4 / IPv6 page shows a split that is not all one family.
const demoV6Share = 0.22

// demoLive integrates the demo rate into cumulative counters for the light
// traffic poll, the way a real provider's byte counters grow.
type demoLive struct {
	mu       sync.Mutex
	last     time.Time
	billable float64
}

// demoTopSource serves synthetic snapshots computed from now(), and live
// counters that grow with it.
type demoTopSource struct {
	now  func() time.Time
	live *demoLive
}

func newDemoTopSource(now func() time.Time) topSource {
	return demoTopSource{now: now, live: &demoLive{}}
}

// FetchTraffic advances the counters to now in 100ms steps and reports them.
func (d demoTopSource) FetchTraffic(Provider) (*LiveTraffic, error) {
	now := d.now()
	d.live.mu.Lock()
	defer d.live.mu.Unlock()
	if d.live.last.IsZero() {
		d.live.last = now
	}
	for t := d.live.last; t.Before(now); {
		step := min(100*time.Millisecond, now.Sub(t))
		d.live.billable += demoRateAtF(t.Add(step/2)) * step.Seconds()
		t = t.Add(step)
	}
	d.live.last = now
	billable := uint64(d.live.billable)
	total := uint64(d.live.billable * demoTotalFactor)
	// The split is exact: rx is a share rounded down, tx takes the rest, so the
	// four counters add up to the two sums a reader that predates them sees.
	billableRx := billable * 3 / 4
	billableTx := billable - billableRx
	totalRx := total * 7 / 10
	totalTx := total - totalRx
	// Give the direct H3 connection a small share of the demo traffic.
	h3Rx, h3Tx := totalRx/200, totalTx/200
	minutes := uint64(max(now.Sub(demoAnchor)/time.Minute, 0))
	return &LiveTraffic{
		AtUnixNano:      now.UnixNano(),
		BillableBytes:   billable,
		TotalBytes:      total,
		BillableRxBytes: &billableRx,
		BillableTxBytes: &billableTx,
		TotalRxBytes:    &totalRx,
		TotalTxBytes:    &totalTx,
		Transports: &LiveTransports{
			H3: &LiveTransport{
				BytesRx: h3Rx, BytesTx: h3Tx, Up: new(int64(1)),
				Attempts: new(31 + minutes/6), Failures: new(7 + minutes/30),
				OldestSessionMS: new(int64(1_460_000)), LastErrorClass: "timeout",
				DatagramDrops: new(2 + minutes/10),
			},
			H1WebSocket: &LiveTransport{
				Up: new(int64(1)), Attempts: new(45 + minutes/5), Failures: new(3 + minutes/20),
				OldestSessionMS: new(int64(822_000)),
			},
			H1Plus: &LiveTransport{
				BytesRx: totalRx - h3Rx, BytesTx: totalTx - h3Tx, Up: new(int64(60)),
				Attempts: new(102 + minutes), Failures: new(6 + minutes/15),
				OldestSessionMS: new(int64(7_380_000)), LastErrorClass: "io",
			},
			DNS: &LiveTransport{
				Up: new(int64(0)), Attempts: new(18 + minutes/4), Failures: new(9 + minutes/4),
				LastErrorClass: "timeout", NextRetryMS: new((30*time.Second - time.Duration(now.Second()%30)*time.Second).Milliseconds()),
			},
		},
	}, nil
}

// demoDirection fills one lane's figures from its history, the way the
// provider's sampler fills a real lane: the newest sample, the mean of the
// newest 60 and 300 samples, and the whole ring.
func demoDirection(hist []float64) SnapshotTrafficDirection {
	if len(hist) == 0 {
		return SnapshotTrafficDirection{}
	}
	var sum1, sum5 float64
	for i := len(hist) - 1; i >= 0 && len(hist)-i <= 300; i-- {
		if len(hist)-i <= 60 {
			sum1 += hist[i]
		}
		sum5 += hist[i]
	}
	return SnapshotTrafficDirection{
		NowBps:     hist[len(hist)-1],
		Avg1mBps:   math.Round(sum1 / float64(min(60, len(hist)))),
		Avg5mBps:   math.Round(sum5 / float64(min(300, len(hist)))),
		HistoryBps: hist,
	}
}

func (d demoTopSource) Fetch(Provider) (*NodeSnapshot, error) {
	now := d.now().UTC().Truncate(time.Second)

	hist := make([]float64, demoHistoryLen)
	var sum1, sum5 float64
	for i := range hist {
		hist[i] = demoRateAt(now.Add(-time.Duration(demoHistoryLen-1-i) * time.Second))
		if i >= demoHistoryLen-60 {
			sum1 += hist[i]
		}
		if i >= demoHistoryLen-300 {
			sum5 += hist[i]
		}
	}
	nowBps := hist[demoHistoryLen-1]

	state := "flowing"
	var hint *string
	if nowBps == 0 {
		state = "idle"
		h := "no traffic assigned by the platform right now (demo)"
		hint = &h
	}
	s := float64(now.Unix())
	prev := "v3.23.0-fix.32.0"
	memLimit := uint64(4 * 1024 * demoMiB)
	rss := uint64((2300 + 220*math.Sin(s/19)) * demoMiB)
	fds, fdLimit := 310+int(20*math.Sin(s/50)), 65536

	totalHist := make([]float64, len(hist))
	for i, v := range hist {
		totalHist[i] = math.Round(v * demoTotalFactor)
	}
	uptime := now.Sub(demoAnchor).Seconds()
	lifetime := uint64(281 * 1024 * 1024 * 1024 * 1024)
	traffic := &SnapshotTraffic{
		BillableBytes:         uint64(22 * demoMiB * uptime),
		TotalBytes:            uint64(22 * demoMiB * uptime * demoTotalFactor),
		LifetimeBillableBytes: &lifetime,
		TotalNowBps:           math.Round(nowBps * demoTotalFactor),
		TotalAvg1mBps:         math.Round(sum1 / 60 * demoTotalFactor),
		TotalAvg5mBps:         math.Round(sum5 / 300 * demoTotalFactor),
		TotalHistoryBps:       totalHist,
	}

	// The direction block splits each quantity: rx is the download (the larger
	// share here), tx the upload, and the pair adds back to the sum above.
	split := func(src []float64, downShare float64) (down, up []float64) {
		down = make([]float64, len(src))
		up = make([]float64, len(src))
		for i, v := range src {
			d := math.Round(v * downShare)
			down[i], up[i] = d, v-d
		}
		return down, up
	}
	billableDown, billableUp := split(hist, 0.75)
	totalDown, totalUp := split(totalHist, 0.7)
	// The family block splits each lane again by IP version, so the IPv4 / IPv6
	// page has real data in demo mode. IPv4 is the remainder of each lane.
	family := func(src []float64) SnapshotFamilySplit {
		v6 := make([]float64, len(src))
		v4 := make([]float64, len(src))
		for i, v := range src {
			s := math.Round(v * demoV6Share)
			v6[i], v4[i] = s, v-s
		}
		return SnapshotFamilySplit{V4: demoDirection(v4), V6: demoDirection(v6)}
	}
	traffic.Directions = &SnapshotTrafficDirections{
		BillableRx: demoDirection(billableDown),
		BillableTx: demoDirection(billableUp),
		TotalRx:    demoDirection(totalDown),
		TotalTx:    demoDirection(totalUp),
		Families: &SnapshotTrafficFamilies{
			BillableRx: family(billableDown),
			BillableTx: family(billableUp),
			TotalRx:    family(totalDown),
			TotalTx:    family(totalUp),
		},
	}

	// The load swings between 0.3 and 0.9 of a core, so the CPU seconds are its
	// running total.
	cpuSeconds := 0.6*s - 15*math.Cos(s/50)
	return &NodeSnapshot{
		V:               1,
		Version:         "v3.23.0-fix.demo",
		PreviousVersion: &prev,
		StartedAt:       demoAnchor.Format(time.RFC3339),
		Now:             now.Format(time.RFC3339),
		UptimeSeconds:   now.Sub(demoAnchor).Seconds(),
		State:           state,
		H3Mode:          "on",
		Rate: SnapshotRate{
			NowBps:                 nowBps,
			Avg1mBps:               math.Round(sum1 / 60),
			Avg5mBps:               math.Round(sum5 / 300),
			HistoryIntervalSeconds: 1,
			HistoryBps:             hist,
		},
		Clients: 150 + int(60*math.Sin(s/90)),
		Sessions: SnapshotSessions{
			PQE: 90 + int(20*math.Sin(s/70)), Classical: 60,
			Handshake: &SnapshotHandshake{
				Attempts: new(int64(2743)), TLSOK: new(int64(2607)), TLSFailed: new(int64(128)),
				Verified: new(int64(2351)), IdentityFailed: new(int64(12)),
				PQE: new(int64(2081)), NoPQE: new(int64(270)),
				Curves: []SnapshotHandshakeCurve{
					{Curve: "X25519MLKEM768", Count: new(int64(2292))},
					{Curve: "X25519", Count: new(int64(315))},
				},
			},
		},
		Proxies: SnapshotProxies{
			Up: 58, Degraded: 2, Connecting: 1, Dead: 3,
			UDP: &SnapshotProxyUDP{
				OK: 46, NoRelay: 8, Mismatch: 2, Unknown: 3, Unchecked: 1,
			},
			IPv6: &SnapshotProxyIPv6{
				Yes: 12, No: 8, Unknown: 38, NotProbed: 2,
				UDPYes: 3, UDPNo: 1, UDPUnknown: 8,
			},
		},
		Pressure: math.Round((0.21+0.1*math.Sin(s/120))*100) / 100,
		Restart:  SnapshotRestart{Reason: "update", CleanShutdown: true},
		Resources: SnapshotResources{
			HeapInuseBytes: uint64(1800*demoMiB) + uint64(120*demoMiB*(1+math.Sin(s/60))/2),
			MemLimitBytes:  &memLimit,
			RSSBytes:       &rss,
			CPUSeconds:     &cpuSeconds,
			Host:           demoHostResources(s, uptime),
			Goroutines:     1200 + int(40*math.Sin(s/45)),
			OpenFDs:        &fds,
			FDLimit:        &fdLimit,
		},
		IdleHint: hint,
		Traffic:  traffic,
	}, nil
}

// FetchInternals is a runtime reading that follows the clock: the goroutine
// count agrees with the snapshot's, and the counters grow the way a busy
// provider's do.
func (d demoTopSource) FetchInternals(Provider) (*NodeInternals, error) {
	now := d.now().UTC()
	s := float64(now.Unix())
	up := now.Sub(demoAnchor).Seconds()
	return &NodeInternals{
		AtUnixNano:       now.UnixNano(),
		Goroutines:       uint64(1200 + int(40*math.Sin(s/45))),
		HeapObjectsBytes: uint64(1500*demoMiB) + uint64(90*demoMiB*(1+math.Sin(s/60))/2),
		HeapStacksBytes:  uint64(96 * demoMiB),
		HeapGoalBytes:    uint64(2100 * demoMiB),
		GOGC:             100,
		GCCycles:         uint64(up / 6),
		AllocBytes:       uint64(310 * demoMiB * up),
		IntervalSeconds:  1,
		GCPauseP99Ms:     0.4 + 0.3*(1+math.Sin(s/31))/2,
		SchedLatP99Ms:    0.6 + 0.5*(1+math.Sin(s/23))/2,
		GCCPUFraction:    0.03 + 0.02*(1+math.Sin(s/40))/2,
	}, nil
}

func (d demoTopSource) FetchGoroutines(Provider) (*GoroutineGroups, error) {
	in, _ := d.FetchInternals(Provider{})
	total := int(in.Goroutines)
	a, b, c := total*55/100, total*25/100, total*12/100
	return &GoroutineGroups{
		AtUnixNano: in.AtUnixNano,
		Total:      total,
		Groups: []GoroutineGroup{
			{"github.com/urnetwork/connect.(*Client).run", a},
			{"github.com/urnetwork/connect.(*Transfer).loop", b},
			{"github.com/urnetwork/connect.(*ProxyConn).read", c},
			{"net/http.(*persistConn).readLoop", total - a - b - c},
		},
	}, nil
}

func demoHostResources(seconds, uptime float64) *SnapshotHostResources {
	// Integrate the changing busy fraction so successive counter deltas move.
	total := uint64(800 * uptime)
	busy := uint64(max(0, 800*(0.42*uptime+3*(math.Cos(float64(demoAnchor.Unix())/15)-math.Cos(seconds/15)))))
	return &SnapshotHostResources{
		CPUTotalJiffies:   &total,
		CPUBusyJiffies:    &busy,
		CPUCores:          new(uint64(8)),
		MemTotalBytes:     new(uint64(16 * 1024 * demoMiB)),
		MemAvailableBytes: new(uint64((8200 + 900*math.Sin(seconds/33)) * demoMiB)),
		MemFreeBytes:      new(uint64((4200 + 700*math.Sin(seconds/33)) * demoMiB)),
		CachedBytes:       new(uint64((3900 + 300*math.Cos(seconds/25)) * demoMiB)),
		BuffersBytes:      new(uint64(160 * demoMiB)),
		SwapTotalBytes:    new(uint64(2048 * demoMiB)),
		SwapFreeBytes:     new(uint64((1800 + 100*math.Sin(seconds/47)) * demoMiB)),
	}
}

func (d demoTopSource) FetchCPUWindow(Provider) (*panelCPUWindow, error) {
	return panelCPUFixture(), nil
}

func (d demoTopSource) FetchExtender(Provider) ExtenderReading {
	return ExtenderReading{Source: SourceControlSocket, Known: true, Running: true, CarrierBytes: []ExtenderCarrierBytes{
		{Carrier: "tcp-443", RateInBps: 400000, RateOutBps: 250000, LiveConns: 12},
		{Carrier: "udp-443", RateInBps: 150000, RateOutBps: 90000, LiveConns: 7},
		{Carrier: "udp-4053", RateInBps: 30000, RateOutBps: 12000, LiveConns: 2},
		{Carrier: "udp-53", RateInBps: 8000, RateOutBps: 4000, LiveConns: 1},
	}}
}

// FetchProxyCells returns a deterministic 64-proxy synthetic pool (plus direct
// index 0) matching demoTopSource.Fetch's proxy counts so --demo exercises the
// heatmap, IPv6 layer and three linked maps.
func (d demoTopSource) FetchProxyCells(Provider) ([]proxyCell, error) {
	cells := make([]proxyCell, 0, 65)
	cells = append(cells, proxyCell{index: 0, state: connect.ProxyCellUp, bucket: 4, clients: 12})
	for i := 1; i <= 64; i++ {
		state := uint8(connect.ProxyCellUp)
		bucket := uint8((i*3 + 1) % 7)
		clients := uint8(1 + i%6)
		switch {
		case i == 59 || i == 60:
			state = connect.ProxyCellDegraded
			bucket = 1
		case i == 61:
			state = connect.ProxyCellConnecting
			bucket, clients = 0, 0
		case i >= 62:
			state = connect.ProxyCellDead
			bucket, clients = 0, 0
		}
		cells = append(cells, proxyCell{index: i, state: state, bucket: bucket, clients: clients})
	}
	return cells, nil
}

// FetchProxyCellDetail returns synthetic per-proxy UDP and IPv6 verdicts
// matching demoTopSource.Fetch's UDP and IPv6 summaries.
func (d demoTopSource) FetchProxyCellDetail(Provider) (map[int]ProxyCellDetail, error) {
	detail := make(map[int]ProxyCellDetail, 65)
	detail[0] = ProxyCellDetail{Index: 0, State: connect.ProxyCellUp, UDP: "direct", Clients: 12}
	for i := 1; i <= 64; i++ {
		state := uint8(connect.ProxyCellUp)
		clients := int64(1 + i%6)
		switch {
		case i == 59 || i == 60:
			state = connect.ProxyCellDegraded
		case i == 61:
			state = connect.ProxyCellConnecting
			clients = 0
		case i >= 62:
			state = connect.ProxyCellDead
			clients = 0
		}
		rec := ProxyCellDetail{
			Index:      i,
			Addr:       fmt.Sprintf("198.51.100.%d:1080", i),
			State:      state,
			Clients:    clients,
			AgeSeconds: int64(3600 + i*120),
		}
		if i <= 60 {
			switch {
			case i <= 46:
				rec.UDP = "ok"
			case i <= 54:
				rec.UDP = "no_relay"
			case i <= 56:
				rec.UDP = "mismatch"
			case i <= 59:
				rec.UDP = "unknown"
			default:
				rec.UDP = "unchecked"
			}
			switch {
			case i <= 3:
				rec.IPv6 = "yes"
				rec.IPv6UDP = "yes"
				rec.IPv6Exit = fmt.Sprintf("2001:db8::%x", i)
			case i == 4:
				rec.IPv6 = "yes"
				rec.IPv6UDP = "no"
				rec.IPv6Exit = "2001:db8::4"
			case i <= 12:
				rec.IPv6 = "yes"
				rec.IPv6UDP = "unknown"
				rec.IPv6Exit = fmt.Sprintf("2001:db8::%x", i)
			case i <= 20:
				rec.IPv6 = "no"
			case i <= 58:
				rec.IPv6 = "unknown"
			default:
				// 59, 60: not probed (empty IPv6 field)
			}
		}
		detail[i] = rec
	}
	return detail, nil
}
