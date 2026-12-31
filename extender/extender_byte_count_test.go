package extender

import (
	"context"
	"io"
	"net"
	"net/http"
	"runtime"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/net/ipv4"

	quic "github.com/quic-go/quic-go"

	"github.com/urnetwork/connect"
)

// quic-go keeps ECN, DF and batching only for a conn that satisfies its
// interface, and reads through this wrapper only when it has ReadBatch.
var _ quic.OOBCapablePacketConn = (*extenderCountedUdpConn)(nil)
var _ interface {
	ReadBatch(ms []ipv4.Message, flags int) (int, error)
} = (*extenderCountedUdpConn)(nil)

func byteCountOf(server *ExtenderServer, service string, carrier string) ExtenderByteCount {
	return server.ServiceByteCounts()[ExtenderByteKey{Service: service, Carrier: carrier}]
}

// The bytes of a service stream are visible while the stream is open, on every
// socket carrier, under the service that moved them, and they never enter the
// relay counts.
func TestExtenderServiceBytesAreCountedWhileTheStreamIsOpen(t *testing.T) {
	const requestByteCount, replyByteCount = 20000, 50000
	// the handler says when it has moved everything, and holds the stream open
	moved := make(chan struct{})
	serve := func(conn net.Conn) {
		if _, err := io.ReadFull(conn, make([]byte, requestByteCount)); err != nil {
			return
		}
		if _, err := conn.Write(make([]byte, replyByteCount)); err != nil {
			return
		}
		moved <- struct{}{}
		io.Copy(io.Discard, conn)
	}
	fixture := newExtenderFixture(t, "127.0.0.1", func(settings *ExtenderSettings) {
		settings.GossipConnHandler = serve
		settings.FeedConnHandler = serve
	})
	services := map[string]uint32{
		ExtenderByteServiceGossip: connect.ExtenderServiceGossip,
		ExtenderByteServiceFeed:   connect.ExtenderServiceFeed,
	}
	carriers := map[string]string{
		connect.ExtenderCarrierTcp:  ExtenderCarrierTcp443,
		connect.ExtenderCarrierQuic: extenderCarrierPortLabel(connect.ExtenderConnectModeQuic, fixture.quicPort),
		connect.ExtenderCarrierDns:  extenderCarrierPortLabel(connect.ExtenderConnectModeDns, fixture.dnsPort),
	}
	for carrier, label := range carriers {
		for name, service := range services {
			func() {
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()
				conn, _, err := connect.DialExtender(ctx, fixture.connectSettings(), fixture.extenderConfig(carrier),
					&connect.ExtenderDial{Service: service})
				if err != nil {
					t.Fatalf("%s %s: %v", carrier, name, err)
				}
				defer conn.Close()
				if _, err := conn.Write(make([]byte, requestByteCount)); err != nil {
					t.Fatalf("%s %s: %v", carrier, name, err)
				}
				if _, err := io.ReadFull(conn, make([]byte, replyByteCount)); err != nil {
					t.Fatalf("%s %s: %v", carrier, name, err)
				}
				<-moved
				got := byteCountOf(fixture.server, name, label)
				if got.IngressBytes < requestByteCount || requestByteCount+4096 < got.IngressBytes ||
					got.EgressBytes < replyByteCount || replyByteCount+8192 < got.EgressBytes {
					t.Errorf("%s %s = %+v, want a little over %d in and %d out", label, name, got, requestByteCount, replyByteCount)
				}
				// a datagram is counted when its send call returns, which can be after
				// the client has read it, so the rest may take a moment to show
				other := byteCountOf(fixture.server, ExtenderByteServiceOther, label)
				for (other.IngressBytes == 0 || other.EgressBytes == 0) && ctx.Err() == nil {
					runtime.Gosched()
					other = byteCountOf(fixture.server, ExtenderByteServiceOther, label)
				}
				if other.IngressBytes == 0 || other.EgressBytes == 0 {
					t.Errorf("%s: the handshake is not counted: %+v", label, other)
				}
			}()
		}
	}
	if stats := fixture.server.Stats(); stats.IngressByteCount != 0 || stats.EgressByteCount != 0 {
		t.Errorf("service bytes entered the relay totals: %+v", stats)
	}
	for carrier, stats := range fixture.server.CarrierByteStats(time.Now()) {
		if stats.IngressBytes != 0 || stats.EgressBytes != 0 {
			t.Errorf("service bytes entered the relay count of %s: %+v", carrier, stats)
		}
	}
}

