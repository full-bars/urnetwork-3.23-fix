package extender

import (
	"context"
	"net"
	"net/netip"

	"github.com/urnetwork/connect"
)

// Per-carrier relay counters. Every relayed byte and connection is counted on
// one carrier and in one family: ipv4, ipv6, or unknown.

// relayFamily is the family a relayed connection counts in: "v4", "v6", or ""
// when it is not known. The webrtc carrier takes its peer address from the
// selected ICE pair and reports a placeholder when the pair cannot be read, so
// that case is left unknown.
func relayFamily(ctx context.Context, clientAddress string) string {
	if extenderContextCarrier(ctx) == connect.ExtenderCarrierWebRtc {
		host := clientAddress
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		if _, err := netip.ParseAddr(host); err != nil {
			return ""
		}
	}
	return clientAddressFamily(clientAddress)
}

// relayCarrierIndex is the counter slot of a relayed connection's carrier. A
// connection with no carrier name is a tcp 443 one.
func relayCarrierIndex(ctx context.Context) (int, bool) {
	carrier := extenderContextCarrier(ctx)
	if carrier == "" {
		carrier = ExtenderCarrierTcp443
	}
	return extenderCarrierPortIndex(carrier)
}

// noteRelayedIngress counts n bytes read from a client.
func (self *ExtenderServer) noteRelayedIngress(ctx context.Context, family string, n int) {
	cIdx, ok := relayCarrierIndex(ctx)
	if !ok {
		return
	}
	self.ingressByteCountByCarrier[cIdx].Add(uint64(n))
	self.ingressReadCountByCarrier[cIdx].Add(1)
	switch family {
	case "v4":
		self.ingressByteCountByCarrierV4[cIdx].Add(uint64(n))
	case "v6":
		self.ingressByteCountByCarrierV6[cIdx].Add(uint64(n))
	default:
		self.ingressByteCountByCarrierUnknown[cIdx].Add(uint64(n))
	}
}

// noteRelayedEgress counts n bytes read from a destination for a client.
func (self *ExtenderServer) noteRelayedEgress(ctx context.Context, family string, n int) {
	cIdx, ok := relayCarrierIndex(ctx)
	if !ok {
		return
	}
	self.egressByteCountByCarrier[cIdx].Add(uint64(n))
	self.egressReadCountByCarrier[cIdx].Add(1)
	switch family {
	case "v4":
		self.egressByteCountByCarrierV4[cIdx].Add(uint64(n))
	case "v6":
		self.egressByteCountByCarrierV6[cIdx].Add(uint64(n))
	default:
		self.egressByteCountByCarrierUnknown[cIdx].Add(uint64(n))
	}
}

// noteRelayedConnOpen marks one relayed connection as open on its carrier and family.
func (self *ExtenderServer) noteRelayedConnOpen(ctx context.Context, family string) {
	cIdx, ok := relayCarrierIndex(ctx)
	if !ok {
		return
	}
	self.liveConnsByCarrier[cIdx].Add(1)
	self.connsTotalByCarrier[cIdx].Add(1)
	switch family {
	case "v4":
		self.liveConnsByCarrierV4[cIdx].Add(1)
		self.connsTotalByCarrierV4[cIdx].Add(1)
	case "v6":
		self.liveConnsByCarrierV6[cIdx].Add(1)
		self.connsTotalByCarrierV6[cIdx].Add(1)
	default:
		self.liveConnsByCarrierUnknown[cIdx].Add(1)
		self.connsTotalByCarrierUnknown[cIdx].Add(1)
	}
}

// noteRelayedConnClose marks one relayed connection as closed on its carrier and family.
func (self *ExtenderServer) noteRelayedConnClose(ctx context.Context, family string) {
	cIdx, ok := relayCarrierIndex(ctx)
	if !ok {
		return
	}
	self.liveConnsByCarrier[cIdx].Add(-1)
	switch family {
	case "v4":
		self.liveConnsByCarrierV4[cIdx].Add(-1)
	case "v6":
		self.liveConnsByCarrierV6[cIdx].Add(-1)
	default:
		self.liveConnsByCarrierUnknown[cIdx].Add(-1)
	}
}
