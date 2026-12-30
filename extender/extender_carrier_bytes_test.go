package extender

import (
	"context"
	"io"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect"
)

// Each relayed byte is counted once on its carrier, on the side it travelled, and
// the carriers always sum to the totals.
func TestExtenderRelayCountsBytesPerCarrier(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		settings := DefaultExtenderSettings()
		server := &ExtenderServer{settings: settings}
		cases := []struct {
			carrier string
			in, out int
		}{
			{ExtenderCarrierTcp443, 100, 40},
			{ExtenderCarrierUdp443, 7, 900},
			{ExtenderCarrierUdp4053, 55, 66},
			{ExtenderCarrierUdp53, 1, 2},
		}
		for _, tc := range cases {
			clientConn, clientPeer := net.Pipe()
			forwardConn, forwardPeer := net.Pipe()
			ctx, cancel := context.WithCancel(newExtenderRequestContextWithCarrier(context.Background(), "", tc.carrier))
			done := make(chan struct{})
			go func() {
				defer close(done)
				server.relay(ctx, cancel, clientConn, forwardConn)
			}()
			go clientPeer.Write(make([]byte, tc.in))
			if _, err := io.ReadFull(forwardPeer, make([]byte, tc.in)); err != nil {
				t.Fatal(err)
			}
			go forwardPeer.Write(make([]byte, tc.out))
			if _, err := io.ReadFull(clientPeer, make([]byte, tc.out)); err != nil {
				t.Fatal(err)
			}
			cancel()
			<-done
			clientPeer.Close()
			forwardPeer.Close()
		}
		stats := server.CarrierByteStats(time.Now())
		var sumIn, sumOut uint64
		for _, tc := range cases {
			got := stats[tc.carrier]
			if got.IngressBytes != uint64(tc.in) || got.EgressBytes != uint64(tc.out) {
				t.Errorf("%s: in %d out %d, want in %d out %d", tc.carrier, got.IngressBytes, got.EgressBytes, tc.in, tc.out)
			}
			if got.ConnsTotal != 1 || got.LiveConns != 0 {
				t.Errorf("%s: conns total %d live %d, want 1 and 0", tc.carrier, got.ConnsTotal, got.LiveConns)
			}
			sumIn += got.IngressBytes
			sumOut += got.EgressBytes
		}
		if sumIn != uint64(server.ingressByteCount.Load()) || sumOut != uint64(server.egressByteCount.Load()) {
			t.Errorf("carriers sum to in %d out %d, totals are in %d out %d", sumIn, sumOut, server.ingressByteCount.Load(), server.egressByteCount.Load())
		}
	})
}

type mockAddrConn struct {
	net.Conn
	remote net.Addr
}

func (c *mockAddrConn) RemoteAddr() net.Addr {
	return c.remote
}

