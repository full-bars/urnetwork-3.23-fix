package connect

// A provider's replies end to end: a real client, the real RemoteUserNatProvider
// and nat, and servers on loopback. Each request is sent once, so a lost first
// reply is not hidden by a retry. The tests read the wire themselves.

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/protocol"
)

const replyKeyTestTimeout = 15 * time.Second

// replyKeyWire counts what the provider writes toward the client.
type replyKeyWire struct {
	sealed      atomic.Int64
	application atomic.Int64
	control     atomic.Int64
}

func (self *replyKeyWire) record(message []byte) {
	var transferFrame protocol.TransferFrame
	if err := ProtoUnmarshal(message, &transferFrame); err != nil {
		return
	}
	if 0 < len(transferFrame.GetEncryptedTransferFrame()) {
		self.sealed.Add(1)
		return
	}
	pack := transferFrame.GetPack()
	if pack == nil && transferFrame.GetFrame().GetMessageType() == protocol.MessageType_TransferPack {
		pack = &protocol.Pack{}
		if err := ProtoUnmarshal(transferFrame.GetFrame().GetMessageBytes(), pack); err != nil {
			return
		}
	}
	for _, frame := range pack.GetFrames() {
		switch frame.GetMessageType() {
		case protocol.MessageType_IpIpPing, protocol.MessageType_IpIpPacketFromProvider:
			self.application.Add(1)
		case protocol.MessageType_TransferEncryptedControl:
			self.control.Add(1)
		}
	}
}

// replyKeyOob grants contracts in one provide mode and records the requests.
type replyKeyOob struct {
	grantingClientOob
	provideMode protocol.ProvideMode

	mutex    sync.Mutex
	requests []*protocol.CreateContract
}

func (self *replyKeyOob) SendControl(frames []*protocol.Frame, callback func([]*protocol.Frame, error)) {
	for _, frame := range frames {
		if message, err := FromFrame(frame); err == nil {
			if createContract, ok := message.(*protocol.CreateContract); ok {
				self.mutex.Lock()
				self.requests = append(self.requests, createContract)
				self.mutex.Unlock()
			}
		}
	}
	self.grantingClientOob.SendControl(frames, func(results []*protocol.Frame, err error) {
		for i, frame := range results {
			message, frameErr := FromFrame(frame)
			if frameErr != nil {
				continue
			}
			if result, ok := message.(*protocol.CreateContractResult); ok && result.Contract != nil {
				result.Contract.ProvideMode = self.provideMode
				if frame, frameErr := ToFrame(result, DefaultProtocolVersion); frameErr == nil {
					results[i] = frame
				}
			}
		}
		if callback != nil {
			callback(results, err)
		}
	})
}

func (self *replyKeyOob) contractRequests() []*protocol.CreateContract {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return append([]*protocol.CreateContract{}, self.requests...)
}

type replyKeyFixture struct {
	ctx         context.Context
	provider    *Client
	providerOob *replyKeyOob
	bw          *ProxyBandwidth
	wire        *replyKeyWire

	clientId    Id
	clientMode  EncryptionMode
	provideMode protocol.ProvideMode
	client      atomic.Pointer[Client]
	// what the client reads, nil while no client runs
	clientReceive atomic.Pointer[chan []byte]
	clientSend    chan []byte

	pings   chan struct{}
	packets chan []byte
}

