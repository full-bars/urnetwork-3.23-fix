package connect

// A local user nat's flow counters: how many flows it holds, the most it has
// held at once, and what it dropped or evicted for want of room. They are
// fixed-size atomics shared by every dispatch shard and address family, so
// reading them never takes a flow table's lock and they retain no flow
// details. A flow is counted while it is in its buffer's flow index: from the
// moment it is indexed until it is removed from the index (idle reap,
// teardown, eviction, a source's retirement). Reads are concurrent-safe, not
// an atomic multi-field view.

import (
	"sync/atomic"
)

// A snapshot of a local user nat's flows (LocalUserNat.FlowStats). Counts of
// flows are the current number in the nat's flow indexes; peaks are the most
// held at once since the nat was created; drops and evictions are cumulative.
type LocalUserNatFlowStats struct {
	// flows held now, by protocol and in all
	UdpFlowCount  int64
	TcpFlowCount  int64
	IcmpFlowCount int64
	FlowCount     int64
	// the most flows held at once, by protocol and in all. The all-protocol
	// peak is its own high-water mark, not the sum of the per-protocol peaks.
	UdpPeakFlowCount  int64
	TcpPeakFlowCount  int64
	IcmpPeakFlowCount int64
	PeakFlowCount     int64
	// egress packets dropped because their open flow's send queue was full:
	// the dispatch shard hands a packet to its flow without waiting, so a flow
	// whose upstream stopped reading never holds up other flows' packets. A
	// TCP source resends what was dropped; a UDP datagram or echo is lost, as
	// at any full queue.
	FlowQueueFullDropCount uint64
	// open flows closed to make room for a new one under a flow cap
	// (GlobalLimit or UserLimit)
	UdpFlowLimitEvictionCount  uint64
	TcpFlowLimitEvictionCount  uint64
	IcmpFlowLimitEvictionCount uint64
}

// Shared across the owning nat's dispatch shards and address families.
type natFlowCounters struct {
	flowCount              atomic.Int64
	peakFlowCount          atomic.Int64
	flowQueueFullDropCount atomic.Uint64

	udp  natProtocolFlowCounters
	tcp  natProtocolFlowCounters
	icmp natProtocolFlowCounters
}

// One protocol's counters. A buffer holds a pointer to its protocol's; a nil
// pointer (a buffer outside a nat) counts nothing.
type natProtocolFlowCounters struct {
	// the nat's all-protocol counters, set when the nat is built
	all *natFlowCounters

	flowCount              atomic.Int64
	peakFlowCount          atomic.Int64
	flowLimitEvictionCount atomic.Uint64
}

// Links each protocol's counters to the all-protocol ones. Called once, before
// the counters are shared.
func (self *natFlowCounters) init() {
	self.udp.all = self
	self.tcp.all = self
	self.icmp.all = self
}

// Raises peak to count when count is higher.
func storeNatFlowPeak(peak *atomic.Int64, count int64) {
	for {
		current := peak.Load()
		if count <= current || peak.CompareAndSwap(current, count) {
			return
		}
	}
}

// A flow entered its buffer's flow index.
func (self *natProtocolFlowCounters) indexed() {
	if self == nil {
		return
	}
	storeNatFlowPeak(&self.peakFlowCount, self.flowCount.Add(1))
	storeNatFlowPeak(&self.all.peakFlowCount, self.all.flowCount.Add(1))
}

// A flow left its buffer's flow index.
func (self *natProtocolFlowCounters) unindexed() {
	if self == nil {
		return
	}
	self.flowCount.Add(-1)
	self.all.flowCount.Add(-1)
}

// A flow cap closed an open flow to make room.
func (self *natProtocolFlowCounters) flowLimitEvicted() {
	if self == nil {
		return
	}
	self.flowLimitEvictionCount.Add(1)
}

// An egress packet was dropped because its open flow's send queue was full.
func (self *natProtocolFlowCounters) flowQueueFullDropped() {
	if self == nil {
		return
	}
	self.all.flowQueueFullDropCount.Add(1)
}

// This nat's flows, peaks, drops and evictions. Safe for concurrent use;
// allocates nothing.
func (self *LocalUserNat) FlowStats() LocalUserNatFlowStats {
	c := &self.flowCounters
	return LocalUserNatFlowStats{
		UdpFlowCount:               c.udp.flowCount.Load(),
		TcpFlowCount:               c.tcp.flowCount.Load(),
		IcmpFlowCount:              c.icmp.flowCount.Load(),
		FlowCount:                  c.flowCount.Load(),
		UdpPeakFlowCount:           c.udp.peakFlowCount.Load(),
		TcpPeakFlowCount:           c.tcp.peakFlowCount.Load(),
		IcmpPeakFlowCount:          c.icmp.peakFlowCount.Load(),
		PeakFlowCount:              c.peakFlowCount.Load(),
		FlowQueueFullDropCount:     c.flowQueueFullDropCount.Load(),
		UdpFlowLimitEvictionCount:  c.udp.flowLimitEvictionCount.Load(),
		TcpFlowLimitEvictionCount:  c.tcp.flowLimitEvictionCount.Load(),
		IcmpFlowLimitEvictionCount: c.icmp.flowLimitEvictionCount.Load(),
	}
}
