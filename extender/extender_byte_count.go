package extender

import (
	"context"
	"net"
	"net/http"
	"sync"
	"sync/atomic"

	"golang.org/x/net/ipv4"

	"github.com/urnetwork/connect"
)

// Every byte the extender moves, by service (beside the relay counters of
// extender_carrier_count.go, which count relayed payload only and are not
// changed by anything here).
//
// Bytes are counted as they pass a socket or a stream, never at close:
//
//   - tcp-443 is counted on the accepted socket, under the outer tls. The bytes
//     count as "other" until the request names its service, and as that service
//     from then on.
//   - the udp carriers share one socket between many connections. The socket
//     gives the exact total and each stream gives the payload of its service.
//     What is left is "other": quic handshakes, acknowledgements, framing and
//     refused packets.
//   - webrtc is counted on the data channel stream. The ice, dtls and sctp
//     bytes under it belong to the webrtc stack and are not visible here.
//   - outbound is every connection the extender opens itself: to a forward
//     destination, a proxied or spliced site, a resolver or a gossip peer.
//
// Ingress is what this host received and egress what it sent, on both the
// carriers and outbound, so the sum can be set beside an interface counter.

const (
	extenderByteForward = iota
	extenderByteGossip
	extenderByteFeed
	extenderByteProbe
	extenderByteProxy
	extenderByteSplice
	extenderByteNLayer
	extenderByteDns
	extenderByteOther
	extenderByteServiceCount
)

// The service names of the byte counts. ExtenderByteServiceForward is the
// traffic relayed for clients. ExtenderByteServiceOther is what belongs to no
// service: handshakes, transport overhead and connections that never made a
// valid request.
const (
	ExtenderByteServiceForward = "forward"
	ExtenderByteServiceGossip  = "gossip"
	ExtenderByteServiceFeed    = "feed"
	ExtenderByteServiceProbe   = "probe"
	ExtenderByteServiceProxy   = "proxy"
	ExtenderByteServiceSplice  = "splice"
	ExtenderByteServiceNLayer  = "nlayer"
	ExtenderByteServiceDns     = "dns"
	ExtenderByteServiceOther   = "other"
)

var extenderByteServiceNames = [extenderByteServiceCount]string{
	extenderByteForward: ExtenderByteServiceForward,
	extenderByteGossip:  ExtenderByteServiceGossip,
	extenderByteFeed:    ExtenderByteServiceFeed,
	extenderByteProbe:   ExtenderByteServiceProbe,
	extenderByteProxy:   ExtenderByteServiceProxy,
	extenderByteSplice:  ExtenderByteServiceSplice,
	extenderByteNLayer:  ExtenderByteServiceNLayer,
	extenderByteDns:     ExtenderByteServiceDns,
	extenderByteOther:   ExtenderByteServiceOther,
}

// ExtenderByteOutbound stands in the carrier's place for the connections the
// extender opened itself.
const ExtenderByteOutbound = "outbound"

// ExtenderByteServices returns the service names in report order.
func ExtenderByteServices() []string {
	return append([]string(nil), extenderByteServiceNames[:]...)
}

// ExtenderByteCarriers returns the carriers of the byte counts in report order:
// the counted carriers, then outbound.
func ExtenderByteCarriers() []string {
	return append(ExtenderCarrierPorts(), ExtenderByteOutbound)
}

// ExtenderByteKey names one byte count.
type ExtenderByteKey struct {
	Service string
	Carrier string
}

// ExtenderByteCount is the bytes this host received and sent.
type ExtenderByteCount struct {
	IngressBytes uint64
	EgressBytes  uint64
}

func (self ExtenderByteCount) Add(other ExtenderByteCount) ExtenderByteCount {
	return ExtenderByteCount{
		IngressBytes: self.IngressBytes + other.IngressBytes,
		EgressBytes:  self.EgressBytes + other.EgressBytes,
	}
}