// Relayed traffic splits bytes and connection counts by IP family.
func TestExtenderRelayCountsBytesPerFamily(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		settings := DefaultExtenderSettings()
		server := &ExtenderServer{settings: settings}

		cases := []struct {
			carrier  string
			remoteIP string
			family   string
			in, out  int
		}{
			{ExtenderCarrierTcp443, "192.0.2.1", "v4", 120, 80},
			{ExtenderCarrierTcp443, "2001:db8::1", "v6", 60, 40},
			{ExtenderCarrierUdp443, "192.0.2.2", "v4", 200, 100},
			{ExtenderCarrierUdp443, "2001:db8::2", "v6", 300, 150},
		}

		for _, tc := range cases {
			clientConn, clientPeer := net.Pipe()
			forwardConn, forwardPeer := net.Pipe()
			wrappedClient := &mockAddrConn{
				Conn:   clientConn,
				remote: &net.TCPAddr{IP: net.ParseIP(tc.remoteIP), Port: 12345},
			}
			ctx, cancel := context.WithCancel(newExtenderRequestContextWithCarrier(context.Background(), "", tc.carrier))
			done := make(chan struct{})
			go func() {
				defer close(done)
				server.relay(ctx, cancel, wrappedClient, forwardConn)
			}()
			go clientPeer.Write(make([]byte, tc.in))
			if _, err := io.ReadFull(forwardPeer, make([]byte, tc.in)); err != nil {
				t.Fatal(err)
			}
			go forwardPeer.Write(make([]byte, tc.out))
			if _, err := io.ReadFull(clientPeer, make([]byte, tc.out)); err != nil {
				t.Fatal(err)
			}
			cancel()
			<-done
			clientPeer.Close()
			forwardPeer.Close()
		}

		stats := server.CarrierByteStats(time.Now())

		// tcp-443 checks
		tcp := stats[ExtenderCarrierTcp443]
		if tcp.IngressBytes != 180 || tcp.EgressBytes != 120 {
			t.Errorf("tcp-443 total in %d out %d, want 180 and 120", tcp.IngressBytes, tcp.EgressBytes)
		}
		if tcp.IngressBytesV4 != 120 || tcp.EgressBytesV4 != 80 {
			t.Errorf("tcp-443 v4 in %d out %d, want 120 and 80", tcp.IngressBytesV4, tcp.EgressBytesV4)
		}
		if tcp.IngressBytesV6 != 60 || tcp.EgressBytesV6 != 40 {
			t.Errorf("tcp-443 v6 in %d out %d, want 60 and 40", tcp.IngressBytesV6, tcp.EgressBytesV6)
		}
		if tcp.ConnsTotal != 2 || tcp.ConnsTotalV4 != 1 || tcp.ConnsTotalV6 != 1 {
			t.Errorf("tcp-443 conns total %d (v4: %d, v6: %d), want 2 (1, 1)", tcp.ConnsTotal, tcp.ConnsTotalV4, tcp.ConnsTotalV6)
		}
		if tcp.LiveConns != 0 || tcp.LiveConnsV4 != 0 || tcp.LiveConnsV6 != 0 {
			t.Errorf("tcp-443 live conns %d (v4: %d, v6: %d), want 0 (0, 0)", tcp.LiveConns, tcp.LiveConnsV4, tcp.LiveConnsV6)
		}

		// udp-443 checks
		udp := stats[ExtenderCarrierUdp443]
		if udp.IngressBytes != 500 || udp.EgressBytes != 250 {
			t.Errorf("udp-443 total in %d out %d, want 500 and 250", udp.IngressBytes, udp.EgressBytes)
		}
		if udp.IngressBytesV4 != 200 || udp.EgressBytesV4 != 100 {
			t.Errorf("udp-443 v4 in %d out %d, want 200 and 100", udp.IngressBytesV4, udp.EgressBytesV4)
		}
		if udp.IngressBytesV6 != 300 || udp.EgressBytesV6 != 150 {
			t.Errorf("udp-443 v6 in %d out %d, want 300 and 150", udp.IngressBytesV6, udp.EgressBytesV6)
		}
		if udp.ConnsTotal != 2 || udp.ConnsTotalV4 != 1 || udp.ConnsTotalV6 != 1 {
			t.Errorf("udp-443 conns total %d (v4: %d, v6: %d), want 2 (1, 1)", udp.ConnsTotal, udp.ConnsTotalV4, udp.ConnsTotalV6)
		}
	})
}

// A reader that runs between a relay's aggregate and family updates must still
// report a total that matches its family split.
func TestCarrierByteStatsTotalsMatchFamilySplit(t *testing.T) {
	server := &ExtenderServer{settings: DefaultExtenderSettings()}
	idx, ok := extenderCarrierPortIndex(ExtenderCarrierTcp443)
	if !ok {
		t.Fatal("tcp-443 has no carrier index")
	}
	// the family counters already hold bytes the aggregate has not seen yet
	server.ingressByteCountByCarrierV4[idx].Add(100)
	server.egressByteCountByCarrierV6[idx].Add(40)
	stats := server.CarrierByteStats(time.Unix(1_800_000_000, 0))[ExtenderCarrierTcp443]
	if got, want := stats.IngressBytes, stats.IngressBytesV4+stats.IngressBytesV6; got != want || got != 100 {
		t.Fatalf("ingress total %d, family split %d+%d", got, stats.IngressBytesV4, stats.IngressBytesV6)
	}
	if got, want := stats.EgressBytes, stats.EgressBytesV4+stats.EgressBytesV6; got != want || got != 40 {
		t.Fatalf("egress total %d, family split %d+%d", got, stats.EgressBytesV4, stats.EgressBytesV6)
	}
}

