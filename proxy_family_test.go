package connect

import (
	"testing"
	"time"
)

func wantFamily(t *testing.T, got, want ProxyBandwidthFamily, what string) {
	t.Helper()
	if got != want {
		t.Fatalf("%s = %+v, want %+v", what, got, want)
	}
}

// TestProxyBandwidthFamilyTotalsSumsV6 proves ProxyBandwidthFamilyTotals sums
// only the IPv6 counters across every registered proxy.
func TestProxyBandwidthFamilyTotalsSumsV6(t *testing.T) {
	resetProxyHealthForTest()

	if f := ProxyBandwidthFamilyTotals(); f != (ProxyBandwidthFamily{}) {
		t.Fatalf("empty registry = %+v, want all zero", f)
	}

	a := RegisterProxyBandwidth(1)
	a.BillableRx.Store(80)
	a.BillableRxV6.Store(20)
	a.BillableTx.Store(150)
	a.BillableTxV6.Store(10)
	a.TotalRx.Store(100)
	a.TotalRxV6.Store(30)
	a.TotalTx.Store(200)
	a.TotalTxV6.Store(50)

	b := RegisterProxyBandwidth(2)
	b.BillableRx.Store(9)
	b.BillableRxV6.Store(5)
	b.BillableTx.Store(11)
	b.BillableTxV6.Store(6)
	b.TotalRx.Store(14)
	b.TotalRxV6.Store(7)
	b.TotalTx.Store(17)
	b.TotalTxV6.Store(8)

	wantFamily(t, ProxyBandwidthFamilyTotals(), ProxyBandwidthFamily{
		BillableRx: 25, BillableTx: 16,
		TotalRx: 37, TotalTx: 58,
	}, "family totals")

	// The IPv4 share the reader derives is a record's base counter minus its
	// IPv6 share, so each record's base must cover its own credit. One record's
	// surplus would hide another record's shortfall in the pool sums, so the
	// invariant is checked per record and then across the pool.
	for _, rec := range []struct {
		name string
		bw   *ProxyBandwidth
	}{{"proxy 1", a}, {"proxy 2", b}} {
		brrx, brtx := rec.bw.BillableRx.Load(), rec.bw.BillableTx.Load()
		trrx, trtx := rec.bw.TotalRx.Load(), rec.bw.TotalTx.Load()
		v6 := ProxyBandwidthFamily{
			BillableRx: rec.bw.BillableRxV6.Load(), BillableTx: rec.bw.BillableTxV6.Load(),
			TotalRx: rec.bw.TotalRxV6.Load(), TotalTx: rec.bw.TotalTxV6.Load(),
		}
		if brrx < v6.BillableRx || brtx < v6.BillableTx || trrx < v6.TotalRx || trtx < v6.TotalTx {
			t.Fatalf("%s: base counters %d/%d/%d/%d do not cover its own IPv6 share %+v", rec.name, brrx, brtx, trrx, trtx, v6)
		}
	}
	brRx, brTx, totRx, totTx := ProxyBandwidthDirectionTotals()
	if brRx < 25 || brTx < 16 || totRx < 37 || totTx < 58 {
		t.Fatalf("base totals %d/%d/%d/%d smaller than the ipv6 share", brRx, brTx, totRx, totTx)
	}
}