// ExtenderByteCounter is one pair of live counts. The zero value is ready, and
// it is safe for concurrent use.
type ExtenderByteCounter struct {
	ingress atomic.Uint64
	egress  atomic.Uint64
}

func (self *ExtenderByteCounter) add(ingress int, egress int) {
	if 0 < ingress {
		self.ingress.Add(uint64(ingress))
	}
	if 0 < egress {
		self.egress.Add(uint64(egress))
	}
}

// Count returns the bytes counted so far.
func (self *ExtenderByteCounter) Count() ExtenderByteCount {
	return ExtenderByteCount{IngressBytes: self.ingress.Load(), EgressBytes: self.egress.Load()}
}

// WrapConn returns conn with its reads and writes counted here. Nil stays nil.
func (self *ExtenderByteCounter) WrapConn(conn net.Conn) net.Conn {
	if conn == nil {
		return nil
	}
	return newExtenderCountedConn(conn, self)
}

// extenderByteCounts is every byte count of one server.
type extenderByteCounts struct {
	// what is known to belong to a service, by carrier
	carriers [extenderCarrierPortCount][extenderByteServiceCount]ExtenderByteCounter
	// the datagrams of the udp carriers' sockets, all services together
	sockets [extenderCarrierPortCount]ExtenderByteCounter
	// the connections the extender opened itself
	outbound [extenderByteServiceCount]ExtenderByteCounter

	// The largest unattributed rest reported for each udp carrier. A stream
	// write is counted before its packets leave, so the rest can shrink for a
	// moment, and a counter must not go down.
	restLock sync.Mutex
	rest     [extenderCarrierPortCount]ExtenderByteCount
}

// socketRest is what a udp carrier's socket moved beyond what its services did.
func (self *extenderByteCounts) socketRest(carrierIndex int) ExtenderByteCount {
	self.restLock.Lock()
	defer self.restLock.Unlock()
	var known ExtenderByteCount
	for service := range self.carriers[carrierIndex] {
		known = known.Add(self.carriers[carrierIndex][service].Count())
	}
	socket := self.sockets[carrierIndex].Count()
	rest := &self.rest[carrierIndex]
	if known.IngressBytes < socket.IngressBytes {
		rest.IngressBytes = max(rest.IngressBytes, socket.IngressBytes-known.IngressBytes)
	}
	if known.EgressBytes < socket.EgressBytes {
		rest.EgressBytes = max(rest.EgressBytes, socket.EgressBytes-known.EgressBytes)
	}
	return *rest
}

// ServiceByteCounts returns every byte this extender moved, by service and
// carrier, cumulative for the life of the server. Counts that are zero are left
// out. Each byte is in one count, so their sum is the extender's total.
func (self *ExtenderServer) ServiceByteCounts() map[ExtenderByteKey]ExtenderByteCount {
	counts := map[ExtenderByteKey]ExtenderByteCount{}
	add := func(service int, carrier string, count ExtenderByteCount) {
		if count == (ExtenderByteCount{}) {
			return
		}
		key := ExtenderByteKey{Service: extenderByteServiceNames[service], Carrier: carrier}
		counts[key] = counts[key].Add(count)
	}
	for carrierIndex, carrier := range extenderCarrierPortNames {
		for service := range extenderByteServiceNames {
			add(service, carrier, self.byteCounts.carriers[carrierIndex][service].Count())
		}
		add(extenderByteOther, carrier, self.byteCounts.socketRest(carrierIndex))
	}
	for service := range extenderByteServiceNames {
		add(service, ExtenderByteOutbound, self.byteCounts.outbound[service].Count())
	}
	return counts
}