// Connection counts follow the same rule as bytes: a reader between a relay's
// aggregate and family updates still reports totals that match the family split.
func TestCarrierByteStatsConnectionsMatchFamilySplit(t *testing.T) {
	server := &ExtenderServer{settings: DefaultExtenderSettings()}
	idx, ok := extenderCarrierPortIndex(ExtenderCarrierUdp443)
	if !ok {
		t.Fatal("udp-443 has no carrier index")
	}
	// the IPv6 counters already hold a connection the aggregate has not seen yet
	server.liveConnsByCarrierV6[idx].Add(1)
	server.connsTotalByCarrierV6[idx].Add(1)
	server.connsTotalByCarrierV4[idx].Add(2)
	stats := server.CarrierByteStats(time.Unix(1_800_000_000, 0))[ExtenderCarrierUdp443]
	if stats.LiveConns != stats.LiveConnsV4+stats.LiveConnsV6 || stats.LiveConns != 1 {
		t.Fatalf("live conns %d, family split %d+%d", stats.LiveConns, stats.LiveConnsV4, stats.LiveConnsV6)
	}
	if stats.ConnsTotal != stats.ConnsTotalV4+stats.ConnsTotalV6 || stats.ConnsTotal != 3 {
		t.Fatalf("conns total %d, family split %d+%d", stats.ConnsTotal, stats.ConnsTotalV4, stats.ConnsTotalV6)
	}
}

// The webrtc carrier has no port, and its peer address comes from the selected
// ICE pair. Its bytes are counted by family where that address can be read, and
// in neither family where it cannot.
func TestExtenderRelayCountsWebRtcBytes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := &ExtenderServer{settings: DefaultExtenderSettings()}
		remotes := []net.Addr{
			&net.UDPAddr{IP: net.ParseIP("192.0.2.7"), Port: 4000},
			&net.UDPAddr{IP: net.ParseIP("2001:db8::7"), Port: 4000},
			connectCarrierAddr{},
		}
		for _, remote := range remotes {
			clientConn, clientPeer := net.Pipe()
			forwardConn, forwardPeer := net.Pipe()
			ctx, cancel := context.WithCancel(newExtenderRequestContextWithCarrier(context.Background(), "", connect.ExtenderCarrierWebRtc))
			done := make(chan struct{})
			go func() {
				defer close(done)
				server.relay(ctx, cancel, &mockAddrConn{Conn: clientConn, remote: remote}, forwardConn)
			}()
			go clientPeer.Write(make([]byte, 100))
			if _, err := io.ReadFull(forwardPeer, make([]byte, 100)); err != nil {
				t.Fatal(err)
			}
			go forwardPeer.Write(make([]byte, 30))
			if _, err := io.ReadFull(clientPeer, make([]byte, 30)); err != nil {
				t.Fatal(err)
			}
			cancel()
			<-done
			clientPeer.Close()
			forwardPeer.Close()
		}
		got := server.CarrierByteStats(time.Now())[connect.ExtenderCarrierWebRtc]
		if got.IngressBytes != 300 || got.EgressBytes != 90 || got.ConnsTotal != 3 || got.LiveConns != 0 {
			t.Fatalf("webrtc = %+v, want in 300, out 90, 3 connections", got)
		}
		if got.IngressBytesV4 != 100 || got.IngressBytesV6 != 100 || got.EgressBytesV4 != 30 || got.EgressBytesV6 != 30 {
			t.Fatalf("webrtc family split = %+v, want 100 and 30 in each family", got)
		}
		if got.ConnsTotalV4 != 1 || got.ConnsTotalV6 != 1 {
			t.Fatalf("webrtc family connections = %+v", got)
		}
		if tcp := server.CarrierByteStats(time.Now())[ExtenderCarrierTcp443]; tcp.IngressBytes != 0 {
			t.Fatalf("webrtc bytes were counted on tcp 443: %+v", tcp)
		}
	})
}

// connectCarrierAddr is the placeholder a webrtc stream reports when the
// selected candidate pair cannot be read.
type connectCarrierAddr struct{}

func (connectCarrierAddr) Network() string { return connect.ExtenderCarrierWebRtc }
func (connectCarrierAddr) String() string  { return connect.ExtenderCarrierWebRtc }
