package connect

import "sync/atomic"

// ProxyVitals contains process-local counters. State gauges classify registry
// entries by their explicit transition state; connecting does not age out.
// Traffic totals include late writes and survive removal for this process.
type ProxyVitals struct {
	Up, Connecting, Parked, Down                       int64
	MovedRx, MovedTx, BillableRx, BillableTx           uint64
	AuthFailures, Timeouts, Rejections, TransportDrops uint64
}

var proxyVitalsStates [4]atomic.Int64
var proxyVitalsTraffic [4]atomic.Uint64
var proxyVitalsErrors [4]atomic.Uint64

func proxyVitalsClass(h *proxyHealth) int {
	if h.currentlyUp {
		return 0
	}
	if h.parked {
		return 2
	}
	if h.connecting {
		return 1
	}
	return 3
}

// Called while proxyHealthMu is held, including on add/remove.
func proxyVitalsTransition(before, after *proxyHealth) {
	if before != nil {
		proxyVitalsStates[proxyVitalsClass(before)].Add(-1)
	}
	if after != nil {
		proxyVitalsStates[proxyVitalsClass(after)].Add(1)
	}
}
func ReadProxyVitals() ProxyVitals {
	return ProxyVitals{Up: proxyVitalsStates[0].Load(), Connecting: proxyVitalsStates[1].Load(), Parked: proxyVitalsStates[2].Load(), Down: proxyVitalsStates[3].Load(), MovedRx: proxyVitalsTraffic[0].Load(), MovedTx: proxyVitalsTraffic[1].Load(), BillableRx: proxyVitalsTraffic[2].Load(), BillableTx: proxyVitalsTraffic[3].Load(), AuthFailures: proxyVitalsErrors[0].Load(), Timeouts: proxyVitalsErrors[1].Load(), Rejections: proxyVitalsErrors[2].Load(), TransportDrops: proxyVitalsErrors[3].Load()}
}
func (bw *ProxyBandwidth) creditVitals(base *atomic.Uint64, n uint64) {
	switch base {
	case &bw.TotalRx:
		proxyVitalsTraffic[0].Add(n)
	case &bw.TotalTx:
		proxyVitalsTraffic[1].Add(n)
	case &bw.BillableRx:
		proxyVitalsTraffic[2].Add(n)
	case &bw.BillableTx:
		proxyVitalsTraffic[3].Add(n)
	}
}