// The byte count service of a decoded header. A forward or a probe of an NLayer
// extender goes to another extender rather than being served here.
func (self *ExtenderServer) byteService(service uint32) int {
	switch service {
	case connect.ExtenderServiceForward:
		if 0 < len(self.nlayerHops) {
			return extenderByteNLayer
		}
		return extenderByteForward
	case connect.ExtenderServiceGossip:
		return extenderByteGossip
	case connect.ExtenderServiceFeed:
		return extenderByteFeed
	case connect.ExtenderServiceProbe:
		if 0 < len(self.nlayerHops) {
			return extenderByteNLayer
		}
		return extenderByteProbe
	}
	return extenderByteOther
}

// extenderCountedConn counts what a connection moves on a counter that can be
// changed while it is in use.
type extenderCountedConn struct {
	net.Conn
	counter atomic.Pointer[ExtenderByteCounter]
}

func newExtenderCountedConn(conn net.Conn, counter *ExtenderByteCounter) *extenderCountedConn {
	counted := &extenderCountedConn{Conn: conn}
	counted.counter.Store(counter)
	return counted
}

func (self *extenderCountedConn) Read(b []byte) (int, error) {
	n, err := self.Conn.Read(b)
	self.counter.Load().add(n, 0)
	return n, err
}

func (self *extenderCountedConn) Write(b []byte) (int, error) {
	n, err := self.Conn.Write(b)
	self.counter.Load().add(0, n)
	return n, err
}

// The counted client connection of a request, whose service is named once it is
// known.
type extenderClientBytes struct {
	conn     *extenderCountedConn
	counters *[extenderByteServiceCount]ExtenderByteCounter
}

func (self *extenderClientBytes) setService(service int) {
	if self != nil {
		self.conn.counter.Store(&self.counters[service])
	}
}

type extenderClientBytesContextKey struct{}

func withExtenderClientBytes(ctx context.Context, clientBytes *extenderClientBytes) context.Context {
	if clientBytes == nil {
		return ctx
	}
	return context.WithValue(ctx, extenderClientBytesContextKey{}, clientBytes)
}

// Nil on a udp carrier, whose connection is a stream of a shared socket.
func extenderContextClientBytes(ctx context.Context) *extenderClientBytes {
	clientBytes, _ := ctx.Value(extenderClientBytesContextKey{}).(*extenderClientBytes)
	return clientBytes
}

// Counts an accepted client connection, as other until its service is known.
func (self *ExtenderServer) countClientConn(ctx context.Context, conn net.Conn) (context.Context, net.Conn) {
	carrierIndex, ok := relayCarrierIndex(ctx)
	if !ok {
		return ctx, conn
	}
	counters := &self.byteCounts.carriers[carrierIndex]
	counted := newExtenderCountedConn(conn, &counters[extenderByteOther])
	return withExtenderClientBytes(ctx, &extenderClientBytes{conn: counted, counters: counters}), counted
}

// The counter of one service on the udp carrier a request arrived on, or nil
// when the request's connection is counted at its socket.
func (self *ExtenderServer) streamCounter(req *http.Request, service int) *ExtenderByteCounter {
	if req.ProtoMajor != 3 || extenderContextClientBytes(req.Context()) != nil {
		return nil
	}
	carrierIndex, ok := extenderCarrierPortIndex(extenderRequestCarrier(req))
	if !ok {
		return nil
	}
	return &self.byteCounts.carriers[carrierIndex][service]
}

// Adds payload that did not go through a counted stream, on the udp carriers.
func (self *ExtenderServer) countStreamBytes(req *http.Request, service int, ingress int, egress int) {
	if counter := self.streamCounter(req, service); counter != nil {
		counter.add(ingress, egress)
	}
}

// Counts a taken-over stream of a udp carrier.
func (self *ExtenderServer) countStreamConn(req *http.Request, service int, conn net.Conn) net.Conn {
	if counter := self.streamCounter(req, service); counter != nil {
		return counter.WrapConn(conn)
	}
	return conn
}

// Counts a connection the extender opened for a service.
func (self *ExtenderServer) countOutboundConn(service int, conn net.Conn) net.Conn {
	return self.byteCounts.outbound[service].WrapConn(conn)
}