// A provider in opportunistic mode, which is its default, and a client in
// clientMode whose contracts are granted in provideMode.
func newReplyKeyFixture(t *testing.T, clientMode EncryptionMode, provideMode protocol.ProvideMode) *replyKeyFixture {
	t.Helper()
	resetBackendDegradedState()
	ctx, cancel := context.WithCancel(context.Background())
	f := &replyKeyFixture{
		ctx:         ctx,
		wire:        &replyKeyWire{},
		bw:          &ProxyBandwidth{},
		clientId:    NewId(),
		clientMode:  clientMode,
		provideMode: provideMode,
		clientSend:  make(chan []byte),
		pings:       make(chan struct{}, 64),
		packets:     make(chan []byte, 64),
	}
	providerId := NewId()
	providerSend := make(chan []byte)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case message := <-providerSend:
				f.wire.record(message)
				receive := f.clientReceive.Load()
				if receive == nil {
					MessagePoolReturn(message)
					continue
				}
				select {
				case <-ctx.Done():
					return
				case *receive <- message:
				}
			}
		}
	}()

	// the companion contracts of a real client are in stream mode
	f.providerOob = &replyKeyOob{
		provideMode: protocol.ProvideMode_Stream,
		grantingClientOob: grantingClientOob{
			sourceId: providerId,
			settings: DefaultContractManagerSettings(),
			destSecretKey: func(Id) ([]byte, bool) {
				return f.client.Load().ContractManager().GetProvideSecretKey(protocol.ProvideMode_Stream)
			},
			destClientPublicKey: func(Id) []byte { return f.client.Load().ClientKeyManager().PublicKey() },
		},
	}
	f.provider = NewClient(ctx, providerId, f.providerOob, f.settings(EncryptionModeOpportunistic))
	f.attach(f.provider, providerSend, f.clientSend)
	f.startClient()

	nat := NewLocalUserNat(ctx, "reply-key-test", f.bw, DefaultLocalUserNatSettings())
	providerSettings := DefaultRemoteUserNatProviderSettings()
	providerSettings.EgressSecurityPolicyGenerator = func(context.Context, *SecurityPolicyStatsCollector) SecurityPolicy {
		return DisableSecurityPolicy()
	}
	provider := NewRemoteUserNatProvider(f.provider, nat, f.bw, providerSettings)
	t.Cleanup(func() {
		provider.Close()
		nat.Close()
		f.provider.Close()
		f.client.Load().Close()
		cancel()
	})
	return f
}

func (self *replyKeyFixture) settings(mode EncryptionMode) *ClientSettings {
	settings := DefaultClientSettings()
	settings.SendBufferSettings.MinResendInterval = 10 * time.Millisecond
	settings.EncryptionSettings.Mode = mode
	settings.EncryptionSettings.TlsTimeout = 30 * time.Second
	return settings
}

func (self *replyKeyFixture) attach(client *Client, send chan []byte, receive chan []byte) {
	client.RouteManager().UpdateTransport(newDataGatewayTransport(), []Route{send})
	client.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{receive})
	blackholeControlId(self.ctx, client.RouteManager())
	client.ContractManager().SetProvideModes(map[protocol.ProvideMode]bool{
		protocol.ProvideMode_Network: true,
		protocol.ProvideMode_Public:  true,
		protocol.ProvideMode_Stream:  true,
	})
}

// startClient runs a client process. A second call is a restart. It keeps what
// a client stores, which is its id and its keys, and no session or sequence.
func (self *replyKeyFixture) startClient() {
	oob := &replyKeyOob{
		provideMode: self.provideMode,
		grantingClientOob: grantingClientOob{
			sourceId: self.clientId,
			settings: DefaultContractManagerSettings(),
			destSecretKey: func(Id) ([]byte, bool) {
				return self.provider.ContractManager().GetProvideSecretKey(self.provideMode)
			},
			destClientPublicKey: func(Id) []byte { return self.provider.ClientKeyManager().PublicKey() },
		},
	}
	settings := self.settings(self.clientMode)
	previous := self.client.Load()
	if previous != nil {
		settings.ClientKeySeed = previous.ClientKeyManager().Seed()
	}
	client := NewClient(self.ctx, self.clientId, oob, settings)
	if previous != nil {
		client.ContractManager().LoadProvideSecretKeys(previous.ContractManager().GetProvideSecretKeys())
	}
	self.client.Store(client)
	receive := make(chan []byte, 1024)
	self.attach(client, self.clientSend, receive)
	client.AddReceiveCallback(func(_ TransferPath, frames []*protocol.Frame, _ Peer) {
		for _, frame := range frames {
			switch frame.MessageType {
			case protocol.MessageType_IpIpPing:
				self.pings <- struct{}{}
			case protocol.MessageType_IpIpPacketFromProvider:
				if message, err := FromFrame(frame); err == nil {
					self.packets <- append([]byte{}, message.(*protocol.IpPacketFromProvider).IpPacket.PacketBytes...)
				}
			}
		}
	})
	self.clientReceive.Store(&receive)
}

