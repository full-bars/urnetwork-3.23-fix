package connect

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	mathrand "math/rand"
	"net"
	"runtime"
	// "syscall"
	// "runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	// "google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/protocol"
)

var activeConnectionCount int64

func ActiveConnectionCount() int64 {
	return atomic.LoadInt64(&activeConnectionCount)
}

// implements user-space NAT (UNAT) and packet inspection
// The UNAT emulates a raw socket using user-space sockets.

// use 0 for deadlock testing
const DefaultIpBufferSize = 256

const DefaultMtu = 1440
const Ipv4HeaderSizeWithoutExtensions = 20
const Ipv6HeaderSize = 40
const UdpHeaderSize = 8
const TcpHeaderSizeWithoutExtensions = 20

const debugVerifyHeaders = false

type UDPPort uint16
type TCPPort uint16

type parsedUdp struct {
	sourceIp        net.IP
	destinationIp   net.IP
	ttl             uint8
	sourcePort      UDPPort
	destinationPort UDPPort
	payload         []byte
}

type parsedTcp struct {
	sourceIp          net.IP
	destinationIp     net.IP
	ttl               uint8
	sourcePort        TCPPort
	destinationPort   TCPPort
	fin               bool
	syn               bool
	rst               bool
	psh               bool
	ack               bool
	seq               uint32
	ackNumber         uint32
	windowSize        uint16
	options           []byte
	enableMss         bool
	mss               uint32
	enableWindowScale bool
	windowScale       uint32
	enableTimestamp   bool
	timestampValue    uint32
	timestampEcho     uint32
	payload           []byte
}

func (self *parsedTcp) flagsString() string {
	flags := []string{}
	if self.fin {
		flags = append(flags, "FIN")
	}
	if self.syn {
		flags = append(flags, "SYN")
	}
	if self.rst {
		flags = append(flags, "RST")
	}
	if self.psh {
		flags = append(flags, "PSH")
	}
	if self.ack {
		flags = append(flags, "ACK")
	}
	return strings.Join(flags, ", ")
}

func parseIpv4(ipPacket []byte) (ipProtocol ipProtocolNumber, sourceIp net.IP, destinationIp net.IP, transport []byte, ok bool) {
	if len(ipPacket) < Ipv4HeaderSizeWithoutExtensions {
		return
	}
	headerByteCount := int(ipPacket[0]&0xf) * 4
	totalByteCount := int(binary.BigEndian.Uint16(ipPacket[2:4]))
	if headerByteCount < Ipv4HeaderSizeWithoutExtensions || totalByteCount < headerByteCount || len(ipPacket) < totalByteCount {
		return
	}
	// fragments are not reassembled: a non-first fragment has no transport
	// header and a first fragment has a truncated payload, so either would
	// misparse payload bytes as transport fields. one 16 bit load covers mf
	// plus the whole offset field (0x3fff); df and the reserved bit pass.
	if binary.BigEndian.Uint16(ipPacket[6:8])&0x3fff != 0 {
		return
	}
	ipProtocol = ipProtocolNumber(ipPacket[9])
	sourceIp = net.IP(ipPacket[12:16])
	destinationIp = net.IP(ipPacket[16:20])
	transport = ipPacket[headerByteCount:totalByteCount]
	ok = true
	return
}

func parseIpv6(ipPacket []byte) (ipProtocol ipProtocolNumber, sourceIp net.IP, destinationIp net.IP, transport []byte, ok bool) {
	if len(ipPacket) < Ipv6HeaderSize {
		return
	}
	// the extension walker (upstream connect b31ec82df ip.go parseIpv6): a
	// hop-by-hop, routing, destination-options, authentication or atomic
	// fragment chain must reach the transport header; a non-atomic fragment
	// ends the walk and cannot be parsed until it is reassembled
	var transportOffset int
	var payloadEnd int
	if !isIpv6ExtensionHeader(ipPacket[6]) {
		// the common case, answered without the walk
		payloadEnd = Ipv6HeaderSize + int(binary.BigEndian.Uint16(ipPacket[4:6]))
		if len(ipPacket) < payloadEnd {
			return
		}
		ipProtocol = ipProtocolNumber(ipPacket[6])
		transportOffset = Ipv6HeaderSize
	} else {
		walk, walkOk := walkIpv6ExtensionHeaders(ipPacket)
		if !walkOk || walk.fragmented {
			return
		}
		ipProtocol = walk.nextHeader
		transportOffset = walk.transportOffset
		payloadEnd = walk.payloadEnd
	}
	sourceIp = net.IP(ipPacket[8:24])
	destinationIp = net.IP(ipPacket[24:40])
	transport = ipPacket[transportOffset:payloadEnd]
	ok = true
	return
}

func parseUdpPacket(sourceIp net.IP, destinationIp net.IP, transport []byte, udp *parsedUdp) bool {
	if len(transport) < UdpHeaderSize {
		return false
	}
	udpByteCount := int(binary.BigEndian.Uint16(transport[4:6]))
	if udpByteCount < UdpHeaderSize || len(transport) < udpByteCount {
		return false
	}
	udp.sourceIp = sourceIp
	udp.destinationIp = destinationIp
	udp.sourcePort = UDPPort(binary.BigEndian.Uint16(transport[0:2]))
	udp.destinationPort = UDPPort(binary.BigEndian.Uint16(transport[2:4]))
	udp.payload = transport[UdpHeaderSize:udpByteCount]
	return true
}

func parseTcpPacket(sourceIp net.IP, destinationIp net.IP, transport []byte, tcp *parsedTcp) bool {
	if len(transport) < TcpHeaderSizeWithoutExtensions {
		return false
	}
	headerByteCount := int(transport[12]>>4) * 4
	if headerByteCount < TcpHeaderSizeWithoutExtensions || len(transport) < headerByteCount {
		return false
	}
	flags := transport[13]
	tcp.sourceIp = sourceIp
	tcp.destinationIp = destinationIp
	tcp.sourcePort = TCPPort(binary.BigEndian.Uint16(transport[0:2]))
	tcp.destinationPort = TCPPort(binary.BigEndian.Uint16(transport[2:4]))
	tcp.seq = binary.BigEndian.Uint32(transport[4:8])
	tcp.ackNumber = binary.BigEndian.Uint32(transport[8:12])
	tcp.fin = (flags & 0x01) != 0
	tcp.syn = (flags & 0x02) != 0
	tcp.rst = (flags & 0x04) != 0
	tcp.psh = (flags & 0x08) != 0
	tcp.ack = (flags & 0x10) != 0
	tcp.windowSize = binary.BigEndian.Uint16(transport[14:16])
	tcp.options = transport[TcpHeaderSizeWithoutExtensions:headerByteCount]
	parseTcpOptions(tcp)
	tcp.payload = transport[headerByteCount:]
	return true
}

// Extracts the options needed by the synthetic provider endpoint. Unknown
// options remain opaque, and malformed tails stop parsing without turning an
// otherwise valid TCP segment into a malformed IP packet.
func parseTcpOptions(tcp *parsedTcp) {
	tcp.enableMss = false
	tcp.mss = 0
	tcp.enableWindowScale = false
	tcp.windowScale = 0
	tcp.enableTimestamp = false
	tcp.timestampValue = 0
	tcp.timestampEcho = 0
	for optionIndex := 0; optionIndex < len(tcp.options); {
		switch tcp.options[optionIndex] {
		case 0:
			return
		case 1:
			optionIndex += 1
		default:
			if len(tcp.options) < optionIndex+2 {
				return
			}
			optionByteCount := int(tcp.options[optionIndex+1])
			if optionByteCount < 2 || len(tcp.options) < optionIndex+optionByteCount {
				return
			}
			switch tcp.options[optionIndex] {
			case 2:
				if optionByteCount == 4 {
					mss := binary.BigEndian.Uint16(tcp.options[optionIndex+2 : optionIndex+4])
					// Clamp to RFC 879's 536 fallback floor: a tiny peer MSS
					// (e.g. 1) would otherwise force near-single-byte
					// segments for the life of the connection. Clamping
					// (not discarding) keeps honoring the peer's stated
					// limit when it is merely small.
					tcp.enableMss = true
					tcp.mss = uint32(max(mss, 536))
				}
			case 3:
				if optionByteCount == 3 {
					tcp.enableWindowScale = true
					tcp.windowScale = min(uint32(tcp.options[optionIndex+2]), 14)
				}
			case 8:
				if optionByteCount == 10 {
					tcp.enableTimestamp = true
					tcp.timestampValue = binary.BigEndian.Uint32(tcp.options[optionIndex+2 : optionIndex+6])
					tcp.timestampEcho = binary.BigEndian.Uint32(tcp.options[optionIndex+6 : optionIndex+10])
				}
			}
			optionIndex += optionByteCount
		}
	}
}

// ParseTcpWindowScaleOpts is gone. Use parseTcpOptions (the unified parser),
// which extracts MSS (kind 2), window scale (kind 3), and timestamps (kind 8)
// into parsedTcp fields.

const (
	tcpFlagFin = byte(0x01)
	tcpFlagSyn = byte(0x02)
	tcpFlagRst = byte(0x04)
	tcpFlagPsh = byte(0x08)
	tcpFlagAck = byte(0x10)
)

func checksumAdd(sum uint32, b []byte) uint32 {
	i := 0
	for ; i+1 < len(b); i += 2 {
		sum += uint32(binary.BigEndian.Uint16(b[i : i+2]))
	}
	if i < len(b) {
		sum += uint32(b[i]) << 8
	}
	return sum
}

func checksumFinish(sum uint32) uint16 {
	for 0xffff < sum {
		sum = (sum & 0xffff) + (sum >> 16)
	}
	return ^uint16(sum)
}

// Computes the transport checksum with the ipv4 or ipv6 pseudo header.
// The two pseudo headers sum identically for transport lengths that fit in 16
// bits. The segment is summed a word at a time into a wide accumulator, and
// the complement is taken only after the segment is added.
func transportChecksum(protocol ipProtocolNumber, packetSourceIp net.IP, packetDestinationIp net.IP, transport []byte) uint16 {
	sum := checksumAdd(0, packetSourceIp)
	sum = checksumAdd(sum, packetDestinationIp)
	sum += uint32(protocol)
	sum += uint32(len(transport))
	return ^checksumWords(transport, ^checksumFinish(sum))
}

// The one's complement sum of b added to initial, four bytes per step instead
// of two, returned without its complement. initial must be a folded sum.
//
// A 32 bit word is added whole because 2^16 is 1 modulo 0xffff, so the carry
// out of each word folds back the same way when the sum is folded at the end
// (RFC 1071 section 1.2.C). The accumulator is 64 bits and a transport is at
// most 65535 bytes, so it cannot overflow.
func checksumWords(b []byte, initial uint16) uint16 {
	sum := uint64(initial)
	for len(b) >= 8 {
		sum += uint64(binary.BigEndian.Uint32(b))
		sum += uint64(binary.BigEndian.Uint32(b[4:]))
		b = b[8:]
	}
	for len(b) >= 4 {
		sum += uint64(binary.BigEndian.Uint32(b))
		b = b[4:]
	}
	if len(b) >= 2 {
		sum += uint64(binary.BigEndian.Uint16(b))
		b = b[2:]
	}
	if len(b) == 1 {
		sum += uint64(b[0]) << 8
	}
	for 0xffff < sum {
		sum = (sum & 0xffff) + (sum >> 16)
	}
	return uint16(sum)
}

func writeIpv4Header(packet []byte, ipProtocol ipProtocolNumber, packetSourceIp net.IP, packetDestinationIp net.IP) {
	packet[0] = 0x45
	packet[1] = 0
	binary.BigEndian.PutUint16(packet[2:4], uint16(len(packet)))
	packet[4] = 0
	packet[5] = 0
	packet[6] = 0
	packet[7] = 0
	packet[8] = 64
	packet[9] = byte(ipProtocol)
	packet[10] = 0
	packet[11] = 0
	copy(packet[12:16], packetSourceIp)
	copy(packet[16:20], packetDestinationIp)
	binary.BigEndian.PutUint16(packet[10:12], checksumFinish(checksumAdd(0, packet[0:Ipv4HeaderSizeWithoutExtensions])))
}

func writeIpv6Header(packet []byte, ipProtocol ipProtocolNumber, packetSourceIp net.IP, packetDestinationIp net.IP) {
	packet[0] = 0x60
	packet[1] = 0
	packet[2] = 0
	packet[3] = 0
	binary.BigEndian.PutUint16(packet[4:6], uint16(len(packet)-Ipv6HeaderSize))
	packet[6] = byte(ipProtocol)
	packet[7] = 64
	copy(packet[8:24], packetSourceIp)
	copy(packet[24:40], packetDestinationIp)
}

// send from a raw socket
// note `ipProtocol` is not supplied. The implementation must do a packet inspection to determine protocol
// `provideMode` is the relationship between the source and this device
type SendPacketFunction func(provideMode protocol.ProvideMode, packet []byte, timeout time.Duration) bool

// receive into a raw socket
type ReceivePacketFunction func(source TransferPath, provideMode protocol.ProvideMode, ipPath *IpPath, packet []byte)

type UserNatClient interface {
	// `SendPacketFunction`
	SendPacket(source TransferPath, provideMode protocol.ProvideMode, packet []byte, timeout time.Duration) bool
	Close()
	Shuffle()

	SecurityPolicyStats(reset bool) SecurityPolicyStats

	// allow traffic that fails the security policy of the peers to stay local
	SetLocalSecurityBypass(localSecurityBypass bool)
}

func DefaultUdpBufferSettings() *UdpBufferSettings {
	return &UdpBufferSettings{
		ReadTimeout:         300 * time.Second,
		WriteTimeout:        15 * time.Second,
		IdleTimeout:         300 * time.Second,
		Mtu:                 DefaultMtu,
		ReadBufferByteCount: DefaultMtu,
		SequenceBufferSize:  DefaultIpBufferSize,
		UserLimit:           0,
		MaxWindowSize:       uint32(mib(4)),
		ConnectSettings:     *DefaultConnectSettings(),
	}
}

func DefaultTcpBufferSettings() *TcpBufferSettings {
	tcpBufferSettings := &TcpBufferSettings{
		EnableSyntheticSpeed: true,
		// ConnectTimeout:     60 * time.Second,
		ReadTimeout:        300 * time.Second,
		WriteTimeout:       15 * time.Second,
		AckCompressTimeout: time.Duration(0),
		IdleTimeout:        300 * time.Second,
		ScaleDownTimeout:   30 * time.Second,
		SequenceBufferSize: DefaultIpBufferSize,
		Mtu:                DefaultMtu,
		// avoid fragmentation
		ReadBufferByteCount: DefaultMtu - max(Ipv4HeaderSizeWithoutExtensions, Ipv6HeaderSize) - max(UdpHeaderSize, TcpHeaderSizeWithoutExtensions) - tcpTimestampOptionByteCount,
		MinWindowSize:       uint32(kib(4)),
		InitialWindowSize:   scaledPow2WindowSize(mib(1), kib(4), kib(128)),
		MaxWindowSize:       uint32(mib(4)),
		UserLimit:           0,
		ConnectSettings:     *DefaultConnectSettings(),
	}
	return tcpBufferSettings
}

func DefaultLocalUserNatSettings() *LocalUserNatSettings {
	settings := &LocalUserNatSettings{
		SequenceBufferSize: DefaultIpBufferSize,
		// BufferTimeout:      15 * time.Second,
		UdpBufferSettings:  DefaultUdpBufferSettings(),
		TcpBufferSettings:  DefaultTcpBufferSettings(),
		IcmpBufferSettings: DefaultIcmpBufferSettings(),
	}
	// fork: fixed icmp flow caps, not the memory-budget-derived ones upstream
	// computes. An echo flow is one per ping process and this table is additive
	// above the udp/tcp split, so a small fixed ceiling bounds sockets and
	// goroutines without touching the udp/tcp tables. The 60s idle reap and the
	// read/write timeouts come from DefaultIcmpBufferSettings.
	settings.IcmpBufferSettings.UserLimit = 64
	settings.IcmpBufferSettings.GlobalLimit = 128
	return settings
}

type LocalUserNatSettings struct {
	SequenceBufferSize int
	// BufferTimeout      time.Duration
	UdpBufferSettings *UdpBufferSettings
	TcpBufferSettings *TcpBufferSettings
	// nil resolves to DefaultIcmpBufferSettings, so caller-built settings that
	// predate icmp support keep working
	IcmpBufferSettings *IcmpBufferSettings

	// Log, when set, is used by the local user nat and its udp/tcp buffers
	// and sequences (propagated to the buffer settings `Log` fields that are
	// nil). nil resolves to `DefaultLogger()`.
	Log Logger
}

// forwards packets using user space sockets
// this assumes transfer between the packet source and this is lossless and in order,
// so the protocol stack implementations do not implement any retransmit logic
type LocalUserNat struct {
	// filled by an attaching provider (ip_security_nat_dial.go)
	providerDialPolicy *providerNatDialPolicy

	ctx       context.Context
	cancel    context.CancelFunc
	clientTag string
	log       Logger

	// Fixed-size local diagnostics, shared by all dispatch shards and families.
	egressRealism egressRealismCounters
	// flows held, peaks, drops and evictions (FlowStats), shared likewise
	flowCounters natFlowCounters

	sendShards []chan *SendPacket
	numShards  int

	// one tracker shared by every per-shard, per-family icmp buffer, so the
	// configured icmp flow caps are nat-wide (see icmpFlowTracker)
	icmpFlowTracker *icmpFlowTracker

	settings *LocalUserNatSettings

	bw *ProxyBandwidth

	// receive callback
	receiveCallbacks *CallbackList[ReceivePacketFunction]
	// the provider return path, which also needs the flow's reply key
	receiveTransferCallbacks *CallbackList[receiveTransferPacketFunction]

	// per-shard buffers register a source canceller so one client's flows can be
	// released from outside the shard goroutines
	sourceCancelMutex sync.Mutex
	sourceCancels     []func(sourceId Id) int
}

// CancelSource cancels every UDP and TCP flow of one source client across all
// shards and returns how many flows were cancelled.
func (self *LocalUserNat) CancelSource(sourceId Id) int {
	self.sourceCancelMutex.Lock()
	cancels := slices.Clone(self.sourceCancels)
	self.sourceCancelMutex.Unlock()
	count := 0
	for _, cancel := range cancels {
		count += cancel(sourceId)
	}
	return count
}

func NewLocalUserNatWithDefaults(ctx context.Context, clientTag string, bw *ProxyBandwidth) *LocalUserNat {
	return NewLocalUserNat(ctx, clientTag, bw, DefaultLocalUserNatSettings())
}

func NewLocalUserNat(ctx context.Context, clientTag string, bw *ProxyBandwidth, settings *LocalUserNatSettings) *LocalUserNat {
	cancelCtx, cancel := context.WithCancel(ctx)
	if (settings.TcpBufferSettings != nil && settings.TcpBufferSettings.ProxySettings != nil) || (settings.UdpBufferSettings != nil && settings.UdpBufferSettings.ProxySettings != nil) {
		copied := *settings
		icmpSettings := DefaultIcmpBufferSettings()
		if settings.IcmpBufferSettings != nil {
			copy := *settings.IcmpBufferSettings
			icmpSettings = &copy
		}
		icmpSettings.proxiedEgress = true
		copied.IcmpBufferSettings = icmpSettings
		settings = &copied
	}

	log := loggerOrDefault(settings.Log)
	// propagate so a nat-level logger covers the udp/tcp buffers and sequences
	if settings.UdpBufferSettings != nil && settings.UdpBufferSettings.Log == nil {
		settings.UdpBufferSettings.Log = log
	}
	if settings.TcpBufferSettings != nil && settings.TcpBufferSettings.Log == nil {
		settings.TcpBufferSettings.Log = log
	}
	if settings.IcmpBufferSettings == nil {
		settings.IcmpBufferSettings = DefaultIcmpBufferSettings()
	}
	if settings.IcmpBufferSettings.Log == nil {
		settings.IcmpBufferSettings.Log = log
	}
	// say once, in words, which egress mode this process runs: the zero mode is
	// silent by design, and the other two change what leaves the box
	if settings.TcpBufferSettings != nil {
		switch mode := settings.TcpBufferSettings.EgressTtlMode; mode {
		case EgressTtlModeShadow:
			log.Infof("egress ttl: shadow — measuring what the provider's TTL would be; packets are unchanged\n")
		case EgressTtlModeMirror:
			log.Infof("egress ttl: mirror — new flows carry the provider's TTL on the egress socket\n")
		}
	}

	settings, providerDialPolicy := withProviderDialPolicy(settings)

	numShards := runtime.NumCPU()
	if numShards < 1 {
		numShards = 1
	}
	if numShards > 16 {
		numShards = 16
	}
	shardBufSize := settings.SequenceBufferSize / numShards
	if shardBufSize < 1 {
		shardBufSize = 1
	}
	sendShards := make([]chan *SendPacket, numShards)
	for i := 0; i < numShards; i++ {
		sendShards[i] = make(chan *SendPacket, shardBufSize)
	}

	localUserNat := &LocalUserNat{
		providerDialPolicy: providerDialPolicy,
		ctx:                cancelCtx,
		cancel:             cancel,
		clientTag:          clientTag,
		log:                log,
		sendShards:         sendShards,
		numShards:          numShards,
		icmpFlowTracker:    newIcmpFlowTracker(),
		settings:           settings,
		bw:                 bw,
		receiveCallbacks:   NewCallbackList[ReceivePacketFunction](),

		receiveTransferCallbacks: NewCallbackList[receiveTransferPacketFunction](),
	}
	localUserNat.flowCounters.init()

	for i := 0; i < numShards; i++ {
		go func(shard int) {
			HandleError(func() {
				localUserNat.runShard(shard)
			})
		}(i)
	}

	return localUserNat
}

func (self *LocalUserNat) SecurityPolicyStats(reset bool) SecurityPolicyStats {
	return SecurityPolicyStats{}
}

func (self *LocalUserNat) pickShard(packet []byte) int {
	if self.numShards <= 1 {
		return 0
	}
	hash := flowHash(packet)
	return int(hash % uint32(self.numShards))
}