// The resolver settings with their connections counted for a service. The given
// settings are not changed.
func (self *ExtenderServer) countOutboundDoh(service int, dohSettings *connect.DohSettings) *connect.DohSettings {
	copied := *dohSettings
	wrap := copied.ConnWrapper
	copied.ConnWrapper = func(conn net.Conn) net.Conn {
		if wrap != nil {
			conn = wrap(conn)
		}
		return self.countOutboundConn(service, conn)
	}
	return &copied
}

// Counts every datagram of a udp carrier's socket.
func (self *ExtenderServer) countSocket(carrierIndex int, packetConn net.PacketConn) net.PacketConn {
	counter := &self.byteCounts.sockets[carrierIndex]
	if udpConn, ok := packetConn.(*net.UDPConn); ok {
		return &extenderCountedUdpConn{UDPConn: udpConn, batch: ipv4.NewPacketConn(udpConn), counter: counter}
	}
	return &extenderCountedPacketConn{PacketConn: packetConn, counter: counter}
}

// extenderCountedUdpConn keeps what quic-go needs of a *net.UDPConn for its fast
// path (quic.OOBCapablePacketConn). quic-go reads through ReadBatch when the
// connection has it and through the file descriptor otherwise, so without
// ReadBatch here nothing received would be counted.
type extenderCountedUdpConn struct {
	*net.UDPConn
	batch   *ipv4.PacketConn
	counter *ExtenderByteCounter
}

func (self *extenderCountedUdpConn) ReadFrom(b []byte) (int, net.Addr, error) {
	n, addr, err := self.UDPConn.ReadFrom(b)
	self.counter.add(n, 0)
	return n, addr, err
}

func (self *extenderCountedUdpConn) ReadMsgUDP(b []byte, oob []byte) (int, int, int, *net.UDPAddr, error) {
	n, oobn, flags, addr, err := self.UDPConn.ReadMsgUDP(b, oob)
	self.counter.add(n, 0)
	return n, oobn, flags, addr, err
}

func (self *extenderCountedUdpConn) ReadBatch(messages []ipv4.Message, flags int) (int, error) {
	n, err := self.batch.ReadBatch(messages, flags)
	byteCount := 0
	for i := 0; i < n; i++ {
		byteCount += messages[i].N
	}
	self.counter.add(byteCount, 0)
	return n, err
}

func (self *extenderCountedUdpConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	n, err := self.UDPConn.WriteTo(b, addr)
	self.counter.add(0, n)
	return n, err
}

func (self *extenderCountedUdpConn) WriteMsgUDP(b []byte, oob []byte, addr *net.UDPAddr) (int, int, error) {
	n, oobn, err := self.UDPConn.WriteMsgUDP(b, oob, addr)
	self.counter.add(0, n)
	return n, oobn, err
}

// extenderCountedPacketConn counts a packet conn that is not a plain udp socket.
type extenderCountedPacketConn struct {
	net.PacketConn
	counter *ExtenderByteCounter
}

func (self *extenderCountedPacketConn) ReadFrom(b []byte) (int, net.Addr, error) {
	n, addr, err := self.PacketConn.ReadFrom(b)
	self.counter.add(n, 0)
	return n, addr, err
}

func (self *extenderCountedPacketConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	n, err := self.PacketConn.WriteTo(b, addr)
	self.counter.add(0, n)
	return n, err
}

func (self *extenderCountedPacketConn) SetReadBuffer(byteCount int) error {
	if conn, ok := self.PacketConn.(interface{ SetReadBuffer(int) error }); ok {
		return conn.SetReadBuffer(byteCount)
	}
	return nil
}

func (self *extenderCountedPacketConn) SetWriteBuffer(byteCount int) error {
	if conn, ok := self.PacketConn.(interface{ SetWriteBuffer(int) error }); ok {
		return conn.SetWriteBuffer(byteCount)
	}
	return nil
}
