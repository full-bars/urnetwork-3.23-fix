package connect

import "testing"

func TestProxyCountersCarryIpv6(t *testing.T) {
	a := metricsProxyCounters{TotalRx: 10, TotalRxV6: 4, BillableTxV6: 2}
	b := metricsProxyCounters{TotalRx: 7, TotalRxV6: 6, TotalTxV6: 1}
	if got := addProxyCounters(a, b); got.TotalRxV6 != 10 || got.TotalTxV6 != 1 || got.BillableTxV6 != 2 {
		t.Fatalf("add: %+v", got)
	}
	if got := subProxyCounters(a, b); got.TotalRxV6 != 0 || got.BillableTxV6 != 2 {
		t.Fatalf("sub: %+v", got)
	}
	if got := mergeProxyCounters2(a, b); got.TotalRxV6 != 6 || got.BillableTxV6 != 2 {
		t.Fatalf("max: %+v", got)
	}
}

func TestInheritedIpv6StaysOutOfProcessSeries(t *testing.T) {
	bw := &ProxyBandwidth{}
	bw.inheritV6(metricsProxyCounters{TotalRxV6: 100, BillableTxV6: 40})
	bw.TotalRxV6.Add(5)
	var local ProxyBandwidthFamily
	bw.addLocalV6(&local)
	if local != (ProxyBandwidthFamily{TotalRx: 5}) || bw.TotalRxV6.Load() != 105 || bw.BillableTxV6.Load() != 40 {
		t.Fatalf("local=%+v saved=%d", local, bw.TotalRxV6.Load())
	}
}