func flowHash(packet []byte) uint32 {
	const offset32 = 2166136261
	const prime32 = 16777619

	if len(packet) < 20 {
		return 0
	}

	hash := func(data []byte) uint32 {
		h := uint32(offset32)
		for _, b := range data {
			h ^= uint32(b)
			h *= prime32
		}
		return h
	}

	ipVersion := packet[0] >> 4
	switch ipVersion {
	case 4:
		if len(packet) >= 20 {
			h := hash(packet[12:20])
			protocol := packet[9]
			if binary.BigEndian.Uint16(packet[6:8])&0x3fff != 0 {
				// Every fragment of one datagram, the first included, pins by the
				// shared ipv4 identity: a non-first fragment carries no ports, and
				// the reassembler of a shard only sees the fragments pinned to it.
				h ^= hash(packet[9:10])
				h ^= hash(packet[4:6])
				return h
			}
			headerLen := int(packet[0]&0x0F) * 4
			if protocol == 1 {
				// icmp: type/code/checksum vary per packet, so the echo
				// identifier is the flow identity
				if len(packet) >= headerLen+6 {
					h ^= hash(packet[headerLen+4 : headerLen+6])
				}
			} else if protocol == 6 || protocol == 17 {
				if len(packet) >= headerLen+4 {
					h ^= hash(packet[headerLen : headerLen+4])
				}
			}
			return h
		}
	case 6:
		if len(packet) >= 40 {
			h := hash(packet[8:40])
			protocol := packet[6]
			if isIpv6ExtensionHeader(protocol) {
				// a fragmented datagram pins every fragment, the first included,
				// by its shared identification, for the same reason as ipv4
				if walk, ok := walkIpv6ExtensionHeaders(packet); ok {
					if walk.fragmented {
						var identification [4]byte
						binary.BigEndian.PutUint32(identification[:], walk.fragment.identification)
						h ^= hash(identification[:])
						return h
					}
					// an unfragmented chain hashes the ports like a plain
					// packet, so a flow does not change shard when a stack
					// adds or drops an extension header (an atomic fragment
					// walks through to its transport header here)
					if (walk.nextHeader == ipProtocolNumberTcp || walk.nextHeader == ipProtocolNumberUdp) &&
						walk.transportOffset+4 <= len(packet) {
						h ^= hash(packet[walk.transportOffset : walk.transportOffset+4])
					}
					return h
				}
			}
			if protocol == 58 {
				// icmpv6: same identity rule as icmpv4
				if len(packet) >= 46 {
					h ^= hash(packet[44:46])
				}
			} else if protocol == 6 || protocol == 17 {
				if len(packet) >= 44 {
					h ^= hash(packet[40:44])
				}
			}
			return h
		}
	}
	return 0
}

// TODO provide mode of the destination determines filtering rules - e.g. local networks
// TODO currently filter all local networks and non-encrypted traffic
//
// SendPacketWithTimeout takes ownership of `packet` on every path: success
// enqueues it for processing by the shard goroutine; failure returns it to
// the pool.  Callers must NOT return the packet themselves.
func (self *LocalUserNat) SendPacketWithTimeout(source TransferPath, provideMode protocol.ProvideMode,
	packet []byte, timeout time.Duration) bool {
	return self.sendTransferPacketWithTimeout(source, TransferKey{}, provideMode, packet, timeout)
}

// sendTransferPacketWithTimeout is SendPacketWithTimeout for a provider. The
// flow of the packet keeps transferKey for its replies.
func (self *LocalUserNat) sendTransferPacketWithTimeout(source TransferPath, transferKey TransferKey,
	provideMode protocol.ProvideMode, packet []byte, timeout time.Duration) bool {
	sendPacket := &SendPacket{
		source:      source,
		transferKey: transferKey,
		provideMode: provideMode,
		packet:      packet,
	}
	shard := self.pickShard(packet)
	if timeout < 0 {
		select {
		case <-self.ctx.Done():
			MessagePoolReturn(packet)
			return false
		case self.sendShards[shard] <- sendPacket:
			return true
		}
	} else if 0 == timeout {
		select {
		case <-self.ctx.Done():
			MessagePoolReturn(packet)
			return false
		case self.sendShards[shard] <- sendPacket:
			return true
		default:
			// full — backpressure: return the buffer to the pool
			MessagePoolReturn(packet)
			return false
		}
	} else {
		select {
		case <-self.ctx.Done():
			MessagePoolReturn(packet)
			return false
		case self.sendShards[shard] <- sendPacket:
			return true
		case <-time.After(timeout):
			// full — timeout: return the buffer to the pool
			MessagePoolReturn(packet)
			return false
		}
	}
}

// `SendPacketFunction`
func (self *LocalUserNat) SendPacket(source TransferPath, provideMode protocol.ProvideMode, packet []byte, timeout time.Duration) bool {
	return self.SendPacketWithTimeout(source, provideMode, packet, timeout)
}

// func (self *LocalUserNat) ReceiveN(source TransferPath, provideMode protocol.ProvideMode, packet []byte, n int) {
//     self.Receive(source, provideMode, packet[0:n])
// }

func (self *LocalUserNat) AddReceivePacketCallback(receiveCallback ReceivePacketFunction) func() {
	callbackId := self.receiveCallbacks.Add(receiveCallback)
	return func() {
		self.receiveCallbacks.Remove(callbackId)
	}
}

// func (self *LocalUserNat) RemoveReceivePacketCallback(receiveCallback ReceivePacketFunction) {
//     self.receiveCallbacks.Remove(receiveCallback)
// }

// `ReceivePacketFunction`
func (self *LocalUserNat) receive(source TransferPath, provideMode protocol.ProvideMode, ipPath *IpPath, packet []byte) {
	for _, receiveCallback := range self.receiveCallbacks.Get() {
		HandleError(func() {
			receiveCallback(source, provideMode, ipPath, packet)
		})
	}
}

// receiveTransfer delivers one return packet to the packet callbacks and, with
// the reply key of its flow, to the provider.
func (self *LocalUserNat) receiveTransfer(retryCtx context.Context, source TransferPath, transferKey TransferKey, provideMode protocol.ProvideMode, ipPath *IpPath, packet []byte) {
	self.receive(source, provideMode, ipPath, packet)
	for _, receiveCallback := range self.receiveTransferCallbacks.Get() {
		HandleError(func() {
			receiveCallback(retryCtx, source, transferKey, provideMode, ipPath, packet)
		})
	}
}

func (self *LocalUserNat) addReceiveTransferPacketCallback(receiveCallback receiveTransferPacketFunction) func() {
	callbackId := self.receiveTransferCallbacks.Add(receiveCallback)
	return func() {
		self.receiveTransferCallbacks.Remove(callbackId)
	}
}

// One shard serves every flow pinned to it, so it never waits on one flow: it
// hands each packet to its flow's send queue without waiting
// (flowHandoffTimeout), and a flow whose queue is full, its upstream having
// stopped reading, drops the packet, counted (FlowQueueFullDropCount). The
// source's TCP resends a dropped segment, a SYN or FIN among them, as after
// any loss. A dropped UDP datagram or echo is lost, as at any full queue.
func (self *LocalUserNat) runShard(shard int) {
	defer self.cancel()
	// never wait on a flow's send queue (above)
	const flowHandoffTimeout time.Duration = 0

	udp4Buffer := NewUdp4Buffer(self.ctx, self.receive, self.settings.UdpBufferSettings, self.bw)
	udp6Buffer := NewUdp6Buffer(self.ctx, self.receive, self.settings.UdpBufferSettings, self.bw)
	tcp4Buffer := NewTcp4Buffer(self.ctx, self.receive, self.settings.TcpBufferSettings, self.bw)
	tcp6Buffer := NewTcp6Buffer(self.ctx, self.receive, self.settings.TcpBufferSettings, self.bw)
	udp4Buffer.egressRealism = &self.egressRealism
	udp6Buffer.egressRealism = &self.egressRealism
	tcp4Buffer.egressRealism = &self.egressRealism
	tcp6Buffer.egressRealism = &self.egressRealism
	udp4Buffer.flowCounters = &self.flowCounters.udp
	udp6Buffer.flowCounters = &self.flowCounters.udp
	tcp4Buffer.flowCounters = &self.flowCounters.tcp
	tcp6Buffer.flowCounters = &self.flowCounters.tcp
	// the icmp echo path is provider-side only: these buffers are all a ping
	// can reach, and the client send path stays off. the pair shares the
	// nat's flow tracker with every other shard's pair, so the flow caps
	// hold across the nat instead of once per shard and family
	icmp4Buffer := newIcmp4BufferShared(self.ctx, self.receive, self.settings.IcmpBufferSettings, self.icmpFlowTracker)
	icmp6Buffer := newIcmp6BufferShared(self.ctx, self.receive, self.settings.IcmpBufferSettings, self.icmpFlowTracker)
	icmp4Buffer.flowCounters = &self.flowCounters.icmp
	icmp6Buffer.flowCounters = &self.flowCounters.icmp
	udp4Buffer.receiveTransferCallback = self.receiveTransfer
	udp6Buffer.receiveTransferCallback = self.receiveTransfer
	tcp4Buffer.receiveTransferCallback = self.receiveTransfer
	tcp6Buffer.receiveTransferCallback = self.receiveTransfer
	icmp4Buffer.receiveTransferCallback = self.receiveTransfer
	icmp6Buffer.receiveTransferCallback = self.receiveTransfer
	shardCh := self.sendShards[shard]
	// Fragments are reassembled before they are parsed: a non-first fragment
	// has no transport header and a first fragment has a truncated payload.
	// Every fragment of a datagram pins to this shard (flowHash), so a shard
	// reassembles only its own datagrams. Both are bounded in datagrams,
	// fragments and retained bytes.
	ipv4Fragments := newIpv4FragmentReassembler()
	ipv4Fragments.maxRetainedBytes = natFragmentReassemblyMaxRetainedBytes
	defer ipv4Fragments.close()
	ipv6Fragments := newIpv6FragmentReassembler()
	ipv6Fragments.maxRetainedBytes = natFragmentReassemblyMaxRetainedBytes
	defer ipv6Fragments.close()
	func() {
		self.sourceCancelMutex.Lock()
		defer self.sourceCancelMutex.Unlock()
		self.sourceCancels = append(self.sourceCancels, func(sourceId Id) int {
			return udp4Buffer.CancelSource(sourceId) + udp6Buffer.CancelSource(sourceId) +
				tcp4Buffer.CancelSource(sourceId) + tcp6Buffer.CancelSource(sourceId) +
				icmp4Buffer.CancelSource(sourceId) + icmp6Buffer.CancelSource(sourceId)
		})
	}()

	for {
		select {
		case <-self.ctx.Done():
			return
		case sendPacket := <-shardCh:
			ipPacket := sendPacket.packet
			if len(ipPacket) == 0 {
				MessagePoolReturn(ipPacket)
				continue
			}
			var udpPacket parsedUdp
			var tcpPacket parsedTcp
			var icmpPacket parsedIcmp
			ipVersion := uint8(ipPacket[0]) >> 4
			switch ipVersion {
			case 4:
				// an unfragmented packet comes back unchanged; a fragment is
				// retained (nil) until its datagram is whole
				ipPacket = ipv4Fragments.process(sendPacket.source, TransferKey{}, sendPacket.provideMode, ipPacket)
				if ipPacket == nil {
					continue
				}
				ipProtocol, sourceIp, destinationIp, transport, ok := parseIpv4(ipPacket)
				if !ok {
					MessagePoolReturn(ipPacket)
					continue
				}
				switch ipProtocol {
				case ipProtocolNumberUdp:
					if !parseUdpPacket(sourceIp, destinationIp, transport, &udpPacket) {
						MessagePoolReturn(ipPacket)
						continue
					}
					udpPacket.ttl = ipPacket[8]

					c := func() bool {
						success, err := udp4Buffer.sendTransferKey(
							sendPacket.source,
							sendPacket.transferKey,
							sendPacket.provideMode,
							&udpPacket,
							flowHandoffTimeout,
							ipPacket,
						)
						return success && err == nil
					}
					if self.log.V(2).Enabled() {
						TraceWithReturn(
							fmt.Sprintf("[lnr]send udp4 %s<-%s s(%s)", self.clientTag, sendPacket.source.SourceId, sendPacket.source.StreamId),
							c,
						)
					} else {
						c()
					}
				case ipProtocolNumberTcp:
					if !parseTcpPacket(sourceIp, destinationIp, transport, &tcpPacket) {
						MessagePoolReturn(ipPacket)
						continue
					}
					tcpPacket.ttl = ipPacket[8]

					c := func() bool {
						success, err := tcp4Buffer.sendTransferKey(
							sendPacket.source,
							sendPacket.transferKey,
							sendPacket.provideMode,
							&tcpPacket,
							flowHandoffTimeout,
							ipPacket,
						)
						return success && err == nil
					}
					if self.log.V(2).Enabled() {
						TraceWithReturn(
							fmt.Sprintf("[lnr]send tcp4 %s<-%s s(%s)", self.clientTag, sendPacket.source.SourceId, sendPacket.source.StreamId),
							c,
						)
					} else {
						c()
					}
				case ipProtocolNumberIcmp4:
					if !icmpEchoParsingEnabled(4) {
						// the gate latched off (operator switch or a platform
						// refusal) after this packet was queued: drop it here
						// too, or a refused platform would still open sockets
						MessagePoolReturn(ipPacket)
						continue
					}
					if !parseIcmpPacket(4, sourceIp, destinationIp, transport, &icmpPacket) {
						MessagePoolReturn(ipPacket)
						continue
					}
					if !icmpPacket.echoRequest {
						// an outbound echo reply is always an orphan: an
						// unsolicited inbound ping cannot reach a source, and the
						// egress backends cannot send one anyway
						MessagePoolReturn(ipPacket)
						continue
					}
					icmpPacket.ttl = ipPacket[8]

					c := func() bool {
						success, err := icmp4Buffer.sendTransferKey(
							sendPacket.source,
							sendPacket.transferKey,
							sendPacket.provideMode,
							&icmpPacket,
							flowHandoffTimeout,
							ipPacket,
						)
						return success && err == nil
					}
					if self.log.V(2).Enabled() {
						TraceWithReturn(
							fmt.Sprintf("[lnr]send icmp4 %s<-%s s(%s)", self.clientTag, sendPacket.source.SourceId, sendPacket.source.StreamId),
							c,
						)
					} else {
						c()
					}
				default:
					// no support for this protocol, drop
					MessagePoolReturn(ipPacket)
				}
			case 6:
				ipPacket = ipv6Fragments.process(sendPacket.source, TransferKey{}, sendPacket.provideMode, ipPacket)
				if ipPacket == nil {
					continue
				}
				ipProtocol, sourceIp, destinationIp, transport, ok := parseIpv6(ipPacket)
				if !ok {
					MessagePoolReturn(ipPacket)
					continue
				}
				switch ipProtocol {
				case ipProtocolNumberUdp:
					if !parseUdpPacket(sourceIp, destinationIp, transport, &udpPacket) {
						MessagePoolReturn(ipPacket)
						continue
					}
					udpPacket.ttl = ipPacket[7]

					c := func() bool {
						success, err := udp6Buffer.sendTransferKey(
							sendPacket.source,
							sendPacket.transferKey,
							sendPacket.provideMode,
							&udpPacket,
							flowHandoffTimeout,
							ipPacket,
						)
						return success && err == nil
					}
					if self.log.V(2).Enabled() {
						TraceWithReturn(
							fmt.Sprintf("[lnr]send udp6 %s<-%s s(%s)", self.clientTag, sendPacket.source.SourceId, sendPacket.source.StreamId),
							c,
						)
					} else {
						c()
					}
				case ipProtocolNumberTcp:
					if !parseTcpPacket(sourceIp, destinationIp, transport, &tcpPacket) {
						MessagePoolReturn(ipPacket)
						continue
					}
					tcpPacket.ttl = ipPacket[7]

					c := func() bool {
						success, err := tcp6Buffer.sendTransferKey(
							sendPacket.source,
							sendPacket.transferKey,
							sendPacket.provideMode,
							&tcpPacket,
							flowHandoffTimeout,
							ipPacket,
						)
						return success && err == nil
					}
					if self.log.V(2).Enabled() {
						TraceWithReturn(
							fmt.Sprintf("[lnr]send tcp6 %s<-%s s(%s)", self.clientTag, sendPacket.source.SourceId, sendPacket.source.StreamId),
							c,
						)
					} else {
						c()
					}
				case ipProtocolNumberIcmp6:
					if !icmpEchoParsingEnabled(6) {
						// see the icmpv4 case: the gate can latch off while
						// packets are queued
						MessagePoolReturn(ipPacket)
						continue
					}
					if !parseIcmpPacket(6, sourceIp, destinationIp, transport, &icmpPacket) {
						MessagePoolReturn(ipPacket)
						continue
					}
					if !icmpPacket.echoRequest {
						// see the icmpv4 case: an outbound echo reply is an orphan
						MessagePoolReturn(ipPacket)
						continue
					}
					icmpPacket.ttl = ipPacket[7]

					c := func() bool {
						success, err := icmp6Buffer.sendTransferKey(
							sendPacket.source,
							sendPacket.transferKey,
							sendPacket.provideMode,
							&icmpPacket,
							flowHandoffTimeout,
							ipPacket,
						)
						return success && err == nil
					}
					if self.log.V(2).Enabled() {
						TraceWithReturn(
							fmt.Sprintf("[lnr]send icmp6 %s<-%s s(%s)", self.clientTag, sendPacket.source.SourceId, sendPacket.source.StreamId),
							c,
						)
					} else {
						c()
					}
				default:
					// no support for this protocol, drop
					MessagePoolReturn(ipPacket)
				}
			default:
				// no support for this ip version, drop
				MessagePoolReturn(ipPacket)
			}
		}
	}
}

func (self *LocalUserNat) Close() {
	self.cancel()
}

type SendPacket struct {
	source      TransferPath
	transferKey TransferKey
	provideMode protocol.ProvideMode
	packet      []byte
}

// comparable
type BufferId4 struct {
	source          TransferPath
	sourceIp        [4]byte
	sourcePort      int
	destinationIp   [4]byte
	destinationPort int
}

func NewBufferId4(source TransferPath, sourceIp net.IP, sourcePort int, destinationIp net.IP, destinationPort int) BufferId4 {
	return BufferId4{
		source:          source,
		sourceIp:        [4]byte(sourceIp),
		sourcePort:      sourcePort,
		destinationIp:   [4]byte(destinationIp),
		destinationPort: destinationPort,
	}
}

// comparable
type BufferId6 struct {
	source          TransferPath
	sourceIp        [16]byte
	sourcePort      int
	destinationIp   [16]byte
	destinationPort int
}

func NewBufferId6(source TransferPath, sourceIp net.IP, sourcePort int, destinationIp net.IP, destinationPort int) BufferId6 {
	return BufferId6{
		source:          source,
		sourceIp:        [16]byte(sourceIp),
		sourcePort:      sourcePort,
		destinationIp:   [16]byte(destinationIp),
		destinationPort: destinationPort,
	}
}

type UdpBufferSettings struct {
	// the owning nat's provider-local slot (ip_security_nat_dial.go)
	providerDialPolicy *providerNatDialPolicy

	// nil resolves to the local user nat `Log`
	Log Logger
	// Shadow observes the socket default; mirror applies the first datagram's
	// TTL/hop limit. Native (including the zero value) leaves sockets untouched.
	EgressTtlMode       EgressTtlMode
	ReadTimeout         time.Duration
	WriteTimeout        time.Duration
	IdleTimeout         time.Duration
	Mtu                 int
	ReadBufferByteCount int
	SequenceBufferSize  int
	// SocketReadShardCount replaces one blocking socket-reader goroutine per
	// udp flow with this many OS-readiness workers inside each address-family
	// buffer. The local user nat already owns one udp buffer per dispatch
	// shard, so this is the readiness fan-out within one dispatch shard, and
	// each shard also owns one bounded delivery worker. Zero, the default,
	// retains the portable per-flow reader: generic callers and platforms
	// without a readiness backend keep the established implementation until
	// their cohorts are measured.
	//
	// The setting also widens a stall's scope. A shard drains its flows into
	// one bounded delivery queue and blocks while that queue is full, so one
	// slow receive callback stalls every flow hashed to the same shard, which
	// the per-flow reader did not do. Measure that head-of-line coupling before
	// enabling this anywhere.
	SocketReadShardCount int
	// SharedSocketLifecycle writes each provider udp datagram directly under
	// its flow's send lock and uses one buffer-level idle worker instead of
	// retaining a send goroutine, send queue, and idle timer per flow. It
	// requires the readiness shards; a flow whose socket cannot be registered
	// (a platform without a backend, or a proxy-wrapped socket) keeps the
	// established Run loop.
	SharedSocketLifecycle bool
	// the number of open sockets per user
	// uses an lru cleanup where new sockets over the limit close old sockets
	UserLimit     int
	MaxWindowSize uint32
	// Nil in production. Orders a flow's close after index lookup but before
	// the datagram's handoff without racing the flow's dial.
	beforeSequenceSendForTest func(*UdpSequence)

	ConnectSettings
}

type Udp4Buffer struct {
	UdpBuffer[BufferId4]
}

func NewUdp4Buffer(ctx context.Context, receiveCallback ReceivePacketFunction,
	udpBufferSettings *UdpBufferSettings, bw *ProxyBandwidth) *Udp4Buffer {
	return &Udp4Buffer{
		UdpBuffer: *newUdpBuffer[BufferId4](ctx, receiveCallback, udpBufferSettings, bw),
	}
}

func (self *Udp4Buffer) send(source TransferPath, provideMode protocol.ProvideMode,
	udp *parsedUdp, timeout time.Duration, ipPacket []byte) (bool, error) {
	return self.sendTransferKey(source, TransferKey{}, provideMode, udp, timeout, ipPacket)
}

// sendTransferKey is send with the reply key of the packet's sender.
func (self *Udp4Buffer) sendTransferKey(source TransferPath, transferKey TransferKey, provideMode protocol.ProvideMode,
	udp *parsedUdp, timeout time.Duration, ipPacket []byte) (bool, error) {
	bufferId := NewBufferId4(
		source,
		udp.sourceIp, int(udp.sourcePort),
		udp.destinationIp, int(udp.destinationPort),
	)

	return self.udpSend(
		bufferId,
		udp.sourceIp,
		udp.destinationIp,
		source,
		transferKey,
		provideMode,
		4,
		udp,
		timeout,
		ipPacket,
	)
}

type Udp6Buffer struct {
	UdpBuffer[BufferId6]
}

func NewUdp6Buffer(ctx context.Context, receiveCallback ReceivePacketFunction,
	udpBufferSettings *UdpBufferSettings, bw *ProxyBandwidth) *Udp6Buffer {
	return &Udp6Buffer{
		UdpBuffer: *newUdpBuffer[BufferId6](ctx, receiveCallback, udpBufferSettings, bw),
	}
}

func (self *Udp6Buffer) send(source TransferPath, provideMode protocol.ProvideMode,
	udp *parsedUdp, timeout time.Duration, ipPacket []byte) (bool, error) {
	return self.sendTransferKey(source, TransferKey{}, provideMode, udp, timeout, ipPacket)
}

// sendTransferKey is send with the reply key of the packet's sender.
func (self *Udp6Buffer) sendTransferKey(source TransferPath, transferKey TransferKey, provideMode protocol.ProvideMode,
	udp *parsedUdp, timeout time.Duration, ipPacket []byte) (bool, error) {
	bufferId := NewBufferId6(
		source,
		udp.sourceIp, int(udp.sourcePort),
		udp.destinationIp, int(udp.destinationPort),
	)

	return self.udpSend(
		bufferId,
		udp.sourceIp,
		udp.destinationIp,
		source,
		transferKey,
		provideMode,
		6,
		udp,
		timeout,
		ipPacket,
	)
}