// TestProxyBandwidthTrafficTotalsSums covers the aggregate behind one traffic
// reply: every figure is the sum across the registry, the IPv6 lanes carry only
// the IPv6 counters, and the one call agrees with the separate aggregates.
func TestProxyBandwidthTrafficTotalsSums(t *testing.T) {
	resetProxyHealthForTest()

	if got := ProxyBandwidthTrafficTotals(); got != (ProxyBandwidthTraffic{}) {
		t.Fatalf("empty registry = %+v, want all zero", got)
	}

	a := RegisterProxyBandwidth(1)
	a.BillableRx.Store(80)
	a.BillableRxV6.Store(20)
	a.BillableTx.Store(150)
	a.BillableTxV6.Store(10)
	a.TotalRx.Store(100)
	a.TotalRxV6.Store(30)
	a.TotalTx.Store(200)
	a.TotalTxV6.Store(50)
	a.BillableRxPackets.Store(7)
	a.BillableTxPackets.Store(9)

	b := RegisterProxyBandwidth(2)
	b.BillableRxV6.Store(5)
	b.BillableTxV6.Store(6)
	b.TotalRxV6.Store(7)
	b.TotalTxV6.Store(8)
	b.BillableRxPackets.Store(3)
	b.BillableTxPackets.Store(4)

	got := ProxyBandwidthTrafficTotals()
	want := ProxyBandwidthTraffic{
		BillableRx: 80, BillableTx: 150, TotalRx: 100, TotalTx: 200,
		BillableRxPackets: 10, BillableTxPackets: 13,
		V6: ProxyBandwidthFamily{BillableRx: 25, BillableTx: 16, TotalRx: 37, TotalTx: 58},
	}
	if got != want {
		t.Fatalf("traffic totals = %+v, want %+v", got, want)
	}

	// The reply's figures agree with the separately published aggregates.
	bRx, bTx, tRx, tTx := ProxyBandwidthDirectionTotals()
	rxPackets, txPackets := ProxyBandwidthPacketTotals()
	if got.BillableRx != bRx || got.BillableTx != bTx || got.TotalRx != tRx || got.TotalTx != tTx ||
		got.BillableRxPackets != rxPackets || got.BillableTxPackets != txPackets ||
		got.V6 != ProxyBandwidthFamilyTotals() {
		t.Fatalf("traffic totals %+v disagree with the separate aggregates", got)
	}
}

// TestProxyBandwidthFamilyCounterHoldsWhenProxyLeaves proves the monotonic
// series keeps a departing proxy's bytes while the live series drops them.
func TestProxyBandwidthFamilyCounterHoldsWhenProxyLeaves(t *testing.T) {
	resetProxyHealthForTest()

	bw := RegisterProxyBandwidth(11)
	bw.BillableRxV6.Store(20)
	bw.BillableTxV6.Store(10)
	bw.TotalRxV6.Store(30)
	bw.TotalTxV6.Store(40)
	before := ProxyBandwidthFamilyTotalsMonotonic()

	UnregisterProxy(11)
	wantFamily(t, ProxyBandwidthFamilyTotalsMonotonic(), before, "monotonic family totals after unregister")
	if live := ProxyBandwidthFamilyTotals(); live != (ProxyBandwidthFamily{}) {
		t.Fatalf("live family totals after unregister = %+v, want zero", live)
	}
}

func TestProxyBandwidthFamilyCounterHoldsAcrossReRegistration(t *testing.T) {
	resetProxyHealthForTest()

	first := RegisterProxyBandwidth(11)
	first.TotalRxV6.Store(30)
	UnregisterProxy(11)
	afterFirst := ProxyBandwidthFamilyTotalsMonotonic()

	second := RegisterProxyBandwidth(11)
	if second == first {
		t.Fatal("re-registration reused the retired bandwidth record")
	}
	second.TotalRxV6.Store(5)
	both := ProxyBandwidthFamilyTotalsMonotonic()
	if both.TotalRx != afterFirst.TotalRx+5 {
		t.Fatalf("aggregate before second removal = %d, want %d", both.TotalRx, afterFirst.TotalRx+5)
	}
	UnregisterProxy(11)
	wantFamily(t, ProxyBandwidthFamilyTotalsMonotonic(), both, "monotonic family totals after second unregister")
}