// A forward is counted on both sides, and the relay counters keep meaning the
// relayed payload alone.
func TestExtenderForwardBytesAreCountedOnBothSides(t *testing.T) {
	fixture := newExtenderFixture(t, "127.0.0.1", nil)
	client := connect.NewExtenderHttpClient(fixture.connectSettings(), fixture.extenderConfig(connect.ExtenderCarrierTcp))
	response, err := client.Get("https://dest.example/hello")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	client.CloseIdleConnections()
	fixture.server.CloseAndWait()

	relayed := fixture.server.CarrierByteStats(time.Now())[ExtenderCarrierTcp443]
	outbound := byteCountOf(fixture.server, ExtenderByteServiceForward, ExtenderByteOutbound)
	clientSide := byteCountOf(fixture.server, ExtenderByteServiceForward, ExtenderCarrierTcp443)
	if relayed.IngressBytes == 0 || relayed.EgressBytes == 0 {
		t.Fatalf("nothing was relayed: %+v", relayed)
	}
	// what came back from the destination is what the relay counted out
	if outbound.IngressBytes != relayed.EgressBytes {
		t.Errorf("received from the destination %d, relayed out %d", outbound.IngressBytes, relayed.EgressBytes)
	}
	if outbound.EgressBytes == 0 || relayed.IngressBytes < outbound.EgressBytes {
		t.Errorf("sent to the destination %d, relayed in %d", outbound.EgressBytes, relayed.IngressBytes)
	}
	// the client side also carries the outer tls
	if clientSide.IngressBytes <= relayed.IngressBytes || clientSide.EgressBytes == 0 {
		t.Errorf("client side %+v, relayed in %d", clientSide, relayed.IngressBytes)
	}
}

// Every byte of an accepted connection is in exactly one count, whatever the
// connection turns out to be.
func TestExtenderClientConnBytesMoveToTheNamedService(t *testing.T) {
	server := &ExtenderServer{settings: DefaultExtenderSettings()}
	for _, carrier := range []string{ExtenderCarrierTcp443, connect.ExtenderCarrierWebRtc} {
		local, peer := net.Pipe()
		ctx, conn := server.countClientConn(withExtenderCarrier(context.Background(), carrier), local)
		move := func(in int, out int) {
			t.Helper()
			go peer.Write(make([]byte, in))
			if _, err := io.ReadFull(conn, make([]byte, in)); err != nil {
				t.Fatal(err)
			}
			go io.ReadFull(peer, make([]byte, out))
			if _, err := conn.Write(make([]byte, out)); err != nil {
				t.Fatal(err)
			}
		}
		move(100, 200)
		extenderContextClientBytes(ctx).setService(extenderByteGossip)
		move(3000, 4000)
		if got := byteCountOf(server, ExtenderByteServiceOther, carrier); got != (ExtenderByteCount{100, 200}) {
			t.Errorf("%s other = %+v", carrier, got)
		}
		if got := byteCountOf(server, ExtenderByteServiceGossip, carrier); got != (ExtenderByteCount{3000, 4000}) {
			t.Errorf("%s gossip = %+v", carrier, got)
		}
		local.Close()
		peer.Close()
	}
}

// The rest of a udp socket is what no service claimed, and a write counted
// before its packets left never makes it go down.
func TestExtenderSocketRestNeverGoesDown(t *testing.T) {
	server := &ExtenderServer{settings: DefaultExtenderSettings()}
	counts := &server.byteCounts
	socket := &counts.sockets[extenderCarrierUdp443Index]
	feed := &counts.carriers[extenderCarrierUdp443Index][extenderByteFeed]
	other := func() ExtenderByteCount {
		return byteCountOf(server, ExtenderByteServiceOther, ExtenderCarrierUdp443)
	}
	socket.add(1200, 1300)
	feed.add(200, 0)
	if got := other(); got != (ExtenderByteCount{1000, 1300}) {
		t.Fatalf("rest = %+v", got)
	}
	// a stream write is counted, its packets have not left
	feed.add(0, 5000)
	if got := other(); got != (ExtenderByteCount{1000, 1300}) {
		t.Fatalf("rest went down: %+v", got)
	}
	socket.add(0, 5400)
	if got := other(); got != (ExtenderByteCount{1000, 1700}) {
		t.Fatalf("rest = %+v, want what the socket moved beyond the stream", got)
	}
}

// Each path quic-go or the dns translation can use on the socket is counted once.
func TestExtenderCountedUdpConnCountsEveryPath(t *testing.T) {
	listen := func() *net.UDPConn {
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		return conn
	}
	server := &ExtenderServer{settings: DefaultExtenderSettings()}
	local, peer := listen(), listen()
	counted := server.countSocket(extenderCarrierUdp443Index, local).(*extenderCountedUdpConn)
	peerAddr := peer.LocalAddr().(*net.UDPAddr)
	if _, err := counted.WriteTo(make([]byte, 100), peerAddr); err != nil {
		t.Fatal(err)
	}
	if _, _, err := counted.WriteMsgUDP(make([]byte, 50), nil, peerAddr); err != nil {
		t.Fatal(err)
	}
	send := func(byteCount int) {
		if _, err := peer.WriteTo(make([]byte, byteCount), counted.LocalAddr()); err != nil {
			t.Fatal(err)
		}
	}
	buffer := make([]byte, 2048)
	send(10)
	if _, _, err := counted.ReadFrom(buffer); err != nil {
		t.Fatal(err)
	}
	send(20)
	if _, _, _, _, err := counted.ReadMsgUDP(buffer, nil); err != nil {
		t.Fatal(err)
	}
	send(30)
	if _, err := counted.ReadBatch([]ipv4.Message{{Buffers: [][]byte{buffer}}}, 0); err != nil {
		t.Fatal(err)
	}
	if got := server.byteCounts.sockets[extenderCarrierUdp443Index].Count(); got != (ExtenderByteCount{60, 150}) {
		t.Fatalf("socket = %+v, want 60 in and 150 out", got)
	}
}