type UdpBuffer[BufferId comparable] struct {
	ctx               context.Context
	log               Logger
	receiveCallback   ReceivePacketFunction
	udpBufferSettings *UdpBufferSettings
	bw                *ProxyBandwidth
	// when set, replaces receiveCallback and also gets the flow's reply key
	receiveTransferCallback receiveTransferPacketFunction
	// socketReadPoller is the buffer's shared readiness fan-out. It is built
	// lazily under mutex on the first flow, so a tcp-only provider and an
	// unused address family keep no poll descriptors or worker stacks.
	socketReadPoller *udpSocketReadPoller
	// the owning NAT's egress diagnostics, handed to each sequence; nil leaves
	// egress realism at its zero value
	egressRealism *egressRealismCounters
	// the owning nat's udp flow counters; nil for a standalone buffer
	flowCounters *natProtocolFlowCounters

	mutex sync.Mutex

	sequences       map[BufferId]*UdpSequence
	sourceSequences map[TransferPath]map[BufferId]*UdpSequence
}

// removeSequenceWithLock removes a sequence from both indexes and releases its
// source session before closing it. The caller holds mutex.
func (self *UdpBuffer[BufferId]) removeSequenceWithLock(bufferId BufferId, sequence *UdpSequence) {
	if self.sequences[bufferId] != sequence {
		return
	}
	delete(self.sequences, bufferId)
	self.flowCounters.unindexed()
	sourceSequences := self.sourceSequences[sequence.source]
	delete(sourceSequences, bufferId)
	if 0 == len(sourceSequences) {
		delete(self.sourceSequences, sequence.source)
		if self.bw != nil {
			self.bw.Clients.Add(-1)
			self.bw.RemoveSession(sequence.source)
		}
	}
	sequence.Close()
}

// CancelSource cancels every flow of one source client and returns how many. It
// only cancels: each sequence's own exit path removes it from the maps.
func (self *UdpBuffer[BufferId]) CancelSource(sourceId Id) int {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	count := 0
	for source, sequences := range self.sourceSequences {
		if source.SourceId != sourceId {
			continue
		}
		for _, sequence := range sequences {
			sequence.Cancel()
			count += 1
		}
	}
	return count
}

func newUdpBuffer[BufferId comparable](
	ctx context.Context,
	receiveCallback ReceivePacketFunction,
	udpBufferSettings *UdpBufferSettings,
	bw *ProxyBandwidth,
) *UdpBuffer[BufferId] {
	return &UdpBuffer[BufferId]{
		ctx:               ctx,
		log:               loggerOrDefault(udpBufferSettings.Log),
		receiveCallback:   receiveCallback,
		udpBufferSettings: udpBufferSettings,
		bw:                bw,
		sequences:         map[BufferId]*UdpSequence{},
		sourceSequences:   map[TransferPath]map[BufferId]*UdpSequence{},
	}
}

// Hands the datagram to its flow, opening one when none is live. A flow found
// in the index that closed before the handoff is replaced once. A flow this
// send opened is never replaced: it closes that early when its socket did not
// open (or the nat or the source is retiring), and a replacement would dial
// the same destination again for the same datagram.
func (self *UdpBuffer[BufferId]) udpSend(
	bufferId BufferId,
	sourceIp net.IP,
	destinationIp net.IP,
	source TransferPath,
	transferKey TransferKey,
	provideMode protocol.ProvideMode,
	ipVersion int,
	udp *parsedUdp,
	timeout time.Duration,
	ipPacket []byte,
) (bool, error) {
	var createdSequence *UdpSequence
	initSequence := func(skip *UdpSequence) *UdpSequence {
		self.mutex.Lock()
		defer self.mutex.Unlock()

		sequence, ok := self.sequences[bufferId]
		if ok {
			if skip == nil || skip != sequence {
				return sequence
			} else {
				self.removeSequenceWithLock(bufferId, sequence)
			}
		}

		if 0 < self.udpBufferSettings.UserLimit {
			if sourceSequences := self.sourceSequences[source]; self.udpBufferSettings.UserLimit <= len(sourceSequences) {
				applyLruMapLimit(sourceSequences, self.udpBufferSettings.UserLimit-1, func(bufferId BufferId, sequence *UdpSequence) bool {
					if v := self.log.V(1); v.Enabled() {
						v.Infof(
							"[lnr]udp limit source %s->%s\n",
							source,
							net.JoinHostPort(
								sequence.destinationIp.String(),
								strconv.Itoa(int(sequence.destinationPort)),
							),
						)
					}
					self.flowCounters.flowLimitEvicted()
					self.removeSequenceWithLock(bufferId, sequence)
					return true
				})
			}
		}

		sourceIpCopy := make(net.IP, len(sourceIp))
		copy(sourceIpCopy, sourceIp)

		destinationIpCopy := make(net.IP, len(destinationIp))
		copy(destinationIpCopy, destinationIp)

		sequence = NewUdpSequence(
			self.ctx,
			self.receiveCallback,
			source,
			provideMode,
			ipVersion,
			sourceIpCopy,
			udp.sourcePort,
			destinationIpCopy,
			udp.destinationPort,
			self.udpBufferSettings,
		)
		createdSequence = sequence
		sequence.receiveTransferCallback = self.receiveTransferCallback
		sequence.replyKey.update(transferKey)
		// the first datagram owns the flow's egress target; the shared socket
		// lifecycle opens the socket here, before any send item exists
		sequence.egressTarget = newProviderEgressTarget(
			self.udpBufferSettings.EgressTtlMode, udp.ttl, ipProtocolNumberUdp, self.egressRealism,
		)
		sequence.bw = self.bw
		self.sequences[bufferId] = sequence
		self.flowCounters.indexed()
		sourceEntries, ok := self.sourceSequences[source]
		if !ok {
			sourceEntries = map[BufferId]*UdpSequence{}
			self.sourceSequences[source] = sourceEntries
			if self.bw != nil {
				self.bw.Clients.Add(1)
				self.bw.AddSession(source, time.Now())
			}
		}
		sourceEntries[bufferId] = sequence

		if self.socketReadPoller == nil {
			// The buffer mutex serializes this lazy construction. A flow's
			// socket is opened here, before any send item exists, so a shared
			// flow has no send goroutine, send queue, or idle timer at all.
			self.socketReadPoller = newUdpSocketReadPoller(self.ctx, self.udpBufferSettings)
		}
		sequence.socketReadPoller = self.socketReadPoller
		sequence.sharedSocketLifecycle =
			self.socketReadPoller != nil && self.udpBufferSettings.SharedSocketLifecycle
		if sequence.sharedSocketLifecycle {
			sequence.sharedSocketLifecycle = sequence.startSharedSocket()
		}
		if sequence.sharedSocketLifecycle {
			return sequence
		}
		sequence.ensureSendItems()
		go HandleError(func() {
			defer func() {
				self.mutex.Lock()
				defer self.mutex.Unlock()
				sequence.Close()
				self.removeSequenceWithLock(bufferId, sequence)
			}()
			sequence.Run()
		})
		return sequence
	}

	sendItem := &UdpSendItem{
		transferKey: transferKey,
		provideMode: provideMode,
		udp:         udp,
		ipPacket:    ipPacket,
	}
	sequence := initSequence(nil)
	if before := self.udpBufferSettings.beforeSequenceSendForTest; before != nil {
		before(sequence)
	}
	if success, full, err := sequence.sendReportingFull(sendItem, timeout); err == nil {
		// send() only enqueues ipPacket into sendItems on success — on every
		// drop path (idle-close, full channel, timeout) ownership never
		// transferred, so the caller (runShard) never sees a reason to
		// return it to the pool. Free it here or it leaks on backpressure.
		if full {
			self.flowCounters.flowQueueFullDropped()
		}
		if !success {
			MessagePoolReturn(ipPacket)
		}
		return success, nil
	} else if sequence == createdSequence {
		// the flow this datagram opened has closed; retire it and drop the datagram
		self.mutex.Lock()
		self.removeSequenceWithLock(bufferId, sequence)
		self.mutex.Unlock()
		MessagePoolReturn(ipPacket)
		return false, err
	} else {
		// sequence closed, retry against a fresh one
		retrySequence := initSequence(sequence)
		success, full, err := retrySequence.sendReportingFull(sendItem, timeout)
		if full {
			self.flowCounters.flowQueueFullDropped()
		}
		if err != nil && retrySequence == createdSequence {
			// the replacement flow this retry opened has closed too; retire it
			self.mutex.Lock()
			self.removeSequenceWithLock(bufferId, retrySequence)
			self.mutex.Unlock()
		}
		if !success {
			MessagePoolReturn(ipPacket)
		}
		return success, err
	}
}

type UdpSequence struct {
	ctx               context.Context
	cancel            context.CancelFunc
	log               Logger
	receiveCallback   ReceivePacketFunction
	udpBufferSettings *UdpBufferSettings
	// immutable after the first datagram, which is the value mirror applies
	egressTarget providerEgressTarget
	// bw, when set, is credited with the bytes of the socket this sequence dials.
	bw *ProxyBandwidth

	// socketReadPoller, when set, owns this flow's socket reads: the flow is
	// registered rather than started with a blocking reader goroutine.
	socketReadPoller    *udpSocketReadPoller
	socketReadPollShard int
	socketReadPollFd    int
	// sharedSocketLifecycle is true only for a flow that registered its socket
	// with the readiness poller: writes go directly to the socket, and no
	// per-flow send goroutine, send queue, or idle timer exists.
	sharedSocketLifecycle bool
	sharedSocket          net.Conn
	sharedSocketErr       error
	closeOnce             sync.Once

	sendMutex sync.Mutex
	sendItems *flowQueue[*UdpSendItem]

	idleCondition *IdleCondition

	receiveTransferCallback receiveTransferPacketFunction
	replyKey                flowReplyKey

	StreamState
}

func NewUdpSequence(ctx context.Context, receiveCallback ReceivePacketFunction,
	source TransferPath,
	provideMode protocol.ProvideMode,
	ipVersion int,
	sourceIp net.IP, sourcePort UDPPort,
	destinationIp net.IP, destinationPort UDPPort,
	udpBufferSettings *UdpBufferSettings) *UdpSequence {
	cancelCtx, cancel := context.WithCancel(ctx)
	// e2e-pqe merge: upstream now inlines StreamState in the return below; keep
	// the fork's active-connection accounting.
	atomic.AddInt64(&activeConnectionCount, 1)
	return &UdpSequence{
		ctx:               cancelCtx,
		cancel:            cancel,
		log:               loggerOrDefault(udpBufferSettings.Log),
		receiveCallback:   receiveCallback,
		sendItems:         newUdpSendItemQueue(udpBufferSettings),
		udpBufferSettings: udpBufferSettings,
		idleCondition:     NewIdleCondition(),
		socketReadPollFd:  -1,
		StreamState: StreamState{
			source:          source,
			provideMode:     provideMode,
			ipVersion:       ipVersion,
			sourceIp:        sourceIp,
			sourcePort:      sourcePort,
			destinationIp:   destinationIp,
			destinationPort: destinationPort,

			userLimited: userLimited{
				lastActivityTime: time.Now(),
			},
		},
	}
}

// newUdpSendItemQueue allocates the per-flow send queue, or nothing for the
// shared socket lifecycle, whose datagrams are written by their sender.
func newUdpSendItemQueue(udpBufferSettings *UdpBufferSettings) *flowQueue[*UdpSendItem] {
	if udpBufferSettings.SharedSocketLifecycle {
		return nil
	}
	return newFlowQueue[*UdpSendItem](udpBufferSettings.SequenceBufferSize)
}

// ensureSendItems repairs the send queue for a flow that fell back to the
// per-flow Run loop after a shared-lifecycle registration failed.
func (self *UdpSequence) ensureSendItems() {
	if self.sendItems == nil {
		self.sendItems = newFlowQueue[*UdpSendItem](self.udpBufferSettings.SequenceBufferSize)
	}
}

func (self *UdpSequence) send(sendItem *UdpSendItem, timeout time.Duration) (bool, error) {
	accepted, _, err := self.sendReportingFull(sendItem, timeout)
	return accepted, err
}

// sendReportingFull enqueues sendItem into the flow's send queue. full is true
// only when the flow is open and its queue could not accept the item within
// timeout.
func (self *UdpSequence) sendReportingFull(sendItem *UdpSendItem, timeout time.Duration) (bool, bool, error) {
	self.replyKey.update(sendItem.transferKey)
	if self.sharedSocketLifecycle {
		accepted, err := self.sendSharedSocket(sendItem)
		return accepted, false, err
	}
	self.sendMutex.Lock()
	defer self.sendMutex.Unlock()

	select {
	case <-self.ctx.Done():
		return false, false, errors.New("Done.")
	default:
	}

	if !self.idleCondition.UpdateOpen() {
		return false, false, nil
	}
	defer self.idleCondition.UpdateClose()

	select {
	case <-self.ctx.Done():
		return false, false, errors.New("Done.")
	default:
	}

	if self.sendItems.offer(sendItem) {
		return true, false, nil
	}

	if timeout < 0 {
		select {
		case <-self.ctx.Done():
			return false, false, errors.New("Done.")
		case self.sendItems.in() <- sendItem:
			return true, false, nil
		}
	} else if timeout == 0 {
		select {
		case <-self.ctx.Done():
			return false, false, errors.New("Done.")
		default:
			return false, true, nil
		}
	} else {
		select {
		case <-self.ctx.Done():
			return false, false, errors.New("Done.")
		case self.sendItems.in() <- sendItem:
			return true, false, nil
		case <-time.After(timeout):
			return false, true, nil
		}
	}
}

// sendSharedSocket writes one datagram under the flow's send lock. The lock
// serializes the flow's datagrams onto the socket, so each payload stays one
// udp message in its arrival order without a writer goroutine or a per-flow
// send queue. A write that does not consume the whole datagram is a protocol
// error: the remaining bytes would be a different message, so the flow is
// retired instead of resuming mid-datagram.
//
// Ownership follows the established contract: a true return consumes the
// send item's pooled packet, and every false return leaves it to the caller.
func (self *UdpSequence) sendSharedSocket(sendItem *UdpSendItem) (bool, error) {
	self.sendMutex.Lock()
	defer self.sendMutex.Unlock()

	select {
	case <-self.ctx.Done():
		if self.sharedSocketErr != nil {
			return false, self.sharedSocketErr
		}
		return false, errors.New("Done.")
	default:
	}
	if self.sharedSocket == nil {
		return false, errors.New("udp shared socket unavailable")
	}

	payload := sendItem.udp.payload
	if 0 < len(payload) {
		if err := self.sharedSocket.SetWriteDeadline(
			time.Now().Add(self.udpBufferSettings.WriteTimeout),
		); err != nil {
			self.sharedSocketErr = err
			self.Close()
			return false, err
		}
		n, err := self.sharedSocket.Write(payload)
		if err == nil {
			if v := self.log.V(2); v.Enabled() {
				v.Infof("[udp]forward %d\n", n)
			}
		} else if v := self.log.V(1); v.Enabled() {
			v.Infof("[udp]forward %d error = %s", n, err)
		}
		if 0 < n {
			self.UpdateLastActivityTime()
		}
		if err != nil {
			self.sharedSocketErr = err
			self.Close()
			return false, err
		}
		if n != len(payload) {
			self.sharedSocketErr = io.ErrShortWrite
			self.Close()
			return false, io.ErrShortWrite
		}
	}
	MessagePoolReturn(sendItem.ipPacket)
	return true, nil
}

// receivePacket delivers one drained datagram to the buffer's receive callback
// and returns its pooled owner. It is called by the flow's reader goroutine and
// by a readiness shard's delivery worker, and is the same delivery either way.
func (self *UdpSequence) receivePacket(packet []byte) {
	self.replyKey.deliver(nil, self.receiveTransferCallback, self.receiveCallback, self.source, self.provideMode, self.IpPath(), packet)
	MessagePoolReturn(packet)
}

func (self *UdpSequence) Run() {
	type writePayload struct {
		sendIter uint64
		payload  []byte
		ipPacket []byte
	}
	var writePayloads *flowQueue[writePayload]
	// this goroutine's place in the send queue
	items := self.sendItems.head()

	defer func() {
		self.Close()

		func() {
			self.sendMutex.Lock()
			defer self.sendMutex.Unlock()
			self.sendItems.close()
		}()

		// drain the channel
		func() {
			for {
				select {
				case sendItem, ok := <-items.out():
					if !ok {
						if items.advance() {
							continue
						}
						return
					}
					MessagePoolReturn(sendItem.ipPacket)
				default:
					return
				}
			}
		}()

		// drain write payloads after the main send loop exits, catching any
		// items the loop enqueued after the write goroutine's own drain ran
		if writePayloads != nil {
			queued := writePayloads.head()
			for {
				select {
				case p, ok := <-queued.out():
					if !ok {
						if queued.advance() {
							continue
						}
						return
					}
					MessagePoolReturn(p.ipPacket)
				default:
					return
				}
			}
		}
	}()

	self.log.V(2).Infof("[init]udp connect\n")
	dialStart := time.Now()
	socket, err := self.openSocket()
	if err != nil {
		self.log.V(1).Infof("[init]udp connect error = %s\n", err)
		// A UDP dial cannot yield a meaningful refusal to the inner source.
		if self.ctx.Err() == nil {
			if _, signal := classifyDialFailure(self.IpPath(), err, time.Since(dialStart)); signal != nil {
				self.receivePacket(MessagePoolCopy(signal))
			}
		}
		return
	}
	defer socket.Close()

	// if udpConn, ok := socket.(*net.UDPConn); ok {
	// 	udpConn.SetReadBuffer(int(self.udpBufferSettings.MaxWindowSize))
	// 	udpConn.SetWriteBuffer(int(self.udpBufferSettings.MaxWindowSize))
	// }
	// f, _ := udpConn.File()
	// fd := SocketHandle(f.Fd())
	// syscall.SetsockoptInt(fd, syscall.IPPROTO_IP, syscall.IP_MTU, self.udpBufferSettings.Mtu)

	// pipelines

	writePayloads = newFlowQueue[writePayload](self.udpBufferSettings.SequenceBufferSize)
	go HandleError(func() {
		defer self.cancel()
		queued := writePayloads.head()

		// on exit, return any buffers still queued so they aren't leaked from
		// the message pool (mirrors the readPackets drain below)
		defer func() {
			for {
				select {
				case writePayload, ok := <-queued.out():
					if !ok {
						if queued.advance() {
							continue
						}
						return
					}
					MessagePoolReturn(writePayload.ipPacket)
				default:
					return
				}
			}
		}()

		for {
			select {
			case <-self.ctx.Done():
				return
			case writePayload, ok := <-queued.out():
				if !ok {
					if queued.advance() {
						continue
					}
					return
				}
				payload := writePayload.payload
				sendIter := writePayload.sendIter

				writeEndTime := time.Now().Add(self.udpBufferSettings.WriteTimeout)

				for i := 0; i < len(payload); {
					select {
					case <-self.ctx.Done():
						MessagePoolReturn(writePayload.ipPacket)
						return
					default:
					}

					socket.SetWriteDeadline(writeEndTime)
					n, err := socket.Write(payload[i:])

					if err == nil {
						if v := self.log.V(2); v.Enabled() {
							v.Infof("[f%d]udp forward %d\n", sendIter, n)
						}
					} else {
						if v := self.log.V(1); v.Enabled() {
							v.Infof("[f%d]udp forward %d error = %s", sendIter, n, err)
						}
					}

					if 0 < n {
						self.UpdateLastActivityTime()

						j := i
						i += n
						if v := self.log.V(2); v.Enabled() {
							v.Infof("[f%d]udp forward %d/%d -> %d/%d +%d\n", sendIter, j, len(payload), i, len(payload), n)
						}
					}

					if err != nil {
						if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
							MessagePoolReturn(writePayload.ipPacket)
							return
						} else {
							// some other error
							MessagePoolReturn(writePayload.ipPacket)
							return
						}
					}
				}
				MessagePoolReturn(writePayload.ipPacket)
			}
		}
	}, self.cancel)

	if self.socketReadPoller != nil && self.socketReadPoller.register(self, socket) {
		defer self.socketReadPoller.unregister(self)
	} else {
		readPackets := newFlowQueue[[]byte](self.udpBufferSettings.SequenceBufferSize)
		go HandleError(func() {
			defer self.cancel()
			queued := readPackets.head()

			defer func() {
				for {
					select {
					case packet, ok := <-queued.out():
						if !ok {
							if queued.advance() {
								continue
							}
							return
						}
						self.receivePacket(packet)
					}
				}
			}()

			for {
				select {
				case <-self.ctx.Done():
					return
				case packet, ok := <-queued.out():
					if !ok {
						if queued.advance() {
							continue
						}
						return
					}
					self.receivePacket(packet)
				}
			}
		}, self.cancel)

		go HandleError(func() {
			defer func() {
				self.cancel()
				readPackets.close()
			}()

			buffer := make([]byte, self.udpBufferSettings.ReadBufferByteCount)

			for forwardIter := uint64(0); ; forwardIter += 1 {
				select {
				case <-self.ctx.Done():
					return
				default:
				}

				readTimeout := time.Now().Add(self.udpBufferSettings.ReadTimeout)
				socket.SetReadDeadline(readTimeout)
				n, err := socket.Read(buffer)

				if err != nil {
					if v := self.log.V(1); v.Enabled() {
						v.Infof("[f%d]udp receive err = %s\n", forwardIter, err)
					}
				}

				if 0 < n {
					self.UpdateLastActivityTime()

					packets, packetsErr := self.DataPackets(buffer, n, self.udpBufferSettings.Mtu)
					if packetsErr != nil {
						self.log.Infof("[f%d]udp receive packets error = %s\n", forwardIter, packetsErr)
						return
					}
					if 1 < len(packets) {
						if v := self.log.V(2); v.Enabled() {
							v.Infof("[f%d]udp receive segemented packets = %d\n", forwardIter, len(packets))
						}
					}
					for _, packet := range packets {
						if v := self.log.V(1); v.Enabled() {
							v.Infof("[f%d]udp receive %d\n", forwardIter, len(packet))
						}
						if !readPackets.offer(packet) {
							select {
							case <-self.ctx.Done():
								MessagePoolReturn(packet)
							case readPackets.in() <- packet:
							}
						}
					}
				}

				if err != nil {
					if err == io.EOF {
						return
					} else if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
						if v := self.log.V(1); v.Enabled() {
							v.Infof("[f%d]timeout\n", forwardIter)
						}
						return
					} else {
						// some other error
						return
					}
				}
			}
		}, self.cancel)
	}

	// reusable idle timer: this send loop wakes per datagram, so a per-iteration
	// time.After allocated a timer per packet (a dominant alloc in the udp
	// egress profile). reuse one timer across iterations instead.
	idleTimer := time.NewTimer(0)
	defer idleTimer.Stop()

	for sendIter := uint64(0); ; sendIter += 1 {
		checkpointId := self.idleCondition.Checkpoint()
		idleTimer.Reset(self.udpBufferSettings.IdleTimeout)
		select {
		case <-self.ctx.Done():
			return
		case sendItem, ok := <-items.out():
			if !ok {
				if items.advance() {
					continue
				}
				return
			}
			payload := sendItem.udp.payload

			if 0 < len(payload) {
				writePayload := writePayload{
					payload:  payload,
					sendIter: sendIter,
					ipPacket: sendItem.ipPacket,
				}
				if !writePayloads.offer(writePayload) {
					select {
					case writePayloads.in() <- writePayload:
					case <-self.ctx.Done():
						MessagePoolReturn(sendItem.ipPacket)
						return
					}
				}
			} else {
				MessagePoolReturn(sendItem.ipPacket)
			}
		case <-idleTimer.C:
			done := false
			func() {
				self.sendMutex.Lock()
				defer self.sendMutex.Unlock()
				if self.idleCondition.Close(checkpointId) {
					// close the sequence
					done = true
				}
			}()
			if done {
				// close the sequence
				return
			}
			// else there pending updates
		}
	}
}