func TestProxyBandwidthFamilyCounterIgnoresRepeatedRetirement(t *testing.T) {
	resetProxyHealthForTest()

	bw := RegisterProxyBandwidth(12)
	t.Cleanup(func() { UnregisterProxy(12) })
	bw.BillableRxV6.Store(9)
	bw.TotalRxV6.Store(9)

	// Retire the way the removal path does, under the registry lock, and report
	// what one retirement added to the retired aggregate.
	retire := func() ProxyBandwidthFamily {
		proxyHealthMu.Lock()
		defer proxyHealthMu.Unlock()
		before := proxyRetiredV6
		retireProxyV6Locked(bw)
		return ProxyBandwidthFamily{
			BillableRx: proxyRetiredV6.BillableRx - before.BillableRx,
			BillableTx: proxyRetiredV6.BillableTx - before.BillableTx,
			TotalRx:    proxyRetiredV6.TotalRx - before.TotalRx,
			TotalTx:    proxyRetiredV6.TotalTx - before.TotalTx,
		}
	}

	// The first retirement credits the record's bytes. A retirement that did
	// nothing would leave them in the live sum, which the monotonic read also
	// counts, so the credit itself has to be asserted.
	if got, want := retire(), (ProxyBandwidthFamily{BillableRx: 9, TotalRx: 9}); got != want {
		t.Fatalf("first retirement carried %+v to the aggregate, want %+v", got, want)
	}
	once := ProxyBandwidthFamilyTotalsMonotonic()
	wantFamily(t, retire(), ProxyBandwidthFamily{}, "second retirement credit")
	wantFamily(t, ProxyBandwidthFamilyTotalsMonotonic(), once, "monotonic family totals after repeated retirement")
}

// A retirement reads the IPv6 counters under the traffic lock that guards a
// paired credit, so the credit is carried whole or left whole and never split
// between the base counter and its IPv6 half.
func TestRetireProxyV6WaitsForAPairedCredit(t *testing.T) {
	resetProxyHealthForTest()

	const index = 990312
	bw := RegisterProxyBandwidth(index)
	t.Cleanup(func() { UnregisterProxy(index) })

	// The pair parks after its base add, holding the record's traffic lock, the
	// way a credit sits before its IPv6 half lands.
	parked := make(chan struct{})
	finish := make(chan struct{})
	pairDone := make(chan struct{})
	go func() {
		defer close(pairDone)
		bw.WithTrafficUpdate(func() {
			bw.TotalRx.Add(9)
			close(parked)
			<-finish
			bw.TotalRxV6.Add(9)
		})
	}()
	<-parked

	retired := make(chan struct{})
	go func() {
		defer close(retired)
		proxyHealthMu.Lock()
		retireProxyV6Locked(bw)
		proxyHealthMu.Unlock()
	}()

	// A retirement that takes the traffic lock cannot finish while the pair is
	// parked. One that reads the counters directly finishes at once, carrying
	// the base without its IPv6 half and leaving the increment behind.
	early := false
	select {
	case <-retired:
		early = true
	case <-time.After(200 * time.Millisecond):
	}
	close(finish)
	<-pairDone
	<-retired

	proxyHealthMu.Lock()
	got := proxyRetiredV6
	proxyHealthMu.Unlock()
	if early {
		t.Fatalf("the retirement finished inside a paired credit and carried %+v to the aggregate", got)
	}
	if want := (ProxyBandwidthFamily{TotalRx: 9}); got != want {
		t.Fatalf("retired family totals = %+v, want %+v", got, want)
	}
}

