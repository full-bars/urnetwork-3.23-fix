package connect

import "testing"

func TestDisplaySessionExcludesSeedsAndKeepsRetiredBytes(t *testing.T) {
	ResetProxyHealthForTesting()
	t.Cleanup(ResetProxyHealthForTesting)
	RegisterProxy(1, "a", "a")
	bw := RegisterProxyBandwidth(1)
	bw.inheritedBillableRx = 400
	bw.inheritedMovedRx = 1600
	bw.BillableRx.Store(403)
	bw.TotalRx.Store(1607)
	bw.TotalRxV6.Store(2)
	if got := ProxyBandwidthTrafficTotals(); got.BillableRx != 3 || got.TotalRx != 7 || got.V6.TotalRx != 2 {
		t.Fatal(got)
	}
	RegisterProxy(0, "direct", "direct")
	d := RegisterProxyBandwidth(0)
	d.TotalTx.Store(11)
	for _, step := range []func(){func() {}, func() { RegisterProxy(1, "b", "b") }, func() { UnregisterProxy(1) }, func() { UnregisterProxy(0) }} {
		step()
		if got := ProxyBandwidthTrafficTotals(); got.TotalRx != 7 || got.TotalTx != 11 || got.V6.TotalRx != 2 || got.BillableRx != 3 {
			t.Fatal(got)
		}
		all, direct := ProxySessionUsage()
		if all != (ProxyUsageCounters{TotalRx: 7, TotalTx: 11, BillableRx: 3}) || direct != (ProxyUsageCounters{TotalTx: 11}) {
			t.Fatalf("%+v %+v", all, direct)
		}
	}
}