func (self *UdpSequence) Cancel() {
	self.Close()
}

// Close retires the flow exactly once. The shared socket lifecycle owns its
// socket (the readiness registration and the socket must both go), while the
// per-flow Run loop closes the socket it dialed itself.
func (self *UdpSequence) Close() {
	self.closeOnce.Do(func() {
		atomic.AddInt64(&activeConnectionCount, -1)
		self.cancel()
		if self.sharedSocketLifecycle {
			if self.socketReadPoller != nil {
				self.socketReadPoller.unregister(self)
			}
			self.closeSocket(self.sharedSocket)
		}
	})
}

// openSocket dials the flow's upstream socket and applies the flow's
// accounting wrapper. Both the per-flow Run loop and the shared socket
// lifecycle open the same way.
func (self *UdpSequence) openSocket() (net.Conn, error) {
	self.log.V(2).Infof("[init]udp connect\n")
	dialCtx, egressDial := self.egressTarget.dialContext(self.ctx)
	socket, err := dialProviderNatDestination(self.udpBufferSettings.providerDialPolicy, &self.udpBufferSettings.ConnectSettings, self.provideMode,
		dialCtx,
		"udp",
		self.IpPath().DestinationHostPort(),
	)
	if err != nil {
		self.log.V(1).Infof("[init]udp connect error = %s\n", err)
		return nil, err
	}
	// Observe the raw socket before the bandwidth wrapper hides syscall.Conn.
	egressDial.afterConnect(socket)
	// Count the bytes of a direct socket as total traffic; a proxied one is
	// already counted by its dialer.
	socket = trackDirect(socket, self.bw)
	self.UpdateLastActivityTime()
	self.log.V(2).Infof("[init]connect success\n")
	return socket, nil
}

func (self *UdpSequence) closeSocket(socket net.Conn) {
	if socket != nil {
		_ = socket.Close()
	}
}

// startSharedSocket opens the flow's socket before any send item exists and
// registers it with the readiness shards. A dial failure still commits the flow
// to the shared lifecycle (it is canceled, and the send path reports the dial
// error); a socket that cannot be registered instead falls back to the per-flow
// Run loop, which dials its own socket.
func (self *UdpSequence) startSharedSocket() bool {
	socket, err := self.openSocket()
	if err != nil {
		self.sharedSocketErr = err
		self.cancel()
		return true
	}
	// Registration makes the flow visible to the poller, which can close it.
	self.sharedSocket = socket
	if self.socketReadPoller == nil || !self.socketReadPoller.register(self, socket) {
		self.sharedSocket = nil
		self.closeSocket(socket)
		return false
	}
	return true
}

type UdpSendItem struct {
	transferKey TransferKey
	source      TransferPath
	provideMode protocol.ProvideMode
	udp         *parsedUdp
	ipPacket    []byte
}

type StreamState struct {
	source          TransferPath
	provideMode     protocol.ProvideMode
	ipVersion       int
	sourceIp        net.IP
	sourcePort      UDPPort
	destinationIp   net.IP
	destinationPort UDPPort

	userLimited

	// cached immutable ip path for this stream (see IpPath). The stream
	// identity (version, ips, ports) never changes, so it is built once and
	// then read-only.
	ipPath *IpPath

	// reusable backing for the common single-datagram DataPackets result.
	// DataPackets is called from one goroutine and its result is consumed
	// before the next call, so the backing can be reused; fragmented payloads
	// allocate a fresh slice.
	singleDataPacket [1][]byte
}

// IpPath returns the immutable ip path for this stream. The path is built once
// and cached; the stream identity (version, ips, ports) never changes.
func (self *StreamState) IpPath() *IpPath {
	if self.ipPath == nil {
		self.ipPath = &IpPath{
			Version:         self.ipVersion,
			Protocol:        IpProtocolUdp,
			SourceIp:        self.sourceIp,
			SourcePort:      int(self.sourcePort),
			DestinationIp:   self.destinationIp,
			DestinationPort: int(self.destinationPort),
		}
	}
	return self.ipPath
}

// this must only be called from one goroutine
// this is called from the writer only and does not need to syncrhronize with the reader state
func (self *StreamState) DataPackets(payload []byte, n int, mtu int) ([][]byte, error) {
	var headerByteCount int
	switch self.ipVersion {
	case 4:
		headerByteCount = Ipv4HeaderSizeWithoutExtensions + UdpHeaderSize
	case 6:
		headerByteCount = Ipv6HeaderSize + UdpHeaderSize
	}

	if mtu <= headerByteCount {
		return nil, fmt.Errorf("mtu %d is too small for IP+UDP headers (%d bytes)", mtu, headerByteCount)
	}
	packetByteCount := mtu - headerByteCount
	// the IPv6 payload length is 16 bits wide, so a UDP datagram larger than this
	// cannot be represented at all; check it before either packetization branch
	if self.ipVersion == 6 && 0xffff-UdpHeaderSize < n {
		return nil, fmt.Errorf("udp payload of %d bytes exceeds the datagram limit", n)
	}
	if n <= packetByteCount {
		self.singleDataPacket[0] = self.udpPacket(payload[0:n])
		return self.singleDataPacket[:], nil
	}
	// splitting one UDP payload into several independent datagrams would
	// corrupt application framing, so an oversized datagram is fragmented at
	// the ip layer in both families and reassembled by the source stack. The
	// fragment sequence carries the full datagram's udp header and checksum
	// once.
	if self.ipVersion == 6 {
		return fragmentIpv6Packet(self.udpPacket(payload[:n]), mtu)
	}
	if 0xffff-Ipv4HeaderSizeWithoutExtensions-UdpHeaderSize < n {
		return nil, fmt.Errorf("udp payload of %d bytes exceeds the ipv4 packet limit", n)
	}
	return fragmentIpv4Packet(self.udpPacket(payload[:n]), mtu)
}

// builds a udp packet from the stream destination to the stream source
// into a single pool buffer
func (self *StreamState) udpPacket(payload []byte) []byte {
	var ipHeaderByteCount int
	switch self.ipVersion {
	case 4:
		ipHeaderByteCount = Ipv4HeaderSizeWithoutExtensions
	case 6:
		ipHeaderByteCount = Ipv6HeaderSize
	}

	packet := MessagePoolGet(ipHeaderByteCount + UdpHeaderSize + len(payload))
	switch self.ipVersion {
	case 4:
		writeIpv4Header(packet, ipProtocolNumberUdp, self.destinationIp, self.sourceIp)
	case 6:
		writeIpv6Header(packet, ipProtocolNumberUdp, self.destinationIp, self.sourceIp)
	}

	udp := packet[ipHeaderByteCount:]
	binary.BigEndian.PutUint16(udp[0:2], uint16(self.destinationPort))
	binary.BigEndian.PutUint16(udp[2:4], uint16(self.sourcePort))
	binary.BigEndian.PutUint16(udp[4:6], uint16(UdpHeaderSize+len(payload)))
	udp[6] = 0
	udp[7] = 0
	copy(udp[UdpHeaderSize:], payload)
	checksum := transportChecksum(ipProtocolNumberUdp, self.destinationIp, self.sourceIp, udp)
	if checksum == 0 {
		checksum = 0xffff
	}
	binary.BigEndian.PutUint16(udp[6:8], checksum)
	return packet
}

func writeTcpHeader(tcp []byte, sourcePort, destinationPort uint16, seq, ackNumber uint32, flags uint8, windowSize uint16, options []byte) {
	binary.BigEndian.PutUint16(tcp[0:2], sourcePort)
	binary.BigEndian.PutUint16(tcp[2:4], destinationPort)
	binary.BigEndian.PutUint32(tcp[4:8], seq)
	binary.BigEndian.PutUint32(tcp[8:12], ackNumber)
	headerWordCount := 5 + (len(options)+3)/4
	tcp[12] = uint8(headerWordCount << 4)
	tcp[13] = flags
	binary.BigEndian.PutUint16(tcp[14:16], windowSize)
	tcp[16] = 0
	tcp[17] = 0
	tcp[18] = 0
	tcp[19] = 0
	copy(tcp[20:], options)
}

type TcpBufferSettings struct {
	// the owning nat's provider-local slot (ip_security_nat_dial.go)
	providerDialPolicy *providerNatDialPolicy

	// nil resolves to the local user nat `Log`
	Log Logger
	// Shadow observes the socket default; mirror applies the first SYN's
	// TTL/hop limit. Native (including the zero value) leaves sockets untouched.
	EgressTtlMode EgressTtlMode
	// ConnectTimeout     time.Duration
	ReadTimeout        time.Duration
	WriteTimeout       time.Duration
	AckCompressTimeout time.Duration
	// ReadPollTimeout time.Duration
	// WritePollTimeout time.Duration
	IdleTimeout         time.Duration
	ScaleDownTimeout    time.Duration
	ReadBufferByteCount int
	SequenceBufferSize  int
	Mtu                 int
	// the window size is the max amount of packet data in memory for each sequence
	// `WindowSize / 2^WindowScale` must fit in uint16
	// see https://datatracker.ietf.org/doc/html/rfc1323#page-8
	WindowScale uint32
	// the minimum window size after backpressure-driven contraction
	MinWindowSize uint32
	// the initial window after the literal, unscaled SYN handshake window
	InitialWindowSize uint32
	// `MaxWindowSize` should be a power of 2 multiple of `MinWindowSize`
	MaxWindowSize uint32
	// the number of open sockets per user
	// uses an lru cleanup where new sockets over the limit close old sockets
	UserLimit int

	// EnableSyntheticSpeed terminates TCP flows to the benchmark ranges
	// 198.18.0.0/15 (RFC 2544) and 2001:2::/48 (RFC 5180) at an in-memory
	// synthetic speed server (ip_synthetic_speed.go). False refuses those
	// flows. They are never dialed either way.
	EnableSyntheticSpeed bool

	// test hook: invoked on the sequence just before tcpSend hands off sendItem
	beforeSequenceSendForTest func(*TcpSequence)

	ConnectSettings
}

type Tcp4Buffer struct {
	TcpBuffer[BufferId4]
}

func NewTcp4Buffer(ctx context.Context, receiveCallback ReceivePacketFunction,
	tcpBufferSettings *TcpBufferSettings, bw *ProxyBandwidth) *Tcp4Buffer {
	return &Tcp4Buffer{
		TcpBuffer: *newTcpBuffer[BufferId4](ctx, receiveCallback, tcpBufferSettings, bw),
	}
}

func (self *Tcp4Buffer) send(source TransferPath, provideMode protocol.ProvideMode,
	tcp *parsedTcp, timeout time.Duration, ipPacket []byte) (bool, error) {
	return self.sendTransferKey(source, TransferKey{}, provideMode, tcp, timeout, ipPacket)
}

// sendTransferKey is send with the reply key of the packet's sender.
func (self *Tcp4Buffer) sendTransferKey(source TransferPath, transferKey TransferKey, provideMode protocol.ProvideMode,
	tcp *parsedTcp, timeout time.Duration, ipPacket []byte) (bool, error) {
	bufferId := NewBufferId4(
		source,
		tcp.sourceIp, int(tcp.sourcePort),
		tcp.destinationIp, int(tcp.destinationPort),
	)

	return self.tcpSend(
		bufferId,
		tcp.sourceIp,
		tcp.destinationIp,
		source,
		transferKey,
		provideMode,
		4,
		tcp,
		timeout,
		ipPacket,
	)
}

type Tcp6Buffer struct {
	TcpBuffer[BufferId6]
}

func NewTcp6Buffer(ctx context.Context, receiveCallback ReceivePacketFunction,
	tcpBufferSettings *TcpBufferSettings, bw *ProxyBandwidth) *Tcp6Buffer {
	return &Tcp6Buffer{
		TcpBuffer: *newTcpBuffer[BufferId6](ctx, receiveCallback, tcpBufferSettings, bw),
	}
}

func (self *Tcp6Buffer) send(source TransferPath, provideMode protocol.ProvideMode,
	tcp *parsedTcp, timeout time.Duration, ipPacket []byte) (bool, error) {
	return self.sendTransferKey(source, TransferKey{}, provideMode, tcp, timeout, ipPacket)
}

// sendTransferKey is send with the reply key of the packet's sender.
func (self *Tcp6Buffer) sendTransferKey(source TransferPath, transferKey TransferKey, provideMode protocol.ProvideMode,
	tcp *parsedTcp, timeout time.Duration, ipPacket []byte) (bool, error) {
	bufferId := NewBufferId6(
		source,
		tcp.sourceIp, int(tcp.sourcePort),
		tcp.destinationIp, int(tcp.destinationPort),
	)

	return self.tcpSend(
		bufferId,
		tcp.sourceIp,
		tcp.destinationIp,
		source,
		transferKey,
		provideMode,
		6,
		tcp,
		timeout,
		ipPacket,
	)
}

type TcpBuffer[BufferId comparable] struct {
	ctx               context.Context
	log               Logger
	receiveCallback   ReceivePacketFunction
	tcpBufferSettings *TcpBufferSettings
	bw                *ProxyBandwidth
	// when set, replaces receiveCallback and also gets the flow's reply key
	receiveTransferCallback receiveTransferPacketFunction
	// the owning NAT's egress diagnostics, handed to each sequence; nil leaves
	// egress realism at its zero value
	egressRealism *egressRealismCounters
	// the owning nat's tcp flow counters; nil for a standalone buffer
	flowCounters *natProtocolFlowCounters

	mutex sync.Mutex

	sequences       map[BufferId]*TcpSequence
	sourceSequences map[TransferPath]map[BufferId]*TcpSequence
}

// removeSequenceWithLock retires a TCP sequence before canceling it.
// The identity check makes deferred worker cleanup idempotent.
func (self *TcpBuffer[BufferId]) removeSequenceWithLock(bufferId BufferId, sequence *TcpSequence) {
	if self.sequences[bufferId] != sequence {
		return
	}
	delete(self.sequences, bufferId)
	self.flowCounters.unindexed()
	sourceSequences := self.sourceSequences[sequence.source]
	delete(sourceSequences, bufferId)
	if len(sourceSequences) == 0 {
		delete(self.sourceSequences, sequence.source)
		if self.bw != nil {
			self.bw.Clients.Add(-1)
			self.bw.RemoveSession(sequence.source)
		}
	}
	sequence.Cancel()
}

// CancelSource cancels every flow of one source client and returns how many. It
// only cancels: each sequence's own exit path removes it from the maps.
func (self *TcpBuffer[BufferId]) CancelSource(sourceId Id) int {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	count := 0
	for source, sequences := range self.sourceSequences {
		if source.SourceId != sourceId {
			continue
		}
		for _, sequence := range sequences {
			sequence.Cancel()
			count += 1
		}
	}
	return count
}

func newTcpBuffer[BufferId comparable](
	ctx context.Context,
	receiveCallback ReceivePacketFunction,
	tcpBufferSettings *TcpBufferSettings,
	bw *ProxyBandwidth,
) *TcpBuffer[BufferId] {
	return &TcpBuffer[BufferId]{
		ctx:               ctx,
		log:               loggerOrDefault(tcpBufferSettings.Log),
		receiveCallback:   receiveCallback,
		tcpBufferSettings: tcpBufferSettings,
		bw:                bw,
		sequences:         map[BufferId]*TcpSequence{},
		sourceSequences:   map[TransferPath]map[BufferId]*TcpSequence{},
	}
}

func (self *TcpBuffer[BufferId]) tcpSend(
	bufferId BufferId,
	sourceIp net.IP,
	destinationIp net.IP,
	source TransferPath,
	transferKey TransferKey,
	provideMode protocol.ProvideMode,
	ipVersion int,
	tcp *parsedTcp,
	timeout time.Duration,
	ipPacket []byte,
) (bool, error) {
	initSequence := func() *TcpSequence {
		self.mutex.Lock()
		defer self.mutex.Unlock()

		if sequence, ok := self.sequences[bufferId]; ok {
			if tcp.rst {
				sequence.Cancel()
				delete(self.sequences, bufferId)
				self.flowCounters.unindexed()
				sourceSequences := self.sourceSequences[sequence.source]
				delete(sourceSequences, bufferId)
				if 0 == len(sourceSequences) {
					delete(self.sourceSequences, sequence.source)
					if self.bw != nil {
						self.bw.Clients.Add(-1)
						self.bw.RemoveSession(sequence.source)
					}
				}
				MessagePoolReturn(ipPacket)
				return nil
			}
			return sequence
		}

		if !tcp.syn {
			MessagePoolReturn(ipPacket)
			if v := self.log.V(2); v.Enabled() {
				v.Infof("[lnr]tcp drop no syn (%s)\n", tcp.flagsString())
			}
			return nil
		}

		if 0 < self.tcpBufferSettings.UserLimit {
			if sourceSequences := self.sourceSequences[source]; self.tcpBufferSettings.UserLimit <= len(sourceSequences) {
				applyLruMapLimit(sourceSequences, self.tcpBufferSettings.UserLimit-1, func(bufferId BufferId, sequence *TcpSequence) bool {
					if v := self.log.V(1); v.Enabled() {
						v.Infof(
							"[lnr]tcp limit source %s->%s\n",
							source,
							net.JoinHostPort(
								sequence.destinationIp.String(),
								strconv.Itoa(int(sequence.destinationPort)),
							),
						)
					}
					self.flowCounters.flowLimitEvicted()
					self.removeSequenceWithLock(bufferId, sequence)
					return true
				})
			}
		}

		sourceIpCopy := make(net.IP, len(sourceIp))
		copy(sourceIpCopy, sourceIp)

		destinationIpCopy := make(net.IP, len(destinationIp))
		copy(destinationIpCopy, destinationIp)

		sequence := NewTcpSequence(
			self.ctx,
			self.receiveCallback,
			source,
			provideMode,
			ipVersion,
			sourceIpCopy,
			tcp.sourcePort,
			destinationIpCopy,
			tcp.destinationPort,
			self.tcpBufferSettings,
		)
		sequence.receiveTransferCallback = self.receiveTransferCallback
		sequence.replyKey.update(transferKey)
		sequence.bw = self.bw
		sequence.egressRealism = self.egressRealism
		self.sequences[bufferId] = sequence
		self.flowCounters.indexed()
		sourceEntries, ok := self.sourceSequences[source]
		if !ok {
			sourceEntries = map[BufferId]*TcpSequence{}
			self.sourceSequences[source] = sourceEntries
			if self.bw != nil {
				self.bw.Clients.Add(1)
				self.bw.AddSession(source, time.Now())
			}
		}
		sourceEntries[bufferId] = sequence
		go HandleError(func() {
			defer func() {
				self.mutex.Lock()
				defer self.mutex.Unlock()
				sequence.Close()
				if sequence == self.sequences[bufferId] {
					delete(self.sequences, bufferId)
					self.flowCounters.unindexed()
					sourceSequences := self.sourceSequences[sequence.source]
					delete(sourceSequences, bufferId)
					if 0 == len(sourceSequences) {
						delete(self.sourceSequences, sequence.source)
						if self.bw != nil {
							self.bw.Clients.Add(-1)
							self.bw.RemoveSession(sequence.source)
						}
					}
				}
			}()
			sequence.Run()
		})
		return sequence
	}
	sendItem := &TcpSendItem{
		transferKey: transferKey,
		provideMode: provideMode,
		tcp:         tcp,
		ipPacket:    ipPacket,
	}
	if sequence := initSequence(); sequence == nil {
		// initSequence already returns ipPacket to the pool itself on both
		// of its nil-returning paths (RST-cancel, non-SYN drop) — freeing it
		// again here would double-return a possibly still-shared buffer.
		return false, nil
	} else {
		if before := self.tcpBufferSettings.beforeSequenceSendForTest; before != nil {
			before(sequence)
		}
		// send() only enqueues ipPacket into sendItems on success — free it
		// here on every drop path or it leaks on backpressure.
		success, full, err := sequence.sendReportingFull(sendItem, timeout)
		if full {
			self.flowCounters.flowQueueFullDropped()
		}
		if !success {
			MessagePoolReturn(ipPacket)
		}
		return success, err
	}
}

/*
** Important implementation note **
In this implementation, packet flow from the UNAT to the source
is assumed to never require retransmits. The retrasmit logic
is not implemented.
This is a safe assumption when moving packets from local raw socket
to the UNAT via `transfer`, which is lossless and in-order.
*/
type TcpSequence struct {
	ctx    context.Context
	cancel context.CancelFunc
	log    Logger

	receiveCallback ReceivePacketFunction

	tcpBufferSettings *TcpBufferSettings
	// immutable after the first SYN, before the sequence dials
	egressRealism *egressRealismCounters
	egressTarget  providerEgressTarget
	// bw, when set, is credited with the bytes of the socket this sequence dials.
	bw *ProxyBandwidth

	sendMutex sync.Mutex
	sendItems *flowQueue[*TcpSendItem]

	idleCondition *IdleCondition

	receiveTransferCallback receiveTransferPacketFunction
	replyKey                flowReplyKey

	returnState tcpReturnState

	ConnectionState
}

func NewTcpSequence(ctx context.Context, receiveCallback ReceivePacketFunction,
	source TransferPath,
	provideMode protocol.ProvideMode,
	ipVersion int,
	sourceIp net.IP, sourcePort TCPPort,
	destinationIp net.IP, destinationPort TCPPort,
	tcpBufferSettings *TcpBufferSettings) *TcpSequence {
	cancelCtx, cancel := context.WithCancel(ctx)

	initialWindowSize := tcpBufferSettings.InitialWindowSize
	if initialWindowSize == 0 {
		initialWindowSize = tcpBufferSettings.MinWindowSize
	}
	initialWindowSize = min(
		max(initialWindowSize, tcpBufferSettings.MinWindowSize),
		tcpBufferSettings.MaxWindowSize,
	)
	timestampOffset := mathrand.Uint32()

	// e2e-pqe merge: upstream now inlines ConnectionState in the struct below
	// (window settings preserved there); keep the fork's `sequence :=` form so
	// the active-connection accounting tail still works.
	sequence := &TcpSequence{
		ctx:               cancelCtx,
		cancel:            cancel,
		log:               loggerOrDefault(tcpBufferSettings.Log),
		receiveCallback:   receiveCallback,
		tcpBufferSettings: tcpBufferSettings,
		sendItems:         newFlowQueue[*TcpSendItem](tcpBufferSettings.SequenceBufferSize),
		idleCondition:     NewIdleCondition(),
		ConnectionState: ConnectionState{
			source:          source,
			provideMode:     provideMode,
			ipVersion:       ipVersion,
			sourceIp:        sourceIp,
			sourcePort:      sourcePort,
			destinationIp:   destinationIp,
			destinationPort: destinationPort,
			// The SYN advertises the protocol's literal 16-bit ceiling. The first
			// post-handshake ACK can immediately advertise this larger scaled
			// warmup window instead of spending several RTTs doubling from 4 KiB.
			enableWindowScale: false,
			windowSize:        initialWindowSize,
			windowScale:       0,
			timestampOffset:   timestampOffset,

			userLimited: userLimited{
				lastActivityTime: time.Now(),
			},
		},
	}
	atomic.AddInt64(&activeConnectionCount, 1)
	return sequence
}