// TestBillableRxTxIPv6Split proves the billable accounting paths credit the IPv6
// counters only for IPv6 packets and never swap rx with tx.
func TestBillableRxTxIPv6Split(t *testing.T) {
	bw := &ProxyBandwidth{}
	p := &RemoteUserNatProvider{bw: bw}

	packet4 := []byte{0x45, 0, 0, 0}
	packet6 := []byte{0x60, 0, 0, 0}

	// IPv4 packet: base counters only, no IPv6 add.
	p.countBillableRx(&IpPath{Version: 4}, packet4)
	p.countBillableTx(packet4)
	if bw.BillableRx.Load() != 4 || bw.BillableTx.Load() != 4 ||
		bw.BillableRxV6.Load() != 0 || bw.BillableTxV6.Load() != 0 {
		t.Fatalf("ipv4: rx=%d tx=%d rxV6=%d txV6=%d, want 4/4/0/0",
			bw.BillableRx.Load(), bw.BillableTx.Load(), bw.BillableRxV6.Load(), bw.BillableTxV6.Load())
	}

	// IPv6 packet: base and IPv6 counters both move.
	p.countBillableRx(&IpPath{Version: 6}, packet6)
	p.countBillableTx(packet6)
	if bw.BillableRx.Load() != 8 || bw.BillableTx.Load() != 8 ||
		bw.BillableRxV6.Load() != 4 || bw.BillableTxV6.Load() != 4 {
		t.Fatalf("ipv6: rx=%d tx=%d rxV6=%d txV6=%d, want 8/8/4/4",
			bw.BillableRx.Load(), bw.BillableTx.Load(), bw.BillableRxV6.Load(), bw.BillableTxV6.Load())
	}

	// Mixed stream: v4 and v6 packets interleave, rx and tx not swapped.
	p.countBillableRx(&IpPath{Version: 6}, packet6)
	p.countBillableRx(&IpPath{Version: 4}, packet4)
	p.countBillableTx(packet4)
	p.countBillableTx(packet6)
	if bw.BillableRx.Load() != 16 || bw.BillableRxV6.Load() != 8 {
		t.Fatalf("mixed rx: base=%d v6=%d, want 16/8", bw.BillableRx.Load(), bw.BillableRxV6.Load())
	}
	if bw.BillableTx.Load() != 16 || bw.BillableTxV6.Load() != 8 {
		t.Fatalf("mixed tx: base=%d v6=%d, want 16/8", bw.BillableTx.Load(), bw.BillableTxV6.Load())
	}

	// A nil path falls back to the header nibble.
	p.countBillableRx(nil, packet6)
	if bw.BillableRx.Load() != 20 || bw.BillableRxV6.Load() != 12 {
		t.Fatalf("header fallback: base=%d v6=%d, want 20/12", bw.BillableRx.Load(), bw.BillableRxV6.Load())
	}

	// A nil bw record is a no-op, as the base counters have always been.
	nilBw := &RemoteUserNatProvider{}
	nilBw.countBillableRx(&IpPath{Version: 6}, packet6)
	nilBw.countBillableTx(packet6)
}

// TestProxyBandwidthSnapshotCopiesFamily proves the persistence clone copies the
// IPv6 counters with the rest of the record.
func TestProxyBandwidthSnapshotCopiesFamily(t *testing.T) {
	bw := &ProxyBandwidth{}
	bw.TotalRxV6.Store(11)
	bw.TotalTxV6.Store(22)
	bw.BillableRxV6.Store(33)
	bw.BillableTxV6.Store(44)

	out := proxyBandwidthSnapshot(bw)
	if out.TotalRxV6.Load() != 11 || out.TotalTxV6.Load() != 22 ||
		out.BillableRxV6.Load() != 33 || out.BillableTxV6.Load() != 44 {
		t.Fatalf("snapshot lost the IPv6 counters: %+v", out)
	}
}

// TestSeedProxyBandwidthLeavesV6AtZero proves the seeded record starts its IPv6
// counters at zero: the persisted base totals are lifetime figures that predate
// the IPv6 split, so they read as IPv4 until new IPv6 traffic arrives. The IPv6
// counters are never persisted.
func TestSeedProxyBandwidthLeavesV6AtZero(t *testing.T) {
	resetProxyHealthForTest()

	key := "proxy[0] (10.0.0.1:1080)"
	metricsProxyBase[key] = metricsProxyCounters{
		TotalRx: 1000, TotalTx: 2000, BillableRx: 300, BillableTx: 400,
	}

	bw := &ProxyBandwidth{}
	seedProxyBandwidthLocked(key, bw)
	if bw.TotalRx.Load() != 1000 || bw.TotalTx.Load() != 2000 ||
		bw.BillableRx.Load() != 300 || bw.BillableTx.Load() != 400 {
		t.Fatalf("seeded base counters wrong: %+v", bw)
	}
	if bw.TotalRxV6.Load() != 0 || bw.TotalTxV6.Load() != 0 ||
		bw.BillableRxV6.Load() != 0 || bw.BillableTxV6.Load() != 0 {
		t.Fatal("the seed must not write the IPv6 counters: they are not persisted")
	}
}