func (self *replyKeyFixture) send(t *testing.T, message proto.Message) {
	t.Helper()
	frame, err := ToFrame(message, DefaultProtocolVersion)
	if err != nil {
		t.Fatal(err)
	}
	if !self.client.Load().SendWithTimeout(frame, DestinationId(self.provider.ClientId()), func(error) {}, 30*time.Second) {
		t.Fatal("the request was not sent")
	}
}

func (self *replyKeyFixture) sendPacket(t *testing.T, packet []byte) {
	t.Helper()
	self.send(t, &protocol.IpPacketToProvider{IpPacket: &protocol.IpPacket{PacketBytes: MessagePoolCopy(packet)}})
}

func (self *replyKeyFixture) expectPing(t *testing.T, within time.Duration) {
	t.Helper()
	select {
	case <-self.pings:
	case <-time.After(within):
		t.Fatalf("no echo (plaintext application frames on the wire: %d)", self.wire.application.Load())
	}
}

func (self *replyKeyFixture) expectPacket(t *testing.T, version int, ipProtocol IpProtocol) []byte {
	t.Helper()
	select {
	case packet := <-self.packets:
		ipPath, err := ParseIpPath(packet)
		if err != nil {
			t.Fatal(err)
		}
		if ipPath.Version != version || ipPath.Protocol != ipProtocol {
			t.Fatalf("the reply is %+v, want version %d and protocol %v", ipPath, version, ipProtocol)
		}
		return packet
	case <-time.After(replyKeyTestTimeout):
		t.Fatalf("no reply (plaintext application frames on the wire: %d)", self.wire.application.Load())
		return nil
	}
}

func replyKeyTestIpv4Udp(srcPort int, dstPort int, payload []byte) []byte {
	packet, transport := ipTransportPacket(&IpPath{
		Version:       4,
		SourceIp:      net.IPv4(10, 0, 0, 9).To4(),
		DestinationIp: net.IPv4(127, 0, 0, 1).To4(),
	}, ipProtocolNumberUdp, UdpHeaderSize+len(payload))
	binary.BigEndian.PutUint16(transport[0:2], uint16(srcPort))
	binary.BigEndian.PutUint16(transport[2:4], uint16(dstPort))
	binary.BigEndian.PutUint16(transport[4:6], uint16(len(transport)))
	copy(transport[UdpHeaderSize:], payload)
	return packet
}

func replyKeyTestIpv4Tcp(srcPort int, dstPort int, flags byte, seq uint32) []byte {
	packet, transport := ipTransportPacket(&IpPath{
		Version:       4,
		SourceIp:      net.IPv4(10, 0, 0, 9).To4(),
		DestinationIp: net.IPv4(127, 0, 0, 1).To4(),
	}, ipProtocolNumberTcp, TcpHeaderSizeWithoutExtensions)
	binary.BigEndian.PutUint16(transport[0:2], uint16(srcPort))
	binary.BigEndian.PutUint16(transport[2:4], uint16(dstPort))
	binary.BigEndian.PutUint32(transport[4:8], seq)
	transport[12] = 5 << 4
	transport[13] = flags
	binary.BigEndian.PutUint16(transport[14:16], 65535)
	return packet
}

// replyKeyRequest sends one request of a kind and waits for its reply.
type replyKeyRequest struct {
	name    string
	version int
	run     func(t *testing.T, f *replyKeyFixture)
}

func replyKeyLoopback(version int) string {
	if version == 6 {
		return "::1"
	}
	return "127.0.0.1"
}