func (self *TcpSequence) send(sendItem *TcpSendItem, timeout time.Duration) (bool, error) {
	accepted, _, err := self.sendReportingFull(sendItem, timeout)
	return accepted, err
}

// sendReportingFull enqueues sendItem into the flow's send queue. full is true
// only when the flow is open and its queue could not accept the item within
// timeout.
func (self *TcpSequence) sendReportingFull(sendItem *TcpSendItem, timeout time.Duration) (bool, bool, error) {
	self.replyKey.update(sendItem.transferKey)
	self.sendMutex.Lock()
	defer self.sendMutex.Unlock()

	select {
	case <-self.ctx.Done():
		return false, false, errors.New("Done.")
	default:
	}

	if !self.idleCondition.UpdateOpen() {
		return false, false, nil
	}
	defer self.idleCondition.UpdateClose()

	select {
	case <-self.ctx.Done():
		return false, false, errors.New("Done.")
	default:
	}

	if self.sendItems.offer(sendItem) {
		return true, false, nil
	}

	if timeout < 0 {
		select {
		case <-self.ctx.Done():
			return false, false, errors.New("Done.")
		case self.sendItems.in() <- sendItem:
			return true, false, nil
		}
	} else if timeout == 0 {
		select {
		case <-self.ctx.Done():
			return false, false, errors.New("Done.")
		default:
			return false, true, nil
		}
	} else {
		select {
		case <-self.ctx.Done():
			return false, false, errors.New("Done.")
		case self.sendItems.in() <- sendItem:
			return true, false, nil
		case <-time.After(timeout):
			return false, true, nil
		}
	}
}

func (self *TcpSequence) Run() {
	type writePayload struct {
		sendIter uint64
		payload  []byte
		ipPacket []byte
	}
	var writePayloads *flowQueue[writePayload]
	// this goroutine's place in the send queue
	items := self.sendItems.head()

	defer func() {
		atomic.AddInt64(&activeConnectionCount, -1)
		self.cancel()

		func() {
			self.sendMutex.Lock()
			defer self.sendMutex.Unlock()
			self.sendItems.close()
		}()

		// drain the channel
		func() {
			for {
				select {
				case sendItem, ok := <-items.out():
					if !ok {
						if items.advance() {
							continue
						}
						return
					}
					MessagePoolReturn(sendItem.ipPacket)
				default:
					return
				}
			}
		}()

		// drain write payloads after the main send loop exits
		if writePayloads != nil {
			queued := writePayloads.head()
			for {
				select {
				case p, ok := <-queued.out():
					if !ok {
						if queued.advance() {
							continue
						}
						return
					}
					MessagePoolReturn(p.ipPacket)
				default:
					return
				}
			}
		}
	}()

	// note receive is called from multiple goroutines
	// tcp packets with ack may be reordered due to being written in parallel
	receive := func(packet []byte) {
		self.replyKey.deliver(nil, self.receiveTransferCallback, self.receiveCallback, self.source, self.provideMode, self.IpPath(), packet)
		MessagePoolReturn(packet)
	}
	// This TCP never resends, so a refused packet is offered again until the
	// flow ends. That blocks, so only the flow's own senders use it, never this
	// loop, which must keep reading the source to end an idle flow.
	var retainedCtx context.Context = tcpReturnContext{self.ctx, self}
	receiveRetained := func(packet []byte) {
		self.replyKey.deliver(retainedCtx, self.receiveTransferCallback, self.receiveCallback, self.source, self.provideMode, self.IpPath(), packet)
		MessagePoolReturn(packet)
	}

	// f, _ := tcpConn.File()
	// fd := SocketHandle(f.Fd())
	// syscall.SetsockoptInt(fd, syscall.IPPROTO_IP, syscall.IP_MTU, self.tcpBufferSettings.Mtu)

	var packet []byte
	var packetErr error
	for syn := false; !syn; {
		checkpointId := self.idleCondition.Checkpoint()
		select {
		case <-self.ctx.Done():
			return
		case sendItem, ok := <-items.out():
			if !ok {
				if items.advance() {
					continue
				}
				return
			}
			self.log.V(2).Infof("[init]send(%d)\n", len(sendItem.tcp.payload))
			// the first packet must be a syn
			if sendItem.tcp.syn {
				self.log.V(2).Infof("[init]SYN\n")

				func() {
					self.mutex.Lock()
					defer self.mutex.Unlock()

					self.egressTarget = newProviderEgressTarget(
						self.tcpBufferSettings.EgressTtlMode, sendItem.tcp.ttl, ipProtocolNumberTcp, self.egressRealism,
					)
					// sendSeq is the next expected sequence number
					// SYN and FIN consume one
					self.sendSeq = sendItem.tcp.seq + 1
					// start the send seq at send seq
					// this is arbitrary, and since there is no transport security risk back to sender is fine
					self.receiveSeq = sendItem.tcp.seq
					self.receiveSeqAck = sendItem.tcp.seq

					self.enableWindowScale = sendItem.tcp.enableWindowScale
					self.receiveWindowScale = sendItem.tcp.windowScale
					self.receiveWindowSize = uint32(sendItem.tcp.windowSize) << self.receiveWindowScale
					self.enableTimestamp = sendItem.tcp.enableTimestamp
					self.timestampRecent = sendItem.tcp.timestampValue
					if sendItem.tcp.enableMss {
						self.peerMss = sendItem.tcp.mss
					}
					if self.enableWindowScale {
						// compute the window scale to fit the window size in uint16
						bits := math.Log2(float64(self.tcpBufferSettings.MaxWindowSize) / float64(math.MaxUint16))
						if 0 <= bits {
							self.windowScale = uint32(math.Ceil(bits))
						} else {
							self.windowScale = 0
						}
					} else {
						// turn off window scale for send
						self.windowScale = 0
					}
					self.log.V(2).Infof("[init]window=%d/%d, receive=%d/%d\n", self.windowSize, self.windowScale, self.receiveWindowSize, self.receiveWindowScale)

					packet, packetErr = self.SynAck(self.tcpBufferSettings.Mtu)
					self.receiveSeq += 1
				}()

				syn = true
			} else {
				// an ACK here could be for a previous FIN
				self.log.V(2).Infof("[init]waiting for SYN (%s)\n", tcpFlagsString(sendItem.tcp))
			}
			MessagePoolReturn(sendItem.ipPacket)
		case <-time.After(self.tcpBufferSettings.ConnectTimeout):
			if self.idleCondition.Close(checkpointId) {
				// close the sequence
				self.log.V(2).Infof("[init]connect timeout\n")
				return
			}
			// else there pending updates
		}
	}

	if packetErr != nil {
		// SynAck failed (e.g. an MTU too small for the headers). Log it —
		// the client will retry its SYN on its own timeout, but a silent
		// return here leaves no trace.
		self.log.V(1).Infof("[init]synack error = %s\n", packetErr)
		return
	}

	// connect to upstream before sending the syn+ack
	self.log.V(2).Infof("[init]tcp connect\n")
	var socket net.Conn
	var err error
	var egressDial *providerEgressDial
	dialStart := time.Now()
	if isSyntheticSpeedIp(self.IpPath().DestinationIp) {
		// The speed test address is answered in memory, or refused. It is never
		// dialed: on a host the range can be a local proxy's fake-ip space.
		if self.tcpBufferSettings.EnableSyntheticSpeed {
			socket = newSyntheticSpeedConn()
		} else {
			err = errSyntheticSpeedDisabled
		}
	} else {
		var dialCtx context.Context
		dialCtx, egressDial = self.egressTarget.dialContext(self.ctx)
		socket, err = dialProviderNatDestination(self.tcpBufferSettings.providerDialPolicy, &self.tcpBufferSettings.ConnectSettings, self.provideMode,
			dialCtx,
			"tcp",
			self.IpPath().DestinationHostPort(),
		)
	}
	if err != nil {
		self.log.V(1).Infof("[init]tcp connect error = %s\n", errText(err))
		// The source has not seen our synthetic syn-ack yet. Abandoning the
		// sequence silently leaves it retransmitting the syn in backoff, so
		// answer it instead (classifyDialFailure says what and when). A parent
		// cancellation is teardown, not an upstream refusal, and must not
		// generate new output.
		MessagePoolReturn(packet)
		if self.ctx.Err() == nil {
			switch action, signal := classifyDialFailure(self.IpPath(), err, time.Since(dialStart)); action {
			case dialFailureRst:
				var rstPacket []byte
				var rstErr error
				func() {
					self.mutex.Lock()
					defer self.mutex.Unlock()
					rstPacket, rstErr = self.RstAck()
				}()
				if rstErr == nil {
					receive(rstPacket)
				}
			case dialFailureUnreachable:
				receive(MessagePoolCopy(signal))
			}
		}
		return
	}
	self.UpdateLastActivityTime()
	self.log.V(2).Infof("[init]connect success\n")

	defer socket.Close()
	egressDial.afterConnect(socket)
	if tcpConn, ok := socket.(*net.TCPConn); ok {
		tcpConn.SetKeepAlive(true)
		tcpConn.SetNoDelay(true)
		// tcpConn.SetReadBuffer(int(self.tcpBufferSettings.MaxWindowSize))
		// tcpConn.SetWriteBuffer(int(self.tcpBufferSettings.MaxWindowSize))
	}
	// Count the bytes of a direct socket as total traffic. This comes after the
	// *net.TCPConn options above, which need the unwrapped socket; a proxied
	// socket is already counted by its dialer.
	socket = trackDirect(socket, self.bw)

	synAckPacket := packet

	// Set before the upload side cancels the flow (the source's FIN, or a failed
	// or timed out write to the origin). The source is then still owed what is
	// queued and the reset. A flow ended from outside owes it nothing.
	var closeOwed atomic.Bool

	/*
		if v, ok := socket.(*net.TCPConn); ok {
			if err := v.SetWriteBuffer(int(self.windowSize)); err != nil {
				self.log.Infof("[init]could not set write buffer = %d\n", self.windowSize)
			}
			// if err := v.SetReadBuffer(int(self.receiveWindowSize)); err != nil {
			// 	self.log.Infof("[init]could not set read buffer = %d\n", self.receiveWindowSize)
			// }
		}
	*/

	receiveAckCond := sync.NewCond(&self.mutex)
	ackCond := sync.NewCond(&self.mutex)
	// runs after the cancel below
	defer self.resetLostReturns()
	defer func() {
		// cancel before waking the waiters. One that sees a live flow waits
		// again, and nothing would wake it a second time.
		self.cancel()

		self.mutex.Lock()
		defer self.mutex.Unlock()

		receiveAckCond.Broadcast()
		ackCond.Broadcast()
	}()

	var ackedSendSeq uint32
	func() {
		self.mutex.Lock()
		defer self.mutex.Unlock()

		ackedSendSeq = self.sendSeq
	}()

	// pipelines

	writePayloads = newFlowQueue[writePayload](self.tcpBufferSettings.SequenceBufferSize)
	go HandleError(func() {
		defer self.cancel()
		queued := writePayloads.head()

		// on exit, return any buffers still queued so they aren't leaked from
		// the message pool (mirrors the readPackets drain below)
		defer func() {
			for {
				select {
				case writePayload, ok := <-queued.out():
					if !ok {
						if queued.advance() {
							continue
						}
						return
					}
					MessagePoolReturn(writePayload.ipPacket)
				default:
					return
				}
			}
		}()
		// runs before the drain and the cancel above
		defer func() {
			if self.ctx.Err() == nil {
				closeOwed.Store(true)
			}
		}()

		for {
			select {
			case <-self.ctx.Done():
				return
			case writePayload, ok := <-queued.out():
				if !ok {
					if queued.advance() {
						continue
					}
					return
				}
				payload := writePayload.payload
				sendIter := writePayload.sendIter
				writeEndTime := time.Now().Add(self.tcpBufferSettings.WriteTimeout)
				for i := 0; i < len(payload); {
					select {
					case <-self.ctx.Done():
						MessagePoolReturn(writePayload.ipPacket)
						return
					default:
					}

					socket.SetWriteDeadline(writeEndTime)
					n, err := socket.Write(payload[i:])

					if err == nil {
						if v := self.log.V(2); v.Enabled() {
							v.Infof("[f%d]tcp forward %d\n", sendIter, n)
						}
					} else {
						if v := self.log.V(1); v.Enabled() {
							v.Infof("[f%d]tcp forward %d error = %s\n", sendIter, n, errText(err))
						}
					}

					if 0 < n {
						// func() {
						// 	self.mutex.Lock()
						// 	defer self.mutex.Unlock()

						// 	self.sendSeq += uint32(n)
						// 	ackCond.Broadcast()
						// }()

						self.UpdateLastActivityTime()

						j := i
						i += n
						if v := self.log.V(2); v.Enabled() {
							v.Infof("[f%d]tcp forward %d/%d -> %d/%d +%d\n", sendIter, j, len(payload), i, len(payload), n)
						}
					}

					if err != nil {
						if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
							MessagePoolReturn(writePayload.ipPacket)
							return
						} else {
							// some other error
							MessagePoolReturn(writePayload.ipPacket)
							return
						}
					}
				}
				MessagePoolReturn(writePayload.ipPacket)
			}
		}
	}, self.cancel)

	readPackets := newFlowQueue[[]byte](self.tcpBufferSettings.SequenceBufferSize)
	// the syn+ack goes first through the flow's sender, which retries it
	self.log.V(2).Infof("[init]receive SYN+ACK\n")
	go HandleError(func() {
		defer self.cancel()
		queued := readPackets.head()

		// What an owed close still holds gets one attempt a packet, and after a
		// write timeout in all the rest is dropped: a source that takes nothing
		// must not keep the flow's buffers for a timeout each.
		var owedEndTime time.Time
		sendQueued := func(packet []byte) {
			if self.ctx.Err() == nil {
				receiveRetained(packet)
				return
			}
			if !closeOwed.Load() {
				MessagePoolReturn(packet)
				return
			}
			if owedEndTime.IsZero() {
				owedEndTime = time.Now().Add(self.tcpBufferSettings.WriteTimeout)
			} else if !time.Now().Before(owedEndTime) {
				MessagePoolReturn(packet)
				return
			}
			deadlineCtx, cancel := context.WithDeadline(context.Background(), owedEndTime)
			self.replyKey.deliver(oneShotReturnContext{deadlineCtx}, self.receiveTransferCallback, self.receiveCallback, self.source, self.provideMode, self.IpPath(), packet)
			cancel()
			MessagePoolReturn(packet)
		}

		defer func() {
			for {
				select {
				case packet, ok := <-queued.out():
					if !ok {
						if queued.advance() {
							continue
						}
						return
					}
					sendQueued(packet)
				}
			}
		}()

		sendQueued(synAckPacket)
		for {
			select {
			case <-self.ctx.Done():
				return
			case packet, ok := <-queued.out():
				if !ok {
					if queued.advance() {
						continue
					}
					return
				}
				sendQueued(packet)
			}
		}
	}, self.cancel)

	go HandleError(func() {
		fin := false
		defer func() {
			// The sender cancels, once it has delivered what is queued.
			// Canceling here would give a refused packet no retry. A flow that
			// was canceled from outside gets no new reset.
			if !fin && (self.ctx.Err() == nil || closeOwed.Load()) {
				var packet []byte
				var err error
				func() {
					self.mutex.Lock()
					defer self.mutex.Unlock()

					packet, err = self.RstAck()
				}()
				if err == nil {
					if !readPackets.offer(packet) {
						readPackets.in() <- packet
					}
				}
			}

			readPackets.close()
		}()

		buffer := make([]byte, self.tcpBufferSettings.ReadBufferByteCount)

		for forwardIter := uint64(0); ; forwardIter += 1 {
			select {
			case <-self.ctx.Done():
				return
			default:
			}

			readTimeout := time.Now().Add(self.tcpBufferSettings.ReadTimeout)
			socket.SetReadDeadline(readTimeout)

			n, err := socket.Read(buffer)

			if err != nil {
				if v := self.log.V(1); v.Enabled() {
					v.Infof("[f%d]tcp receive error = %s\n", forwardIter, errText(err))
				}
			}

			if 0 < n {
				self.UpdateLastActivityTime()

				// since the transfer from local to remove is lossless and preserves order,
				// do not worry about retransmits
				var packets [][]byte
				var packetsErr error
				func() {
					self.mutex.Lock()
					defer self.mutex.Unlock()

					select {
					case <-self.ctx.Done():
						return
					default:
					}

					for uint32(self.receiveWindowSize) < self.receiveSeq-self.receiveSeqAck+uint32(n) {
						if v := self.log.V(2); v.Enabled() {
							v.Infof("[f%d]tcp receive window wait\n", forwardIter)
						}
						receiveAckCond.Wait()
						select {
						case <-self.ctx.Done():
							return
						default:
						}
					}

					packets, packetsErr = self.DataPackets(buffer, n, self.tcpBufferSettings.Mtu)
					if packetsErr != nil {
						self.log.Infof("[f%d]tcp receive packets error = %s\n", forwardIter, packetsErr)
						return
					}

					if 1 < len(packets) {
						if v := self.log.V(2); v.Enabled() {
							v.Infof("[f%d]tcp receive segmented packets %d\n", forwardIter, len(packets))
						}
					}
					if v := self.log.V(2); v.Enabled() {
						v.Infof("[f%d]tcp receive %d %d %d\n", forwardIter, n, len(packets), self.receiveSeq)
					}

					self.receiveSeq += uint32(n)

					ackedSendSeq = self.sendSeq
				}()
				if packets == nil {
					return
				}

				select {
				case <-self.ctx.Done():
					return
				default:
				}

				for _, packet := range packets {
					if !readPackets.offer(packet) {
						select {
						case <-self.ctx.Done():
							MessagePoolReturn(packet)
						case readPackets.in() <- packet:
						}
					}
				}
			}

			if err != nil {
				if err == io.EOF {
					// closed (FIN)
					// propagate the FIN and close the sequence
					self.log.V(2).Infof("[final]FIN\n")
					var finPacket []byte
					var finErr error
					func() {
						self.mutex.Lock()
						defer self.mutex.Unlock()

						finPacket, finErr = self.FinAck()
						self.receiveSeq += 1
					}()
					if finErr == nil {
						if !readPackets.offer(finPacket) {
							select {
							case <-self.ctx.Done():
								MessagePoolReturn(finPacket)
							case readPackets.in() <- finPacket:
								fin = true
							}
						} else {
							fin = true
						}
					}
					return
				} else if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
					if v := self.log.V(2); v.Enabled() {
						v.Infof("[f%d]timeout\n", forwardIter)
					}
					return
				} else {
					// some other error
					return
				}
			}
		}
	}, self.cancel)

	go HandleError(func() {
		defer self.cancel()

		for {
			select {
			case <-self.ctx.Done():
				return
			default:
			}

			var packet []byte
			func() {
				self.mutex.Lock()
				defer self.mutex.Unlock()

				select {
				case <-self.ctx.Done():
					return
				default:
				}

				for self.sendSeq == ackedSendSeq {
					ackCond.Wait()
					select {
					case <-self.ctx.Done():
						return
					default:
					}
				}

				var err error
				packet, err = self.PureAck()
				if err != nil {
					self.log.Infof("[r]ack err = %s\n", err)
				}
				ackedSendSeq = self.sendSeq
			}()
			if packet == nil {
				return
			}

			select {
			case <-self.ctx.Done():
				return
			default:
			}

			receiveRetained(packet)

			if 0 < self.tcpBufferSettings.AckCompressTimeout {
				select {
				case <-time.After(self.tcpBufferSettings.AckCompressTimeout):
				case <-self.ctx.Done():
					return
				}
			}
		}
	}, self.cancel)

	// window scaling depends on `nonBlockingByteCount` and `blockingByteCount` per `self.windowSize`
	nonBlockingByteCount := uint32(0)
	blockingByteCount := uint32(0)
	lastActivityTime := time.Now()
	fin := false
	for sendIter := uint64(0); !fin; sendIter += 1 {
		checkpointId := self.idleCondition.Checkpoint()
		select {
		case <-self.ctx.Done():
			return
		case sendItem, ok := <-items.out():
			if !ok {
				if items.advance() {
					continue
				}
				return
			}
			lastActivityTime = time.Now()
			if self.log.V(2).Enabled() {
				if "ACK" != tcpFlagsString(sendItem.tcp) {
					self.log.Infof("[r%d]receive(%d %s)\n", sendIter, len(sendItem.tcp.payload), tcpFlagsString(sendItem.tcp))
				}
			}

			if sendItem.tcp.rst {
				// a RST typically appears for a bad TCP segment
				self.log.V(2).Infof("[r%d]RST\n", sendIter)
				MessagePoolReturn(sendItem.ipPacket)
				return
			}

			drop := false
			var keepAliveAck []byte

			func() {
				self.mutex.Lock()
				defer self.mutex.Unlock()

				if self.sendSeq != sendItem.tcp.seq || sendItem.tcp.syn {
					// A keepalive is an empty segment one sequence number behind
					// the source's next, and RFC 9293 3.10.7.4 answers it. No other
					// empty segment is answered: a source that uploads sends
					// acknowledgements behind its data, and duplicates of ours
					// would read to it as loss.
					if sendItem.tcp.ack && !sendItem.tcp.syn && !sendItem.tcp.fin &&
						len(sendItem.tcp.payload) == 0 && sendItem.tcp.seq == self.sendSeq-1 {
						var err error
						keepAliveAck, err = self.PureAck()
						if err != nil {
							self.log.Infof("[r]keepalive ack err = %s\n", err)
						}
					}
					// a retransmit
					// since the transfer from local to remote is lossless and preserves order,
					// the packet is already pending. Ignore.
					drop = true
				} else if sendItem.tcp.ack {
					// acks are reliably delivered (see above)
					// we do not need to resend receive packets on missing acks
					// note the window size can be be adjusted at any time for the same receive seq number,
					// e.g. ->0 then ->full on receiver full
					// serial number compare: the sequence space wraps at 2^32
					if 0 <= int32(sendItem.tcp.ackNumber-self.receiveSeqAck) {
						self.receiveWindowSize = uint32(sendItem.tcp.windowSize) << self.receiveWindowScale
						self.receiveSeqAck = sendItem.tcp.ackNumber
						self.updateTimestampRecentWithLock(sendItem.tcp)
						receiveAckCond.Broadcast()
					}
				}
			}()

			if keepAliveAck != nil {
				// sent with no lock held
				receive(keepAliveAck)
			}

			if drop {
				MessagePoolReturn(sendItem.ipPacket)
				continue
			}

			if sendItem.tcp.fin {
				self.log.V(2).Infof("[r%d]FIN\n", sendIter)
				func() {
					self.mutex.Lock()
					defer self.mutex.Unlock()

					self.sendSeq += 1
					ackCond.Broadcast()
				}()
			}

			payload := sendItem.tcp.payload
			if 0 < len(payload) {
				writePayload := writePayload{
					payload:  payload,
					sendIter: sendIter,
					ipPacket: sendItem.ipPacket,
				}
				if writePayloads.offer(writePayload) {
					nonBlockingByteCount += uint32(len(payload))
				} else {
					select {
					case writePayloads.in() <- writePayload:
						blockingByteCount += uint32(len(payload))
					case <-self.ctx.Done():
						MessagePoolReturn(sendItem.ipPacket)
						return
					}
				}
				func() {
					self.mutex.Lock()
					defer self.mutex.Unlock()
					if self.windowSize <= blockingByteCount+nonBlockingByteCount {
						if self.windowSize <= nonBlockingByteCount {
							nextWindowSize := min(self.windowSize*2, self.tcpBufferSettings.MaxWindowSize)
							if self.windowSize != nextWindowSize {
								self.log.V(1).Infof("[r%d]increase window size %d -> %d\n", sendIter, self.windowSize, nextWindowSize)
								self.windowSize = nextWindowSize
							}
						} else if self.windowSize/2 <= blockingByteCount {
							nextWindowSize := max(self.windowSize/2, self.tcpBufferSettings.MinWindowSize)
							if self.windowSize != nextWindowSize {
								self.log.V(1).Infof("[r%d]decrease window size %d -> %d\n", sendIter, self.windowSize, nextWindowSize)
								self.windowSize = nextWindowSize
							}
						}
						// reset the stats
						nonBlockingByteCount = uint32(0)
						blockingByteCount = uint32(0)
					}

					self.sendSeq += uint32(len(payload))
					ackCond.Broadcast()
				}()
			} else {
				MessagePoolReturn(sendItem.ipPacket)
			}

			if sendItem.tcp.fin {
				// flush the write channel to propage the FIN and close the sequence
				writePayloads.close()
				fin = true
			}

		case <-time.After(self.tcpBufferSettings.ScaleDownTimeout):
			func() {
				self.mutex.Lock()
				defer self.mutex.Unlock()
				if self.windowSize != self.tcpBufferSettings.MinWindowSize {
					self.log.V(1).Infof("[r%d]idle scale down window size %d -> %d\n", sendIter, self.windowSize, self.tcpBufferSettings.MinWindowSize)
					self.windowSize = self.tcpBufferSettings.MinWindowSize
					nonBlockingByteCount = uint32(0)
					blockingByteCount = uint32(0)
					ackCond.Broadcast()
				}
			}()

			if self.tcpBufferSettings.IdleTimeout <= time.Since(lastActivityTime) {
				done := false
				func() {
					self.sendMutex.Lock()
					defer self.sendMutex.Unlock()
					if self.idleCondition.Close(checkpointId) {
						// close the sequence
						done = true
					}
				}()
				if done {
					// close the sequence
					self.log.V(2).Infof("[r%d]timeout\n", sendIter)
					return
				}
			}
		}
	}

	// wait for `writePayloads` to finish
	select {
	case <-self.ctx.Done():
	}
}

