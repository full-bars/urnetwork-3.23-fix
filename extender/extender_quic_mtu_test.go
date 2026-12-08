package extender

import (
	"context"
	"crypto/tls"
	"net"
	"sync/atomic"
	"testing"
	"time"

	quic "github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"

	"github.com/urnetwork/connect"
)

// The smallest datagram payload QUIC requires every path to carry is 1200
// bytes (RFC 9000), fixed here so the test does not follow the setting it
// checks.
// A client endpoint on a path that carries no datagram larger than
// maxByteCount, either way, as one with IPv6's least MTU does.
type testQuicMtuEndpoint struct {
	net.PacketConn
	maxByteCount int
	// datagrams the path did not carry, to and from the extender
	lostToCount   atomic.Int64
	lostFromCount atomic.Int64
}

func (self *testQuicMtuEndpoint) ReadFrom(b []byte) (int, net.Addr, error) {
	for {
		n, addr, err := self.PacketConn.ReadFrom(b)
		if err != nil || n <= self.maxByteCount {
			return n, addr, err
		}
		// only a long header datagram (Initial or Handshake) is part of the
		// handshake, a probe the server sends after it has a short header
		if 0 != n && 0 != b[0]&0x80 {
			self.lostFromCount.Add(1)
		}
	}
}

func (self *testQuicMtuEndpoint) WriteTo(b []byte, addr net.Addr) (int, error) {
	if self.maxByteCount < len(b) {
		if 0 != len(b) && 0 != b[0]&0x80 {
			self.lostToCount.Add(1)
		}
		return len(b), nil
	}
	return self.PacketConn.WriteTo(b, addr)
}

// A client on a path that carries only the smallest QUIC datagrams completes a
// handshake with the extender: none of the handshake's datagrams is larger,
// the extender's certificate flight included.
func TestExtenderQuicHandshakeFitsTheSmallestMtu(t *testing.T) {
	fixture := newExtenderFixture(t, "127.0.0.1", func(*ExtenderSettings) {})
	udpAddr, err := net.ResolveUDPAddr("udp", fixture.authority(fixture.quicPort))
	if err != nil {
		t.Fatal(err)
	}
	packetConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	endpoint := &testQuicMtuEndpoint{PacketConn: packetConn, maxByteCount: 1200}
	transport := &quic.Transport{Conn: endpoint}
	t.Cleanup(func() {
		transport.Close()
		packetConn.Close()
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := transport.Dial(
		ctx,
		udpAddr,
		&tls.Config{
			InsecureSkipVerify: true, // the fixture's self-signed carrier leaf
			MinVersion:         tls.VersionTLS13,
			NextProtos:         []string{http3.NextProtoH3},
		},
		&quic.Config{
			InitialPacketSize:       connect.H3InitialPacketByteCount,
			DisablePathMTUDiscovery: true,
		},
	)
	if err != nil {
		t.Fatalf("handshake: %v (%d datagrams lost to the extender, %d from it)", err, endpoint.lostToCount.Load(), endpoint.lostFromCount.Load())
	}
	// the handshake's datagrams only: a probe the server sends after it, which
	// this client's path would drop, is not part of the handshake
	lostTo, lostFrom := endpoint.lostToCount.Load(), endpoint.lostFromCount.Load()
	conn.CloseWithError(0, "")
	if lostTo != 0 || lostFrom != 0 {
		t.Fatalf("datagrams lost to the extender = %d, from it = %d, want none", lostTo, lostFrom)
	}
}