// A plain dns query on the dns carrier counts as dns.
func TestExtenderDnsQueryBytesAreCounted(t *testing.T) {
	fixture := newExtenderFixture(t, "127.0.0.1", func(settings *ExtenderSettings) {
		settings.DnsForward = func(ctx context.Context, qType dnsmessage.Type, name string) ([]byte, bool) {
			return make([]byte, 64), true
		}
	})
	builder := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: 7, RecursionDesired: true})
	if err := builder.StartQuestions(); err != nil {
		t.Fatal(err)
	}
	if err := builder.Question(dnsmessage.Question{
		Name: dnsmessage.MustNewName("site.example."), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET,
	}); err != nil {
		t.Fatal(err)
	}
	query, err := builder.Finish()
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("udp4", fixture.authority(fixture.dnsPort))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(20 * time.Second))
	if _, err := conn.Write(query); err != nil {
		t.Fatal(err)
	}
	if n, err := conn.Read(make([]byte, 2048)); err != nil || n != 64 {
		t.Fatalf("answer = %d bytes, %v", n, err)
	}
	fixture.server.CloseAndWait()
	label := extenderCarrierPortLabel(connect.ExtenderConnectModeDns, fixture.dnsPort)
	if got := byteCountOf(fixture.server, ExtenderByteServiceDns, label); got != (ExtenderByteCount{uint64(len(query)), 64}) {
		t.Fatalf("dns = %+v, want %d in and 64 out", got, len(query))
	}
}

// The site a prober is shown counts as proxy, on the prober's side over tcp and
// over h3, and on the site's side.
func TestExtenderProxiedSiteBytesAreCounted(t *testing.T) {
	fixture := newExtenderFixture(t, "127.0.0.1", nil)
	server := fixture.server
	client := newRawExtenderHttpClientWithServerName(fixture, testSpoofName, nil)
	response, err := client.Get("https://" + testSpoofName + "/bytes?n=30000")
	if err != nil {
		t.Fatal(err)
	}
	if n, err := io.Copy(io.Discard, response.Body); err != nil || n != 30000 {
		t.Fatalf("site body = %d bytes, %v", n, err)
	}
	response.Body.Close()
	client.CloseIdleConnections()
	server.CloseAndWait()
	if got := byteCountOf(server, ExtenderByteServiceProxy, ExtenderCarrierTcp443); got.EgressBytes < 30000 {
		t.Errorf("tcp proxy = %+v, want at least 30000 out", got)
	}
	// the request is read before the connection's service is known, so it is
	// usually counted as other
	proxy := byteCountOf(server, ExtenderByteServiceProxy, ExtenderCarrierTcp443)
	other := byteCountOf(server, ExtenderByteServiceOther, ExtenderCarrierTcp443)
	if proxy.IngressBytes+other.IngressBytes == 0 {
		t.Errorf("the request was not counted: proxy %+v, other %+v", proxy, other)
	}
	if got := byteCountOf(server, ExtenderByteServiceProxy, ExtenderByteOutbound); got.IngressBytes < 30000 || got.EgressBytes == 0 {
		t.Errorf("site side = %+v, want at least 30000 in", got)
	}

	h3Request, err := http.NewRequest(http.MethodGet, "https://site.example/", nil)
	if err != nil {
		t.Fatal(err)
	}
	h3Request.ProtoMajor = 3
	h3Request = h3Request.WithContext(newExtenderRequestContextWithCarrier(context.Background(), "", ExtenderCarrierUdp443))
	server.countStreamBytes(h3Request, extenderByteProxy, 11, 22)
	if got := byteCountOf(server, ExtenderByteServiceProxy, ExtenderCarrierUdp443); got != (ExtenderByteCount{11, 22}) {
		t.Errorf("h3 proxy = %+v", got)
	}
	// a tcp request is counted at its socket, so its payload is not added again
	h1Request := h3Request.Clone(h3Request.Context())
	h1Request.ProtoMajor = 1
	server.countStreamBytes(h1Request, extenderByteProxy, 11, 22)
	if got := byteCountOf(server, ExtenderByteServiceProxy, ExtenderCarrierUdp443); got != (ExtenderByteCount{11, 22}) {
		t.Errorf("a tcp request added stream bytes: %+v", got)
	}
}