func (self *TcpSequence) Cancel() {
	self.cancel()
}

func (self *TcpSequence) Close() {
	self.cancel()
}

type TcpSendItem struct {
	transferKey TransferKey
	provideMode protocol.ProvideMode
	tcp         *parsedTcp
	ipPacket    []byte
}

type ConnectionState struct {
	source          TransferPath
	provideMode     protocol.ProvideMode
	ipVersion       int
	sourceIp        net.IP
	sourcePort      TCPPort
	destinationIp   net.IP
	destinationPort TCPPort

	mutex sync.Mutex

	sendSeq            uint32
	receiveSeq         uint32
	receiveSeqAck      uint32
	receiveWindowSize  uint32
	receiveWindowScale uint32
	enableWindowScale  bool
	windowSize         uint32
	windowScale        uint32
	enableTimestamp    bool
	timestampRecent    uint32
	timestampOffset    uint32
	peerMss            uint32
	// Tests provide an exact timestamp without sleeping. Nil uses elapsed
	// monotonic process time and is a production no-op.
	timestampValueForTest func() uint32
	// encodedWindowSize  uint16

	userLimited
}

func (self *ConnectionState) IpPath() *IpPath {
	return &IpPath{
		Version:         self.ipVersion,
		Protocol:        IpProtocolTcp,
		SourceIp:        self.sourceIp,
		SourcePort:      int(self.sourcePort),
		DestinationIp:   self.destinationIp,
		DestinationPort: int(self.destinationPort),
	}
}

func (self *ConnectionState) encodedWindowSize() uint16 {
	return uint16(min(
		uint32(self.windowSize>>self.windowScale),
		uint32(math.MaxUint16),
	))
}

const tcpTimestampOptionByteCount = 12

var tcpTimestampEpoch = time.Now()

// Returns a millisecond timestamp for RFC 7323 packets. TCP compares these
// values modulo 32 bits, so process-relative monotonic time is enough. The
// value can wrap through zero after ~49 days of uptime, which is harmless —
// the ==0 sentinel only applies to peer values.
func (self *ConnectionState) timestampValue() uint32 {
	if self.timestampValueForTest != nil {
		return self.timestampValueForTest()
	}
	return self.timestampOffset + uint32(time.Since(tcpTimestampEpoch)/time.Millisecond) + 1
}

// Tracks the newest timestamp observed from the source. The sequence mutex
// must be held, and the caller must already have established that the segment
// is at the receive frontier (the Run loop drops out-of-order segments as
// retransmits before reaching the ACK branch). Reordered older packets do not
// move the echoed value backward.
func (self *ConnectionState) updateTimestampRecentWithLock(tcp *parsedTcp) {
	if !self.enableTimestamp || !tcp.enableTimestamp {
		return
	}
	if self.timestampRecent == 0 || 0 <= int32(tcp.timestampValue-self.timestampRecent) {
		self.timestampRecent = tcp.timestampValue
	}
}

func (self *ConnectionState) SynAck(mtu int) ([]byte, error) {
	var ipHeaderByteCount int
	switch self.ipVersion {
	case 4:
		ipHeaderByteCount = Ipv4HeaderSizeWithoutExtensions
	case 6:
		ipHeaderByteCount = Ipv6HeaderSize
	}

	// MSS (kind 2, length 4), optional window scale (kind 3, length 3), and
	// timestamp (kind 8, length 10), zero padded to a header word.
	optionsByteCount := 4
	if self.enableWindowScale {
		optionsByteCount += 3
	}
	if self.enableTimestamp {
		optionsByteCount += 10
	}
	paddedOptionsByteCount := (optionsByteCount + 3) &^ 3

	optsBytes := make([]byte, paddedOptionsByteCount)
	// MSS: the largest segment we accept, derived from the MTU. A header that
	// cannot fit the fixed IP+TCP overhead fails loudly rather than wrapping
	// to a bogus MSS advertisement (mirrors DataPackets' bounds check).
	mss := mtu - ipHeaderByteCount - TcpHeaderSizeWithoutExtensions
	if mss <= 0 {
		return nil, fmt.Errorf("mtu %d is too small for IP+TCP headers (%d bytes)", mtu, ipHeaderByteCount+TcpHeaderSizeWithoutExtensions)
	}
	optsBytes[0] = 2
	optsBytes[1] = 4
	binary.BigEndian.PutUint16(optsBytes[2:4], uint16(mss))
	optionIndex := 4
	if self.enableTimestamp {
		optsBytes[optionIndex] = 8
		optsBytes[optionIndex+1] = 10
		binary.BigEndian.PutUint32(optsBytes[optionIndex+2:optionIndex+6], self.timestampValue())
		binary.BigEndian.PutUint32(optsBytes[optionIndex+6:optionIndex+10], self.timestampRecent)
		optionIndex += 10
	}
	if self.enableWindowScale {
		if self.enableTimestamp {
			optsBytes[optionIndex] = 1
			optionIndex += 1
		}
		optsBytes[optionIndex] = 3
		optsBytes[optionIndex+1] = 3
		optsBytes[optionIndex+2] = byte(self.windowScale)
	}

	tcpHeaderByteCount := TcpHeaderSizeWithoutExtensions + len(optsBytes)
	packet := MessagePoolGet(ipHeaderByteCount + tcpHeaderByteCount)
	switch self.ipVersion {
	case 4:
		writeIpv4Header(packet, ipProtocolNumberTcp, self.destinationIp, self.sourceIp)
	case 6:
		writeIpv6Header(packet, ipProtocolNumberTcp, self.destinationIp, self.sourceIp)
	}

	flags := tcpFlagSyn | tcpFlagAck
	// RFC 7323 applies the negotiated scale only after the handshake. A SYN's
	// Window field is always the literal, unscaled 16-bit value.
	writeTcpHeader(packet[ipHeaderByteCount:], uint16(self.destinationPort), uint16(self.sourcePort), self.receiveSeq, self.sendSeq, flags, uint16(min(self.windowSize, uint32(math.MaxUint16))), optsBytes)

	// checksum covers the full segment (header + options), not just the fixed header
	tcpBytes := packet[ipHeaderByteCount:]
	checksum := transportChecksum(ipProtocolNumberTcp, self.destinationIp, self.sourceIp, tcpBytes)
	binary.BigEndian.PutUint16(tcpBytes[16:18], checksum)

	return packet, nil
}

// tcpOptionsBytes returns the TCP option bytes for a non-RST segment:
// the RFC 7323 timestamp option (NOP-NOP-TSval-TSecr) when negotiated, else
// empty. RFC 7323 §3.2 requires TSopt on EVERY non-RST segment once
// negotiated — omitting it on pure ACKs and FIN-ACKs breaks PAWS/RTT sampling
// and can stall connection close on strict stacks.
func (self *ConnectionState) tcpOptionsBytes() []byte {
	if !self.enableTimestamp {
		return nil
	}
	options := make([]byte, tcpTimestampOptionByteCount)
	options[0] = 1
	options[1] = 1
	options[2] = 8
	options[3] = 10
	binary.BigEndian.PutUint32(options[4:8], self.timestampValue())
	binary.BigEndian.PutUint32(options[8:12], self.timestampRecent)
	return options
}

func (self *ConnectionState) PureAck() ([]byte, error) {
	var ipHeaderByteCount int
	switch self.ipVersion {
	case 4:
		ipHeaderByteCount = Ipv4HeaderSizeWithoutExtensions
	case 6:
		ipHeaderByteCount = Ipv6HeaderSize
	}

	options := self.tcpOptionsBytes()
	tcpHeaderByteCount := TcpHeaderSizeWithoutExtensions + len(options)
	packet := MessagePoolGet(ipHeaderByteCount + tcpHeaderByteCount)
	switch self.ipVersion {
	case 4:
		writeIpv4Header(packet, ipProtocolNumberTcp, self.destinationIp, self.sourceIp)
	case 6:
		writeIpv6Header(packet, ipProtocolNumberTcp, self.destinationIp, self.sourceIp)
	}

	writeTcpHeader(packet[ipHeaderByteCount:], uint16(self.destinationPort), uint16(self.sourcePort), self.receiveSeq, self.sendSeq, tcpFlagAck, self.encodedWindowSize(), options)

	tcpBytes := packet[ipHeaderByteCount : ipHeaderByteCount+tcpHeaderByteCount]
	checksum := transportChecksum(ipProtocolNumberTcp, self.destinationIp, self.sourceIp, tcpBytes)
	binary.BigEndian.PutUint16(tcpBytes[16:18], checksum)

	return packet, nil
}

func (self *ConnectionState) FinAck() ([]byte, error) {
	var ipHeaderByteCount int
	switch self.ipVersion {
	case 4:
		ipHeaderByteCount = Ipv4HeaderSizeWithoutExtensions
	case 6:
		ipHeaderByteCount = Ipv6HeaderSize
	}

	options := self.tcpOptionsBytes()
	tcpHeaderByteCount := TcpHeaderSizeWithoutExtensions + len(options)
	packet := MessagePoolGet(ipHeaderByteCount + tcpHeaderByteCount)
	switch self.ipVersion {
	case 4:
		writeIpv4Header(packet, ipProtocolNumberTcp, self.destinationIp, self.sourceIp)
	case 6:
		writeIpv6Header(packet, ipProtocolNumberTcp, self.destinationIp, self.sourceIp)
	}

	flags := tcpFlagFin | tcpFlagAck
	writeTcpHeader(packet[ipHeaderByteCount:], uint16(self.destinationPort), uint16(self.sourcePort), self.receiveSeq, self.sendSeq, flags, self.encodedWindowSize(), options)

	tcpBytes := packet[ipHeaderByteCount : ipHeaderByteCount+tcpHeaderByteCount]
	checksum := transportChecksum(ipProtocolNumberTcp, self.destinationIp, self.sourceIp, tcpBytes)
	binary.BigEndian.PutUint16(tcpBytes[16:18], checksum)

	return packet, nil
}
func (self *ConnectionState) RstAck() ([]byte, error) {
	return self.rstAckAt(self.receiveSeq)
}

func (self *ConnectionState) rstAckAt(seq uint32) ([]byte, error) {
	var ipHeaderByteCount int
	switch self.ipVersion {
	case 4:
		ipHeaderByteCount = Ipv4HeaderSizeWithoutExtensions
	case 6:
		ipHeaderByteCount = Ipv6HeaderSize
	}

	packet := MessagePoolGet(ipHeaderByteCount + TcpHeaderSizeWithoutExtensions)
	switch self.ipVersion {
	case 4:
		writeIpv4Header(packet, ipProtocolNumberTcp, self.destinationIp, self.sourceIp)
	case 6:
		writeIpv6Header(packet, ipProtocolNumberTcp, self.destinationIp, self.sourceIp)
	}

	flags := tcpFlagRst | tcpFlagAck
	writeTcpHeader(packet[ipHeaderByteCount:], uint16(self.destinationPort), uint16(self.sourcePort), seq, self.sendSeq, flags, self.encodedWindowSize(), nil)

	tcpBytes := packet[ipHeaderByteCount : ipHeaderByteCount+TcpHeaderSizeWithoutExtensions]
	checksum := transportChecksum(ipProtocolNumberTcp, self.destinationIp, self.sourceIp, tcpBytes)
	binary.BigEndian.PutUint16(tcpBytes[16:18], checksum)

	return packet, nil
}
func (self *ConnectionState) DataPackets(payload []byte, n int, mtu int) ([][]byte, error) {
	var ipHeaderByteCount int
	switch self.ipVersion {
	case 4:
		ipHeaderByteCount = Ipv4HeaderSizeWithoutExtensions
	case 6:
		ipHeaderByteCount = Ipv6HeaderSize
	}

	headerByteCount := ipHeaderByteCount + TcpHeaderSizeWithoutExtensions
	if self.enableTimestamp {
		headerByteCount += tcpTimestampOptionByteCount
	}
	if mtu <= headerByteCount {
		return nil, fmt.Errorf("mtu %d is too small for IP+TCP headers (%d bytes)", mtu, headerByteCount)
	}
	packetByteCount := mtu - headerByteCount
	if self.peerMss != 0 {
		// The peer's advertised MSS is the max DATA it accepts (RFC 879/
		// 6691 data-only semantics). But at the MTU boundary our outgoing
		// timestamp option makes the wire segment larger than the peer's
		// path MTU budget, risking fragmentation/drop. Subtract our option
		// bytes from the data budget when clamping (conservative at the boundary). Floor at 1 so a tiny
		// option overhead can never force a zero/negative payload.
		optionByteCount := headerByteCount - ipHeaderByteCount - TcpHeaderSizeWithoutExtensions
		packetByteCount = min(packetByteCount, max(1, int(self.peerMss)-optionByteCount))
	}
	packetByteCount = max(1, packetByteCount)
	if n <= packetByteCount {
		pkt := self.tcpPacket(payload[0:n], self.receiveSeq)
		return [][]byte{pkt}, nil
	}
	packets := make([][]byte, 0, (n+packetByteCount-1)/packetByteCount)
	for i := 0; i < n; {
		j := min(i+packetByteCount, n)
		packets = append(packets, self.tcpPacket(payload[i:j], self.receiveSeq+uint32(i)))
		i = j
	}
	return packets, nil
}

func (self *ConnectionState) tcpPacket(payload []byte, seq uint32) []byte {
	var ipHeaderByteCount int
	switch self.ipVersion {
	case 4:
		ipHeaderByteCount = Ipv4HeaderSizeWithoutExtensions
	case 6:
		ipHeaderByteCount = Ipv6HeaderSize
	}

	options := self.tcpOptionsBytes()
	tcpHeaderByteCount := TcpHeaderSizeWithoutExtensions + len(options)
	totalLen := ipHeaderByteCount + tcpHeaderByteCount + len(payload)
	packet := MessagePoolGet(totalLen)
	switch self.ipVersion {
	case 4:
		writeIpv4Header(packet, ipProtocolNumberTcp, self.destinationIp, self.sourceIp)
	case 6:
		writeIpv6Header(packet, ipProtocolNumberTcp, self.destinationIp, self.sourceIp)
	}

	writeTcpHeader(packet[ipHeaderByteCount:], uint16(self.destinationPort), uint16(self.sourcePort), seq, self.sendSeq, tcpFlagAck, self.encodedWindowSize(), options)
	copy(packet[ipHeaderByteCount+tcpHeaderByteCount:], payload)

	// checksum covers the full segment (header + payload), not just the header
	tcpBytes := packet[ipHeaderByteCount:]
	checksum := transportChecksum(ipProtocolNumberTcp, self.destinationIp, self.sourceIp, tcpBytes)
	binary.BigEndian.PutUint16(tcpBytes[16:18], checksum)

	return packet
}
func tcpFlagsString(tcp *parsedTcp) string {
	return tcp.flagsString()
}

func DefaultRemoteUserNatProviderSettings() *RemoteUserNatProviderSettings {
	return &RemoteUserNatProviderSettings{
		WriteTimeout:                  30 * time.Second,
		ReturnSendRetryTimeout:        10 * time.Millisecond,
		ProtocolVersion:               DefaultProtocolVersion,
		EgressSecurityPolicyGenerator: DefaultEgressSecurityPolicyWithStats,
	}
}

type RemoteUserNatProviderSettings struct {
	WriteTimeout time.Duration

	// ReturnSendRetryTimeout is the pacing floor between attempts to send a
	// TCP return that the send queue refused. Zero or less uses 10ms.
	ReturnSendRetryTimeout time.Duration

	ProtocolVersion int

	EgressSecurityPolicyGenerator func(context.Context, *SecurityPolicyStatsCollector) SecurityPolicy

	// ShareLimiter, when set, paces every return the provider sends to the
	// clients it serves to the limiter's rate, the owner's maximum sharing
	// speed (provider_share_limiter.go). The owner keeps the limiter and
	// changes its rate in place. Nil does not pace.
	ShareLimiter *ProviderShareLimiter
}

// providerIngressFragmentMaxRetainedBytes bounds the in-flight fragment bytes
// the provider holds per family for all tunnel clients of one provider.
const providerIngressFragmentMaxRetainedBytes = 16 * 1024

// providerIngressFragmentMaxRetainedBytesPerSource is one client source's
// share of that shared ingress cache. A source over its share sheds its own
// oldest half-built datagrams first, so one client streaming opening
// fragments cannot evict every other client's datagrams. Half the budget
// leaves every other source at least as much room as the loudest one.
const providerIngressFragmentMaxRetainedBytesPerSource = providerIngressFragmentMaxRetainedBytes / 2

type RemoteUserNatProvider struct {
	returnCtx    context.Context
	returnCancel context.CancelFunc

	client         *Client
	localUserNat   *LocalUserNat
	securityPolicy SecurityPolicy
	// Defense in depth at the exit. Client and provider policies are
	// intentionally independent, and multiple tunnel clients can share an IP
	// tuple, so this ingress guard namespaces its state by the authenticated
	// source (the smtpEgressGuard type serves both directions).
	smtpIngressGuard smtpEgressGuard
	// Reassembles fragments arriving from tunnel clients before any parse or
	// policy runs, so the NAT only ever sees whole datagrams (see
	// receiveFragment). Reassembly is per source path.
	ingressFragments  ipFragmentGate
	settings          *RemoteUserNatProviderSettings
	bw                *ProxyBandwidth
	localUserNatUnsub func()
	clientUnsub       func()
	// ends the guard's registration with the host's addresses
	providerLocalCancel context.CancelFunc
	// the provider-local guard this provider installed at the nat's socket,
	// nil for a policy without one. Close clears the nat's slot only while it
	// still holds this guard, so a provider attached later keeps its own.
	natProviderDialGuard *providerLocalGuard
}

func NewRemoteUserNatProviderWithDefaults(
	client *Client,
	localUserNat *LocalUserNat,
	bw *ProxyBandwidth,
) *RemoteUserNatProvider {
	return NewRemoteUserNatProvider(client, localUserNat, bw, DefaultRemoteUserNatProviderSettings())
}

func NewRemoteUserNatProvider(
	client *Client,
	localUserNat *LocalUserNat,
	bw *ProxyBandwidth,
	settings *RemoteUserNatProviderSettings,
) *RemoteUserNatProvider {
	userNatProvider := newRemoteUserNatProvider(client, localUserNat, bw, settings)
	registerDeadClientProvider(userNatProvider)
	return userNatProvider
}

// newRemoteUserNatProvider builds the provider without registering it with the
// process-wide dead-client sweeper. A provider built inside a synctest bubble
// must not start that sweeper there: its durable ticker outlives the bubble.
func newRemoteUserNatProvider(
	client *Client,
	localUserNat *LocalUserNat,
	bw *ProxyBandwidth,
	settings *RemoteUserNatProviderSettings,
) *RemoteUserNatProvider {
	userNatProvider := &RemoteUserNatProvider{
		// one provider per proxy: keep the shared ingress cache small. A
		// legitimate fragmented datagram is a few KiB. the per-source quota
		// bounds one client's share so it cannot evict every other client's
		// half-built datagrams
		ingressFragments: ipFragmentGate{
			maxRetainedBytes:          providerIngressFragmentMaxRetainedBytes,
			maxRetainedBytesPerSource: providerIngressFragmentMaxRetainedBytesPerSource,
		},
		client:         client,
		localUserNat:   localUserNat,
		securityPolicy: settings.EgressSecurityPolicyGenerator(client.Ctx(), DefaultSecurityPolicyStatsCollector()),
		settings:       settings,
		bw:             bw,
	}

	// ends the retries of refused returns on Close; the nat's flows outlive it
	userNatProvider.returnCtx, userNatProvider.returnCancel = context.WithCancel(client.Ctx())

	// The provider role's provider-local rule, in the packet policy and at the
	// nat's socket. Installed before any receive callback. The nat's slot
	// follows THIS provider, a custom policy without the rule included: a nat
	// is not single use, and a reused one must not keep ruling on the previous
	// provider's destinations.
	var natProviderDialGuard *providerLocalGuard
	if egress, ok := userNatProvider.securityPolicy.(*egressSecurityPolicy); ok {
		guardCtx, guardCancel := context.WithCancel(client.Ctx())
		natProviderDialGuard = newProviderLocalGuard(guardCtx, nil, processProviderLocalNetworks)
		egress.providerLocal = natProviderDialGuard
		userNatProvider.providerLocalCancel = guardCancel
	}
	userNatProvider.natProviderDialGuard = natProviderDialGuard
	if localUserNat != nil && localUserNat.providerDialPolicy != nil {
		localUserNat.providerDialPolicy.current.Store(natProviderDialGuard)
	}

	localUserNatUnsub := localUserNat.addReceiveTransferPacketCallback(userNatProvider.receiveTransfer)
	userNatProvider.localUserNatUnsub = localUserNatUnsub
	clientUnsub := client.AddReceiveCallback(userNatProvider.ClientReceive)
	userNatProvider.clientUnsub = clientUnsub

	return userNatProvider
}