func replyKeyRequests() []replyKeyRequest {
	requests := []replyKeyRequest{{name: "ping", run: func(t *testing.T, f *replyKeyFixture) {
		f.send(t, &protocol.IpPing{})
		f.expectPing(t, replyKeyTestTimeout)
	}}}
	for _, version := range []int{4, 6} {
		host := replyKeyLoopback(version)
		requests = append(requests,
			replyKeyRequest{name: fmt.Sprintf("udp%d", version), run: func(t *testing.T, f *replyKeyFixture) {
				server, err := net.ListenPacket("udp", net.JoinHostPort(host, "0"))
				if err != nil {
					t.Skip(err)
				}
				defer server.Close()
				go func() {
					buffer := make([]byte, 2048)
					for {
						n, address, err := server.ReadFrom(buffer)
						if err != nil {
							return
						}
						server.WriteTo(buffer[:n], address)
					}
				}()
				port := server.LocalAddr().(*net.UDPAddr).Port
				packet := replyKeyTestIpv4Udp(42001, port, []byte("hello"))
				if version == 6 {
					packet = testIpv6Udp("fd00::9", host, nil, 42001, port, []byte("hello"))
				}
				f.sendPacket(t, packet)
				reply := f.expectPacket(t, version, IpProtocolUdp)
				if got := uint64(len(reply)); f.bw.BillableRx.Load() != got {
					t.Fatalf("billable return bytes = %d, want the %d bytes of the one reply", f.bw.BillableRx.Load(), got)
				}
			}},
			replyKeyRequest{name: fmt.Sprintf("tcp%d", version), run: func(t *testing.T, f *replyKeyFixture) {
				server, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
				if err != nil {
					t.Skip(err)
				}
				defer server.Close()
				port := server.Addr().(*net.TCPAddr).Port
				const syn, ack = 0x02, 0x10
				packet := replyKeyTestIpv4Tcp(42002, port, syn, 1000)
				if version == 6 {
					packet = testIpv6Tcp("fd00::9", host, nil, 42002, port, syn, 1000, nil)
				}
				f.sendPacket(t, packet)
				reply := f.expectPacket(t, version, IpProtocolTcp)
				headerByteCount := Ipv4HeaderSizeWithoutExtensions
				if version == 6 {
					headerByteCount = Ipv6HeaderSize
				}
				if flags := reply[headerByteCount+13]; flags&(syn|ack) != syn|ack {
					t.Fatalf("the reply has flags %#x, want a syn ack", flags)
				}
			}},
			replyKeyRequest{name: fmt.Sprintf("icmp%d", version), run: func(t *testing.T, f *replyKeyFixture) {
				resetIcmpGate(t)
				if !pingGroupRangePermits(t) {
					t.Skip("the kernel refuses unprivileged icmp sockets here (ping_group_range)")
				}
				packet := testIcmp4EchoPacket("10.0.0.9", host, icmp4TypeEchoRequest, 0x5150, 7, []byte("hello"))
				if version == 6 {
					packet = testingIcmp6EchoPacket("fd00::9", host, 0x5150, 7, []byte("hello"))
				}
				f.sendPacket(t, packet)
				f.expectPacket(t, version, IpProtocolIcmp)
			}},
		)
	}
	return requests
}

// Every kind of first reply reaches every kind of client, in both provide
// modes. A client that requires encryption sees no application frame in
// plaintext.
func TestProviderFirstReplyReachesTheClient(t *testing.T) {
	for _, mode := range []EncryptionMode{EncryptionModeRequired, EncryptionModeOpportunistic, EncryptionModeOff} {
		for _, provideMode := range []protocol.ProvideMode{protocol.ProvideMode_Public, protocol.ProvideMode_Network} {
			for _, request := range replyKeyRequests() {
				t.Run(fmt.Sprintf("%v/%v/%s", mode, provideMode, request.name), func(t *testing.T) {
					f := newReplyKeyFixture(t, mode, provideMode)
					request.run(t, f)
					if mode == EncryptionModeRequired {
						if n := f.wire.application.Load(); n != 0 {
							t.Fatalf("%d application frames crossed the wire in plaintext", n)
						}
						if f.wire.sealed.Load() == 0 || f.wire.control.Load() == 0 {
							t.Fatalf("the tap read %d sealed messages and %d handshake frames, want both",
								f.wire.sealed.Load(), f.wire.control.Load())
						}
					}
					// the payer rule: a provider's return is always a companion of
					// the client's contract
					requests := f.providerOob.contractRequests()
					if len(requests) == 0 {
						t.Fatal("the provider asked for no contract")
					}
					for _, createContract := range requests {
						if !createContract.Companion || createContract.GetForceStream() {
							t.Fatalf("the provider asked for contract %+v, want a companion", createContract)
						}
					}
				})
			}
		}
	}
}
