package connect

import "testing"

func TestProxyVitalsTransitionsAndTraffic(t *testing.T) {
	ResetProxyHealthForTesting()
	t.Cleanup(ResetProxyHealthForTesting)
	before := ReadProxyVitals()
	RegisterProxy(71, "proxy.example:1", "proxy.example:1")
	if got := ReadProxyVitals(); got.Connecting != 1 || got.Up != 0 {
		t.Fatalf("register: %+v", got)
	}
	markProxyParked(71, true)
	if got := ReadProxyVitals(); got.Parked != 1 || got.Connecting != 0 {
		t.Fatalf("park: %+v", got)
	}
	markProxyUp(71)
	if got := ReadProxyVitals(); got.Up != 1 || got.Parked != 0 {
		t.Fatalf("up: %+v", got)
	}
	bw := RegisterProxyBandwidth(71)
	bw.addTraffic(&bw.TotalRx, &bw.TotalRxV6, 9, false)
	bw.addTraffic(&bw.BillableTx, &bw.BillableTxV6, 11, true)
	RecordProxyTransportDrop(71, nil)
	UnregisterProxy(71)
	bw.addTraffic(&bw.TotalRx, &bw.TotalRxV6, 3, false)
	got := ReadProxyVitals()
	if got.Up != 0 || got.MovedRx-before.MovedRx != 12 || got.BillableTx-before.BillableTx != 11 || got.TransportDrops-before.TransportDrops != 1 {
		t.Fatalf("retirement: %+v before %+v", got, before)
	}
}