func (self *RemoteUserNatProvider) SecurityPolicyStats(reset bool) SecurityPolicyStats {
	return self.securityPolicy.Stats().Stats(reset)
}

// ipv6Packet reports whether packet starts with an IPv6 header. One byte of
// the header decides the version, so a caller that has no parsed path can still
// split traffic by family for free.
func ipv6Packet(packet []byte) bool {
	return 0 < len(packet) && packet[0]>>4 == 6
}

// countBillableRx credits one billable packet received from the client side.
// ipPath is the parsed path when the caller already has one, and the packet
// header decides otherwise. The IPv6 counter is written only for IPv6 traffic,
// so an IPv4 packet pays the base add it always paid. IPv4 is derived as the
// base counter minus the IPv6 one (see ProxyBandwidthFamilyTotals).
func (self *RemoteUserNatProvider) countBillableRx(ipPath *IpPath, packet []byte) {
	if self.bw == nil {
		return
	}
	byteCount := uint64(len(packet))
	v6 := ipv6Packet(packet)
	if ipPath != nil {
		v6 = ipPath.Version == 6
	}
	self.bw.addTraffic(&self.bw.BillableRx, &self.bw.BillableRxV6, byteCount, v6)
	self.bw.BillableRxPackets.Add(1)
}

// countBillableTx credits one billable packet sent toward the client. The
// counter is credited before the packet is parsed, so the header byte decides
// the family. The IPv6 share is written only for IPv6 traffic, as on the
// receive side.
func (self *RemoteUserNatProvider) countBillableTx(packet []byte) {
	if self.bw == nil {
		return
	}
	byteCount := uint64(len(packet))
	self.bw.addTraffic(&self.bw.BillableTx, &self.bw.BillableTxV6, byteCount, ipv6Packet(packet))
	self.bw.BillableTxPackets.Add(1)
}

// `ReceivePacketFunction`
func (self *RemoteUserNatProvider) Receive(
	source TransferPath,
	provideMode protocol.ProvideMode,
	ipPath *IpPath,
	packet []byte,
) {
	self.receiveTransfer(nil, source, TransferKey{}, provideMode, ipPath, packet)
}

// receiveTransfer returns one packet to the client that owns the flow, on the
// encryption session named by transferKey. With a retryCtx, a refused send is
// retried (retryReturnSend).
func (self *RemoteUserNatProvider) receiveTransfer(
	retryCtx context.Context,
	source TransferPath,
	transferKey TransferKey,
	provideMode protocol.ProvideMode,
	ipPath *IpPath,
	packet []byte,
) {
	self.countBillableRx(ipPath, packet)
	// self.client.log.Infof("[trace]provider return packet for %s\n", source.SourceId)

	if self.client.ClientId() == source.SourceId {
		// locally generated traffic should use a separate local user nat
		self.client.log.V(2).Infof("drop remote user nat provider s packet ->%s\n", source.SourceId)
		return
	}

	// The owner's sharing speed. This runs on the nat's socket reader for
	// this flow, never on a shared receive callback, so the wait slows only
	// what this flow returns. A wait that the client's close ends sends
	// nothing, as a canceled send does.
	if retryCtx != nil && retryCtx.Err() != nil {
		return
	}
	if self.returnCtx != nil && self.returnCtx.Err() != nil {
		return
	}
	// The links that cancel a limiter wait allocate, and every return passes
	// here, so they are made only when there is a limiter.
	if self.settings != nil && self.settings.ShareLimiter != nil && !self.waitShareLimiter(retryCtx, len(packet)) {
		return
	}

	observeNATClient(source.SourceId, time.Now())
	self.refreshEgressFlow(provideMode, ipPath)

	ipPacketFromProvider := &protocol.IpPacketFromProvider{
		IpPacket: &protocol.IpPacket{
			PacketBytes: MessagePoolShareReadOnly(packet),
		},
	}
	frame, err := ToFrame(ipPacketFromProvider, self.settings.ProtocolVersion)
	if err != nil {
		self.client.log.V(2).Infof("drop remote user nat provider s packet ->%s = %s\n", source.SourceId, err)
		panic(err)
	}
	if !frame.Raw {
		defer MessagePoolReturn(ipPacketFromProvider.IpPacket.PacketBytes)
	}

	opts := self.replyOptions(transferKey)
	// TCP socket returns are the only recoverable copy of consumed bytes;
	// retain them past the ack deadline so the resend queue keeps retrying
	// instead of silently dropping at timeout. UDP and synthesized controls
	// are regenerable by the peer and need no such lease.
	if ipPath.Protocol == IpProtocolTcp {
		opts = append(opts, RetainAfterAckTimeout())
	}
	// A TCP return the queue accepts and later gives up ends its flow
	// (ip_tcp_return_lost.go).
	ack, refused := self.returnAckCallback(retryCtx, packet)
	if ack == nil {
		ack = func(err error) {}
	}
	// note udp is sent with ack because because otherwise the delivery reliability will mulitply with the egress
	send := func() bool {
		// ack := make(chan error)
		sent := self.client.SendWithTimeout(
			frame,
			source.Reverse(),
			ack,
			self.settings.WriteTimeout,
			opts...,
		)
		// if sent {
		// 	self.client.log.Infof("[trace]provider return packet sent for %s\n", source.SourceId)
		// }
		return sent
	}
	c := func() bool {
		return self.retryReturnSend(retryCtx, send)
	}
	var sent bool
	if self.client.log.V(2).Enabled() {
		sent = TraceWithReturn(
			fmt.Sprintf("[unps]%s %s->%s s(%s)", ipPath.Protocol, self.client.ClientTag(), source.SourceId, source.StreamId),
			c,
		)
	} else {
		sent = c()
	}
	if !sent {
		// A refused send leaves the frame bytes here, the read-only share on
		// the raw path and the marshaled copy otherwise.
		MessagePoolReturn(frame.MessageBytes)
		if refused != nil {
			refused(errors.New("Return refused."))
		}
	}

}

// waitShareLimiter waits for the share limiter to admit n bytes. The flow, the
// provider or the client ending ends the wait, and nothing is then sent.
func (self *RemoteUserNatProvider) waitShareLimiter(retryCtx context.Context, n int) bool {
	limiterCtx, cancelLimiter := context.WithCancel(self.client.Ctx())
	defer cancelLimiter()
	if retryCtx != nil {
		stop := context.AfterFunc(retryCtx, cancelLimiter)
		defer stop()
		if retryCtx.Err() != nil {
			return false
		}
	}
	if self.returnCtx != nil {
		stop := context.AfterFunc(self.returnCtx, cancelLimiter)
		defer stop()
		if self.returnCtx.Err() != nil {
			return false
		}
	}
	return self.settings.ShareLimiter.Wait(limiterCtx, ByteCount(n))
}

// retryReturnSend offers a refused return again until the send queue takes it,
// or retryCtx, the client or the provider ends. Nothing is sent once one of them
// has ended. A nil retryCtx is one attempt: that caller serves other flows too,
// or can send the packet again. retryCtx is not given to the send itself,
// because a send canceled that way takes down the send sequence that every flow
// of the client shares.
// oneShotReturnContext bounds limiter admission for an owed close while
// preserving the close drain's single send attempt per packet.
type oneShotReturnContext struct{ context.Context }

func (self *RemoteUserNatProvider) retryReturnSend(retryCtx context.Context, send func() bool) bool {
	retryTimeout := self.settings.ReturnSendRetryTimeout
	if retryTimeout <= 0 {
		retryTimeout = 10 * time.Millisecond
	}
	var closed <-chan struct{}
	if self.returnCtx != nil {
		closed = self.returnCtx.Done()
	}
	for {
		// Checked before every attempt: the floor has passed after a blocked
		// one, so the select below may pick it over an ended owner.
		if retryCtx != nil && retryCtx.Err() != nil ||
			self.returnCtx != nil && self.returnCtx.Err() != nil ||
			self.client.Ctx().Err() != nil {
			return false
		}
		retry := time.After(retryTimeout)
		if send() {
			return true
		}
		_, oneShot := retryCtx.(oneShotReturnContext)
		if retryCtx == nil || oneShot {
			return false
		}
		select {
		case <-retryCtx.Done():
			return false
		case <-self.client.Done():
			return false
		case <-closed:
			return false
		case <-retry:
		}
	}
}

// refreshEgressFlow keeps the egress payload detector's idle clock fresh from the
// return direction: a flow that is receiving but whose client has not sent for a
// while must not be reclaimed as idle, because a reclaimed flow restarts payload
// inspection mid-stream. The path here is in the flow's own orientation. Network
// mode packets bypass the detector on the egress side, so no flow exists for them.
func (self *RemoteUserNatProvider) refreshEgressFlow(provideMode protocol.ProvideMode, ipPath *IpPath) {
	if protocol.ProvideMode_Network == provideMode || ipPath == nil {
		return
	}
	if toucher, ok := self.securityPolicy.(dmcaFlowToucher); ok {
		toucher.touchFlow(ipPath)
	}
}

// `connect.ReceiveFunction`
func (self *RemoteUserNatProvider) ClientReceive(source TransferPath, frames []*protocol.Frame, peer Peer) {
	for _, frame := range frames {
		switch frame.MessageType {
		case protocol.MessageType_IpIpPing:
			self.client.log.V(1).Infof("[ip]provider ping <- %s(%d)\n", source, peer.ProvideMode)
			// echo back over a companion contract, like the provider's other
			// return traffic; the source only provides ProvideMode_Stream, so a
			// forward contract here would be rejected (no permission).
			self.client.SendWithTimeout(
				frame,
				source.Reverse(),
				func(err error) {},
				self.settings.WriteTimeout,
				self.replyOptions(peer.TransferKey)...,
			)
		case protocol.MessageType_IpIpPacketToProvider:
			ipPacketToProvider_, err := FromFrame(frame)
			if err != nil {
				// G-C2 fix: log and skip instead of panic on peer-supplied
				// frame decode failure. A peer sending garbage frames should
				// not crash the provider.
				self.client.log.V(1).Infof("[ip]provider skip bad IpPacketToProvider frame: %s\n", err)
				continue
			}
			ipPacketToProvider := ipPacketToProvider_.(*protocol.IpPacketToProvider)
			self.countBillableTx(ipPacketToProvider.IpPacket.PacketBytes)

			if isIpFragmentPacket(ipPacketToProvider.IpPacket.PacketBytes) {
				self.receiveFragment(source, peer, ipPacketToProvider.IpPacket.PacketBytes)
				continue
			}

			ipPath, payload, err := ParseIpPathWithPayload(ipPacketToProvider.IpPacket.PacketBytes)
			if err == nil {
				// The provider independently enforces the same SMTP encryption
				// boundary as the client. This must precede the reversed general
				// policy: TCP/587 legitimately starts with a small plaintext
				// EHLO/STARTTLS exchange, while transaction/authentication
				// commands are forbidden until a TLS ClientHello has been observed.
				smtpVerdict := self.smtpIngressGuard.inspectForOwner(
					source.SourceId,
					ipPath,
					payload,
				)
				if smtpVerdict == smtpEgressReject || smtpVerdict == smtpEgressConnectionLimit {
					// First reject: send the reset once.
					self.deliverSmtpPolicyReset(source, peer.TransferKey, peer.ProvideMode, ipPath, ipPacketToProvider.IpPacket.PacketBytes)
					continue
				}
				if smtpVerdict == smtpEgressRejectLatched {
					// Already rejected and reset: drop silently (no amplification).
					continue
				}
				r, err := self.securityPolicy.Inspect(peer.ProvideMode, ipPath, payload)
				if err == nil {
					switch r {
					case SecurityPolicyResultAllow:
						c := func() bool {
							var packet []byte
							if frame.Raw {
								packet = MessagePoolShareReadOnly(ipPacketToProvider.IpPacket.PacketBytes)
							} else {
								packet = MessagePoolCopy(ipPacketToProvider.IpPacket.PacketBytes)
							}
							// self.client.log.Infof("[trace]provider send packet from %s\n", source.SourceId)
							success := self.localUserNat.sendTransferPacketWithTimeout(
								source,
								peer.TransferKey,
								peer.ProvideMode,
								packet,
								self.settings.WriteTimeout,
							)
							// SendPacketWithTimeout takes ownership on all paths;
							// no caller-side return needed.
							if success {
								observeNATClient(source.SourceId, time.Now())
							}
							return success
						}
						if self.client.log.V(2).Enabled() {
							TraceWithReturn(
								fmt.Sprintf("[unpr] %s<-%s s(%s)", self.client.ClientTag(), source.SourceId, source.StreamId),
								c,
							)
						} else {
							c()
						}
					case SecurityPolicyResultIncident:
						self.client.ReportAbuse(source)
					}
				}
			}
		}
	}
}

// receiveFragment reassembles a fragment from a tunnel client. The parser
// rejects every fragment, so without this gate a fragmented datagram (a QUIC
// Initial larger than the tunnel MTU, a large DNS answer) would be dropped
// silently before it reached the NAT. Policy runs once on the complete
// datagram and the NAT receives the reassembled datagram, which is sharded by
// its real flow instead of by fragment identification. Only UDP is accepted:
// TCP segments at the MSS, and accepting a partial TCP header would open a
// policy-evasion path (same rule as upstream). The packet is a borrowed
// reference; the gate takes its own copy.
func (self *RemoteUserNatProvider) receiveFragment(
	source TransferPath,
	peer Peer,
	packetBytes []byte,
) {
	result := self.ingressFragments.processOwned(
		source,
		peer.TransferKey,
		peer.ProvideMode,
		MessagePoolCopy(packetBytes),
	)
	// take the reassembled datagram out of the result so only the original
	// fragment owners are returned below
	datagram := result.packet
	result.packet = nil
	defer returnIpFragmentProcessResult(result)
	if datagram == nil {
		return
	}

	ipPath, payload, err := ParseIpPathWithPayload(datagram)
	if err != nil || ipPath.Protocol != IpProtocolUdp {
		MessagePoolReturn(datagram)
		return
	}
	r, err := self.securityPolicy.Inspect(peer.ProvideMode, ipPath, payload)
	if err != nil {
		MessagePoolReturn(datagram)
		return
	}
	switch r {
	case SecurityPolicyResultAllow:
		// SendPacketWithTimeout takes ownership of the datagram on all paths
		if self.localUserNat.sendTransferPacketWithTimeout(
			source,
			peer.TransferKey,
			peer.ProvideMode,
			datagram,
			self.settings.WriteTimeout,
		) {
			observeNATClient(source.SourceId, time.Now())
		}
	case SecurityPolicyResultIncident:
		MessagePoolReturn(datagram)
		self.client.ReportAbuse(source)
	default:
		MessagePoolReturn(datagram)
	}
}

func (self *RemoteUserNatProvider) Close() {
	if self.returnCancel != nil {
		self.returnCancel()
	}
	unregisterDeadClientProvider(self)
	// self.client.RemoveReceiveCallback(self.clientCallbackId)
	// self.localUserNat.RemoveReceivePacketCallback(self.localUserNatCallbackId)
	self.clientUnsub()
	self.localUserNatUnsub()
	// after the unsubscribes, so a late receive cannot recreate the cache
	self.ingressFragments.close()
	if self.providerLocalCancel != nil {
		self.providerLocalCancel()
	}
	// The nat outlives this provider. Clear its dial guard only while the slot
	// still holds the guard this provider installed: a provider that attached
	// later owns the slot now, and its guard must stay.
	if self.localUserNat != nil && self.localUserNat.providerDialPolicy != nil {
		self.localUserNat.providerDialPolicy.current.CompareAndSwap(self.natProviderDialGuard, nil)
	}
}

// deliverSmtpPolicyReset sends the synthesized reset for a rejected SMTP
// segment back to the tunnel client over the provider's ordinary return
// path, mirroring the Receive wiring (companion contract, write timeout).
func (self *RemoteUserNatProvider) deliverSmtpPolicyReset(
	source TransferPath,
	transferKey TransferKey,
	provideMode protocol.ProvideMode,
	ipPath *IpPath,
	packet []byte,
) {
	deliverTcpPolicyReset(
		func(
			resetSource TransferPath,
			resetProvideMode protocol.ProvideMode,
			resetPath *IpPath,
			reset []byte,
		) {
			ipPacketFromProvider := &protocol.IpPacketFromProvider{
				IpPacket: &protocol.IpPacket{
					PacketBytes: MessagePoolShareReadOnly(reset),
				},
			}
			frame, err := ToFrame(ipPacketFromProvider, self.settings.ProtocolVersion)
			if err != nil {
				// Release the read-only share before panicking. The panic is
				// recovered by deliverTcpPolicyReset's HandleError, so the
				// provider keeps running and the refcount must balance.
				MessagePoolReturn(ipPacketFromProvider.IpPacket.PacketBytes)
				panic(err)
			}
			// The frame either adopted the read-only share (Raw) or copied the
			// bytes; a copied frame must release the share here, exactly like
			// the production Receive return path. deliverTcpPolicyReset returns
			// the original after this callback, so the refcount balances only
			// when the share is released on the copied path. On a ToFrame
			// error the share is released before the panic, which
			// deliverTcpPolicyReset's HandleError recovers, so the provider
			// keeps running with the refcount balanced.
			if !frame.Raw {
				defer MessagePoolReturn(ipPacketFromProvider.IpPacket.PacketBytes)
			}
			// The send path takes ownership of the frame only on acceptance.
			// A refused send leaves ownership with us: the frame's bytes are
			// the read-only share on the Raw path and the marshaled copy on
			// the non-Raw path, and both must be released here. Without this,
			// every reset toward a departing or congested peer permanently
			// shrinks the message pool.
			if !self.client.SendWithTimeout(
				frame,
				resetSource.Reverse(),
				func(err error) {},
				self.settings.WriteTimeout,
				self.replyOptions(transferKey)...,
			) {
				MessagePoolReturn(frame.MessageBytes)
			}
		},
		source,
		provideMode,
		ipPath,
		packet,
	)
}

// this is a basic implementation. See `RemoteUserNatWindowedClient` for a more robust implementation
type RemoteUserNatClient struct {
	client                *Client
	receivePacketCallback ReceivePacketFunction
	securityPolicy        SecurityPolicy
	smtpEgressGuard       smtpEgressGuard
	pathTable             *pathTable
	// the provide mode of the source packets
	// for locally generated packets this is `ProvideMode_Network`
	provideMode       protocol.ProvideMode
	localUserNat      *LocalUserNat
	closeCallback     func()
	clientUnsub       func()
	localUserNatUnsub func()

	stateLock           sync.Mutex
	allowDirect         bool
	localSecurityBypass bool
}

func NewRemoteUserNatClient(
	client *Client,
	receivePacketCallback ReceivePacketFunction,
	destinations []MultiHopId,
	provideMode protocol.ProvideMode,
) *RemoteUserNatClient {
	return NewRemoteUserNatClientWithClose(client, receivePacketCallback, destinations, provideMode, nil)
}

func NewRemoteUserNatClientWithClose(
	client *Client,
	receivePacketCallback ReceivePacketFunction,
	destinations []MultiHopId,
	provideMode protocol.ProvideMode,
	closeCallback func(),
) *RemoteUserNatClient {
	pathTable := newPathTable(destinations)

	localUserNatSettings := DefaultLocalUserNatSettings()
	// no ulimit for local traffic
	localUserNatSettings.UdpBufferSettings.UserLimit = 0
	localUserNatSettings.TcpBufferSettings.UserLimit = 0
	localUserNat := NewLocalUserNat(client.Ctx(), "remote local", nil, localUserNatSettings)

	userNatClient := &RemoteUserNatClient{
		client:                client,
		receivePacketCallback: receivePacketCallback,
		securityPolicy:        DefaultEgressSecurityPolicyWithStats(client.Ctx(), DefaultSecurityPolicyStatsCollector()),
		pathTable:             pathTable,
		provideMode:           provideMode,
		localUserNat:          localUserNat,
		closeCallback:         closeCallback,
	}

	clientUnsub := client.AddReceiveCallback(userNatClient.ClientReceive)
	userNatClient.clientUnsub = clientUnsub

	userNatClient.localUserNatUnsub = localUserNat.AddReceivePacketCallback(receivePacketCallback)

	return userNatClient
}

func (self *RemoteUserNatClient) Destinations() []MultiHopId {
	return self.pathTable.Destinations()
}

func (self *RemoteUserNatClient) DestinationIds() []Id {
	return self.pathTable.DestinationIds()
}

func (self *RemoteUserNatClient) SecurityPolicyStats(reset bool) SecurityPolicyStats {
	return self.securityPolicy.Stats().Stats(reset)
}

// `SendPacketFunction`
func (self *RemoteUserNatClient) SendPacket(source TransferPath, provideMode protocol.ProvideMode, packet []byte, timeout time.Duration) bool {
	minRelationship := max(provideMode, self.provideMode)

	ipPath, payload, err := ParseIpPathWithPayload(packet)
	if err != nil {
		MessagePoolReturn(packet)
		return false
	}
	// TCP/25 is a deliberate kill-switch exception: it is routed directly
	// before CFAA inspection so an SMTP relay attempt can never reach a
	// provider. Ports 465/587 stay remote, but only after their per-flow SMTP
	// state has accepted this segment.
	if smtpRoutesLocally(ipPath) {
		// Mirror the ip_remote_multi_client.go guard: a nil localUserNat
		// (minimal relay / headless config, direct RemoteUserNatClient
		// construction) must drop the packet, not panic (gemini 3.7).
		if self.localUserNat == nil {
			MessagePoolReturn(packet)
			return false
		}
		return self.localUserNat.SendPacket(source, provideMode, packet, 0)
	}
	if smtpVerdict := self.smtpEgressGuard.inspect(ipPath, payload); !smtpVerdict.permitsSend() {
		// smtpEgressReject: send the reset once. smtpEgressRejectLatched:
		// already rejected and reset: drop silently (no amplification).
		if smtpVerdict == smtpEgressReject {
			deliverTcpPolicyReset(self.receivePacketCallback, source, provideMode, ipPath, packet)
		}
		MessagePoolReturn(packet)
		return false
	}
	r, err := self.securityPolicy.Inspect(minRelationship, ipPath, payload)
	if err != nil {
		MessagePoolReturn(packet)
		return false
	}

	switch r {
	case SecurityPolicyResultAllow:
		destination, err := self.pathTable.SelectDestination(packet)
		if err != nil {
			// drop
			MessagePoolReturn(packet)
			return false
		}

		ipPacketToProvider := &protocol.IpPacketToProvider{
			IpPacket: &protocol.IpPacket{
				PacketBytes: MessagePoolShareReadOnly(packet),
			},
		}
		frame, err := ToFrame(ipPacketToProvider, DefaultProtocolVersion)
		if err != nil {
			panic(err)
		}
		if !frame.Raw {
			defer MessagePoolReturn(packet)
		}

		// the sender will control transfer
		opts := []any{}
		// note udp is sent with ack because because otherwise the delivery reliability will mulitply with the egress
		success := self.client.SendMultiHopWithTimeout(frame, destination, func(err error) {}, timeout, opts...)
		return success
	case SecurityPolicyResultDrop:
		if self.LocalSecurityBypass() {
			// G-M7 fix: nil guard — localUserNat can be nil in
			// headless/minimal-relay configs.
			if self.localUserNat == nil {
				MessagePoolReturn(packet)
				return false
			}
			return self.localUserNat.SendPacket(source, provideMode, packet, timeout)
		} else {
			MessagePoolReturn(packet)
			return false
		}
	default:
		MessagePoolReturn(packet)
		return false
	}
}

// `connect.ReceiveFunction`
func (self *RemoteUserNatClient) ClientReceive(source TransferPath, frames []*protocol.Frame, peer Peer) {
	// only process frames from the destinations
	// if allow := self.sourceFilter[source]; !allow {
	//     return
	// }

	for _, frame := range frames {
		// self.log.Infof("[trace]receive frame %s\n", frame.MessageType)
		switch frame.MessageType {
		case protocol.MessageType_IpIpPacketFromProvider:
			ipPacketFromProvider_, err := FromFrame(frame)
			if err != nil {
				// G-C2 fix: log and skip instead of panic on peer-supplied
				// frame decode failure.
				self.client.log.V(1).Infof("[ip]client skip bad IpPacketFromProvider frame: %s\n", err)
				continue
			}
			ipPacketFromProvider := ipPacketFromProvider_.(*protocol.IpPacketFromProvider)

			packet := ipPacketFromProvider.IpPacket.PacketBytes

			ipPath, err := ParseIpPath(packet)
			if err == nil {
				// keep the egress payload detector's flow clock fresh from the return
				// direction (see RemoteUserNatProvider.refreshEgressFlow); the path
				// here is parsed from the packet, so it is in the return orientation
				if protocol.ProvideMode_Network != peer.ProvideMode {
					if toucher, ok := self.securityPolicy.(dmcaIngressToucher); ok {
						toucher.touchIngress(ipPath)
					}
				}
				HandleError(func() {
					self.receivePacketCallback(
						source,
						peer.ProvideMode,
						ipPath,
						packet,
					)
				})
			}
			// else not an ip packet, drop
		}
	}
}

func (self *RemoteUserNatClient) Shuffle() {
}

func (self *RemoteUserNatClient) Close() {
	// self.client.RemoveReceiveCallback(self.clientCallbackId)
	// G-M7 fix: nil guard for headless/minimal-relay configs.
	if self.localUserNat != nil {
		self.localUserNat.Close()
	}
	self.localUserNatUnsub()
	self.clientUnsub()
	if self.closeCallback != nil {
		self.closeCallback()
	}
}

func (self *RemoteUserNatClient) SetAllowDirect(allowDirect bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.allowDirect = allowDirect
}

func (self *RemoteUserNatClient) AllowDirect() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.allowDirect
}

func (self *RemoteUserNatClient) SetLocalSecurityBypass(localSecurityBypass bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.localSecurityBypass = localSecurityBypass
}

func (self *RemoteUserNatClient) LocalSecurityBypass() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.localSecurityBypass
}

type pathTable struct {
	destinations []MultiHopId

	// G-H1 fix: entries were unbounded — one per 5-tuple, never evicted.
	// A long-lived relay accumulates entries for every ephemeral source
	// port it has ever seen. Added mutex for concurrent access safety,
	// lastUsed timestamps for LRU eviction, and maxEntries cap.
	mu        sync.Mutex
	paths4    map[Ip4Path]pathTableEntry
	paths6    map[Ip6Path]pathTableEntry
	lastClean time.Time
}

const pathTableMaxEntries = 4096

type pathTableEntry struct {
	destination MultiHopId
	lastUsed    time.Time
}

func newPathTable(destinations []MultiHopId) *pathTable {
	return &pathTable{
		destinations: destinations,
		paths4:       map[Ip4Path]pathTableEntry{},
		paths6:       map[Ip6Path]pathTableEntry{},
	}
}

func (self *pathTable) Destinations() []MultiHopId {
	return slices.Clone(self.destinations)
}

func (self *pathTable) DestinationIds() []Id {
	var clientIds []Id
	for _, destination := range self.destinations {
		clientIds = append(clientIds, destination.Tail())
	}
	return clientIds
}

func (self *pathTable) SelectDestination(packet []byte) (MultiHopId, error) {
	if len(self.destinations) == 0 {
		return MultiHopId{}, fmt.Errorf("No destinations")
	}
	if len(self.destinations) == 1 {
		return self.destinations[0], nil
	}

	ipPath, err := ParseIpPath(packet)
	if err != nil {
		return MultiHopId{}, err
	}

	now := time.Now()
	self.mu.Lock()
	defer self.mu.Unlock()

	// Periodic cleanup: evict entries unused for >5 minutes.
	if now.Sub(self.lastClean) > 30*time.Second {
		self.evictStale(now)
		self.lastClean = now
	}

	switch ipPath.Version {
	case 4:
		ip4Path := ipPath.ToIp4Path()
		if entry, ok := self.paths4[ip4Path]; ok {
			entry.lastUsed = now
			self.paths4[ip4Path] = entry
			return entry.destination, nil
		}
		if len(self.paths4)+len(self.paths6) >= pathTableMaxEntries {
			self.evictOldestBatch()
		}
		i := mathrand.Intn(len(self.destinations))
		destination := self.destinations[i]
		self.paths4[ip4Path] = pathTableEntry{destination: destination, lastUsed: now}
		return destination, nil
	case 6:
		ip6Path := ipPath.ToIp6Path()
		if entry, ok := self.paths6[ip6Path]; ok {
			entry.lastUsed = now
			self.paths6[ip6Path] = entry
			return entry.destination, nil
		}
		if len(self.paths4)+len(self.paths6) >= pathTableMaxEntries {
			self.evictOldestBatch()
		}
		i := mathrand.Intn(len(self.destinations))
		destination := self.destinations[i]
		self.paths6[ip6Path] = pathTableEntry{destination: destination, lastUsed: now}
		return destination, nil
	default:
		return MultiHopId{}, fmt.Errorf("No support for ip version %d", ipPath.Version)
	}
}

// evictStale removes entries not used in the last 5 minutes.
// IMPORTANT: the 5-minute cutoff must stay <= DefaultTcpBufferSettings.IdleTimeout
// and DefaultUdpBufferSettings.IdleTimeout (both 300s). If those settings are
// raised above this value, evictStale will evict entries for flows that are
// still active, causing mid-connection reroutes.
// TODO: derive this from the settings instead of hardcoding.
func (self *pathTable) evictStale(now time.Time) {
	cutoff := now.Add(-5 * time.Minute)
	for k, v := range self.paths4 {
		if v.lastUsed.Before(cutoff) {
			delete(self.paths4, k)
		}
	}
	for k, v := range self.paths6 {
		if v.lastUsed.Before(cutoff) {
			delete(self.paths6, k)
		}
	}
}

// evictOldestBatch evicts entries oldest-first down to 90% of the cap.
// It prefers evicting entries older than minEvictAge (60s) to avoid
// rerouting live flows. If no entry is old enough, it evicts the absolute
// oldest regardless of age (pressure-release valve). Uses a single-pass
// collect + partial-sort for O(n) total instead of O(n²).
func (self *pathTable) evictOldestBatch() {
	const minEvictAge = 60 * time.Second
	const targetPercent = 90
	target := pathTableMaxEntries * targetPercent / 100

	total := len(self.paths4) + len(self.paths6)
	if total <= target {
		return
	}

	toEvict := total - target

	// Collect all entries with their keys and timestamps.
	type pathEntry struct {
		key4     Ip4Path
		key6     Ip6Path
		lastUsed time.Time
		isIPv4   bool
	}
	pairs := make([]pathEntry, 0, total)
	for k, v := range self.paths4 {
		pairs = append(pairs, pathEntry{key4: k, lastUsed: v.lastUsed, isIPv4: true})
	}
	for k, v := range self.paths6 {
		pairs = append(pairs, pathEntry{key6: k, lastUsed: v.lastUsed, isIPv4: false})
	}

	// Partial selection sort: find the toEvict oldest entries.
	// Two passes: first prefer entries older than minEvictAge,
	// then fill remaining slots with the absolute oldest.
	var evicted int
	for i := 0; i < toEvict && i < len(pairs); i++ {
		minIdx := i
		for j := i + 1; j < len(pairs); j++ {
			if pairs[j].lastUsed.Before(pairs[minIdx].lastUsed) {
				minIdx = j
			}
		}
		pairs[i], pairs[minIdx] = pairs[minIdx], pairs[i]

		// Pressure-release valve: if this entry is younger than minEvictAge
		// (60s) and we're below the hard cap, stop evicting. This intentionally
		// leaves the table slightly over the 90% soft target rather than reroute
		// live flows. The next reconciliation cycle will re-check.
		if time.Since(pairs[i].lastUsed) < minEvictAge && total-evicted < pathTableMaxEntries {
			break
		}

		if pairs[i].isIPv4 {
			delete(self.paths4, pairs[i].key4)
		} else {
			delete(self.paths6, pairs[i].key6)
		}
		evicted++
	}
}

type IpProtocol int

const (
	IpProtocolUnknown IpProtocol = 0
	IpProtocolTcp     IpProtocol = 1
	IpProtocolUdp     IpProtocol = 2
)

func (self IpProtocol) String() string {
	switch self {
	case IpProtocolTcp:
		return "tcp"
	case IpProtocolUdp:
		return "udp"
	case IpProtocolIcmp:
		return "icmp"
	default:
		return "unknown"
	}
}

type IpPath struct {
	Version         int
	Protocol        IpProtocol
	SourceIp        net.IP
	SourcePort      int
	DestinationIp   net.IP
	DestinationPort int

	SequenceNumber uint32
	Syn            bool
	Rst            bool
	Fin            bool
	Ack            bool
}

func ParseIpPath(ipPacket []byte) (*IpPath, error) {
	ipPath, _, err := ParseIpPathWithPayload(ipPacket)
	return ipPath, err
}

func ParseIpPathWithPayload(ipPacket []byte) (*IpPath, []byte, error) {
	if len(ipPacket) == 0 {
		return nil, nil, fmt.Errorf("Empty packet.")
	}
	ipVersion := uint8(ipPacket[0]) >> 4
	switch ipVersion {
	case 4:
		ipProtocol4, sourceIp4, destinationIp4, transport, ok := parseIpv4(ipPacket)
		if !ok {
			return nil, nil, fmt.Errorf("No support for protocol")
		}

		// copy the ips so the ip path can be retained independently of the
		// shared packet buffer (which is recycled after the handoff call). both
		// copies share one backing allocation instead of one per address.
		ipBacking := make(net.IP, len(sourceIp4)+len(destinationIp4))
		sn := copy(ipBacking, sourceIp4)
		copy(ipBacking[sn:], destinationIp4)
		sourceIpCopy := ipBacking[:sn:sn]
		destinationIpCopy := ipBacking[sn:]

		switch ipProtocol4 {
		case ipProtocolNumberUdp:
			var udpPacket parsedUdp
			if !parseUdpPacket(sourceIp4, destinationIp4, transport, &udpPacket) {
				return nil, nil, fmt.Errorf("No support for protocol")
			}

			return &IpPath{
				Version:         int(ipVersion),
				Protocol:        IpProtocolUdp,
				SourceIp:        sourceIpCopy,
				SourcePort:      int(udpPacket.sourcePort),
				DestinationIp:   destinationIpCopy,
				DestinationPort: int(udpPacket.destinationPort),
			}, udpPacket.payload, nil
		case ipProtocolNumberTcp:
			var tcpPacket parsedTcp
			if !parseTcpPacket(sourceIp4, destinationIp4, transport, &tcpPacket) {
				return nil, nil, fmt.Errorf("No support for protocol")
			}

			return &IpPath{
				Version:         int(ipVersion),
				Protocol:        IpProtocolTcp,
				SourceIp:        sourceIpCopy,
				SourcePort:      int(tcpPacket.sourcePort),
				DestinationIp:   destinationIpCopy,
				DestinationPort: int(tcpPacket.destinationPort),
				SequenceNumber:  tcpPacket.seq,
				Syn:             tcpPacket.syn,
				Rst:             tcpPacket.rst,
				Fin:             tcpPacket.fin,
				Ack:             tcpPacket.ack,
			}, tcpPacket.payload, nil
		default:
			// icmp and the unsupported protocols are parsed out of line so
			// the hot tcp/udp dispatch is unchanged by icmp support
			return parseIcmpIpPath(4, ipProtocol4, sourceIpCopy, destinationIpCopy, transport)
		}
	case 6:
		ipProtocol6, sourceIp6, destinationIp6, transport, ok := parseIpv6(ipPacket)
		if !ok {
			return nil, nil, fmt.Errorf("No support for protocol")
		}

		// copy the ips so the ip path can be retained independently of the
		// shared packet buffer (which is recycled after the handoff call). both
		// copies share one backing allocation instead of one per address.
		ipBacking := make(net.IP, len(sourceIp6)+len(destinationIp6))
		sn := copy(ipBacking, sourceIp6)
		copy(ipBacking[sn:], destinationIp6)
		sourceIpCopy := ipBacking[:sn:sn]
		destinationIpCopy := ipBacking[sn:]

		switch ipProtocol6 {
		case ipProtocolNumberUdp:
			var udpPacket parsedUdp
			if !parseUdpPacket(sourceIp6, destinationIp6, transport, &udpPacket) {
				return nil, nil, fmt.Errorf("No support for protocol")
			}

			return &IpPath{
				Version:         int(ipVersion),
				Protocol:        IpProtocolUdp,
				SourceIp:        sourceIpCopy,
				SourcePort:      int(udpPacket.sourcePort),
				DestinationIp:   destinationIpCopy,
				DestinationPort: int(udpPacket.destinationPort),
			}, udpPacket.payload, nil
		case ipProtocolNumberTcp:
			var tcpPacket parsedTcp
			if !parseTcpPacket(sourceIp6, destinationIp6, transport, &tcpPacket) {
				return nil, nil, fmt.Errorf("No support for protocol")
			}

			return &IpPath{
				Version:         int(ipVersion),
				Protocol:        IpProtocolTcp,
				SourceIp:        sourceIpCopy,
				SourcePort:      int(tcpPacket.sourcePort),
				DestinationIp:   destinationIpCopy,
				DestinationPort: int(tcpPacket.destinationPort),
				SequenceNumber:  tcpPacket.seq,
				Syn:             tcpPacket.syn,
				Rst:             tcpPacket.rst,
				Fin:             tcpPacket.fin,
				Ack:             tcpPacket.ack,
			}, tcpPacket.payload, nil
		default:
			// icmp and the unsupported protocols are parsed out of line (see
			// the v4 branch)
			return parseIcmpIpPath(6, ipProtocol6, sourceIpCopy, destinationIpCopy, transport)
		}
	default:
		// no support for this version
		return nil, nil, fmt.Errorf("No support for ip version %d", ipVersion)
	}
}

// parseIcmpIpPath is the cold tail of ParseIpPathWithPayload: the icmp echo
// view, or the unsupported-protocol error. Split out so the hot tcp/udp
// dispatch is unchanged by icmp support (the upstream connect b31ec82df
// shape). Only echo request/reply parse (parseIcmpPacket); every other icmp
// type fails here, which is what lets an unreachable reach the dial-failure
// intercept instead. The acceptance is gated: the operator kill switch and
// the platform self-disable both restore the historical drop exactly.
//
//go:noinline
func parseIcmpIpPath(ipVersion int, ipProtocol ipProtocolNumber, sourceIp net.IP, destinationIp net.IP, transport []byte) (*IpPath, []byte, error) {
	switch ipProtocol {
	case ipProtocolNumberIcmp4, ipProtocolNumberIcmp6:
	default:
		return nil, nil, fmt.Errorf("No support for protocol %d", ipProtocol)
	}
	if (ipProtocol == ipProtocolNumberIcmp4) != (ipVersion == 4) {
		// the icmp variant must match the ip version
		return nil, nil, fmt.Errorf("No support for protocol %d", ipProtocol)
	}
	if !icmpEchoParsingEnabled(ipVersion) {
		return nil, nil, fmt.Errorf("No support for protocol %d", ipProtocol)
	}
	var icmp parsedIcmp
	if !parseIcmpPacket(ipVersion, sourceIp, destinationIp, transport, &icmp) {
		return nil, nil, fmt.Errorf("Unsupported or malformed icmp packet.")
	}
	// the echo identifier stands in for the client-side port: the source for
	// a request, the destination for a reply, so Reverse aligns the two
	// directions (see ICMP.md)
	ipPath := &IpPath{
		Version:       ipVersion,
		Protocol:      IpProtocolIcmp,
		SourceIp:      sourceIp,
		DestinationIp: destinationIp,
	}
	if icmp.echoRequest {
		ipPath.SourcePort = int(icmp.identifier)
	} else {
		ipPath.DestinationPort = int(icmp.identifier)
	}
	return ipPath, icmp.payload, nil
}

// func (self *IpPath) Copy() *IpPath {
// 	sourceIpCopy := make(net.IP, len(self.SourceIp))
// 	copy(sourceIpCopy, self.SourceIp)

// 	destinationIpCopy := make(net.IP, len(self.DestinationIp))
// 	copy(destinationIpCopy, self.DestinationIp)

// 	return &IpPath{
// 		Version:         self.Version,
// 		Protocol:        self.Protocol,
// 		SourceIp:        sourceIpCopy,
// 		SourcePort:      self.SourcePort,
// 		DestinationIp:   destinationIpCopy,
// 		DestinationPort: self.DestinationPort,
// 	}
// }

func (self *IpPath) SourceHostPort() string {
	return net.JoinHostPort(
		self.SourceIp.String(),
		strconv.Itoa(self.SourcePort),
	)
}

func (self *IpPath) DestinationHostPort() string {
	return net.JoinHostPort(
		self.DestinationIp.String(),
		strconv.Itoa(self.DestinationPort),
	)
}

func (self *IpPath) ToIp4Path() Ip4Path {
	var sourceIp [4]byte
	if self.SourceIp != nil {
		if sourceIp4 := self.SourceIp.To4(); sourceIp4 != nil {
			sourceIp = [4]byte(sourceIp4)
		}
	}
	var destinationIp [4]byte
	if self.DestinationIp != nil {
		if destinationIp4 := self.DestinationIp.To4(); destinationIp4 != nil {
			destinationIp = [4]byte(destinationIp4)
		}
	}
	return Ip4Path{
		Protocol:        self.Protocol,
		SourceIp:        sourceIp,
		SourcePort:      self.SourcePort,
		DestinationIp:   destinationIp,
		DestinationPort: self.DestinationPort,
	}
}

func (self *IpPath) ToIp6Path() Ip6Path {
	var sourceIp [16]byte
	if self.SourceIp != nil {
		if sourceIp6 := self.SourceIp.To16(); sourceIp6 != nil {
			sourceIp = [16]byte(sourceIp6)
		}
	}
	var destinationIp [16]byte
	if self.DestinationIp != nil {
		if destinationIp6 := self.DestinationIp.To16(); destinationIp6 != nil {
			destinationIp = [16]byte(destinationIp6)
		}
	}
	return Ip6Path{
		Protocol:        self.Protocol,
		SourceIp:        sourceIp,
		SourcePort:      self.SourcePort,
		DestinationIp:   destinationIp,
		DestinationPort: self.DestinationPort,
	}
}

func (self *IpPath) Source() *IpPath {
	return &IpPath{
		Protocol:   self.Protocol,
		Version:    self.Version,
		SourceIp:   self.SourceIp,
		SourcePort: self.SourcePort,
	}
}

func (self *IpPath) Destination() *IpPath {
	return &IpPath{
		Protocol:        self.Protocol,
		Version:         self.Version,
		DestinationIp:   self.DestinationIp,
		DestinationPort: self.DestinationPort,
	}
}

func (self *IpPath) Reverse() *IpPath {
	return &IpPath{
		Protocol:        self.Protocol,
		Version:         self.Version,
		SourceIp:        self.DestinationIp,
		SourcePort:      self.DestinationPort,
		DestinationIp:   self.SourceIp,
		DestinationPort: self.SourcePort,
	}
}

// comparable
type Ip4Path struct {
	Protocol        IpProtocol
	SourceIp        [4]byte
	SourcePort      int
	DestinationIp   [4]byte
	DestinationPort int
}

func (self *Ip4Path) Source() Ip4Path {
	return Ip4Path{
		Protocol:   self.Protocol,
		SourceIp:   self.SourceIp,
		SourcePort: self.SourcePort,
	}
}

func (self *Ip4Path) Destination() Ip4Path {
	return Ip4Path{
		Protocol:        self.Protocol,
		DestinationIp:   self.DestinationIp,
		DestinationPort: self.DestinationPort,
	}
}

// comparable
type Ip6Path struct {
	Protocol        IpProtocol
	SourceIp        [16]byte
	SourcePort      int
	DestinationIp   [16]byte
	DestinationPort int
}

func (self *Ip6Path) Source() Ip6Path {
	return Ip6Path{
		Protocol:   self.Protocol,
		SourceIp:   self.SourceIp,
		SourcePort: self.SourcePort,
	}
}

func (self *Ip6Path) Destination() Ip6Path {
	return Ip6Path{
		Protocol:        self.Protocol,
		DestinationIp:   self.DestinationIp,
		DestinationPort: self.DestinationPort,
	}
}

type UserLimited interface {
	LastActivityTime() time.Time
	Cancel()
}

type userLimited struct {
	mutex            sync.Mutex
	lastActivityTime time.Time
}

func newUserLimited() *userLimited {
	return &userLimited{
		lastActivityTime: time.Now(),
	}
}

func (self *userLimited) LastActivityTime() time.Time {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return self.lastActivityTime
}

func (self *userLimited) UpdateLastActivityTime() {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	self.lastActivityTime = time.Now()
}

func applyLruUserLimit[R UserLimited](resources []R, ulimit int, limitCallback func(R) bool) {
	// limit the total connections per source to avoid blowing up the ulimit
	if n := len(resources) - ulimit; 0 < n {
		resourceLastActivityTimes := map[UserLimited]time.Time{}
		for _, resource := range resources {
			resourceLastActivityTimes[resource] = resource.LastActivityTime()
		}
		// order by last activity time
		slices.SortFunc(resources, func(a R, b R) int {
			lastActivityTimeA := resourceLastActivityTimes[a]
			lastActivityTimeB := resourceLastActivityTimes[b]
			if lastActivityTimeA.Before(lastActivityTimeB) {
				return -1
			} else if lastActivityTimeB.Before(lastActivityTimeA) {
				return 1
			} else {
				return 0
			}
		})
		i := 0
		for _, resource := range resources {
			if limitCallback(resource) {
				i += 1
				resource.Cancel()
			}
			if n <= i {
				break
			}
		}
	}
}
