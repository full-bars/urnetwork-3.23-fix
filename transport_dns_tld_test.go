package connect

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"
)

var dnsTldTestTlds = [][]byte{[]byte("first.example."), []byte("second.example.")}

type dnsTldTestPacketConn struct {
	net.PacketConn
	reads int
}

func (self *dnsTldTestPacketConn) ReadFrom(b []byte) (int, net.Addr, error) {
	if self.reads == 0 {
		return 0, nil, net.ErrClosed
	}
	self.reads -= 1
	return 1, &net.UDPAddr{}, nil
}

func (self *dnsTldTestPacketConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	return len(b), nil
}

func (self *dnsTldTestPacketConn) Close() error {
	return nil
}

func newDnsTldTestOrder() *dnsTldOrder {
	return newDnsTldOrder(DefaultClientStrategySettings())
}

func dnsTldTestConnection(dial *dnsTldDial, reads int, duration time.Duration) {
	conn := dial.packetConn(&dnsTldTestPacketConn{reads: reads})
	_, _ = conn.WriteTo([]byte{1}, &net.UDPAddr{})
	for range reads {
		_, _, _ = conn.ReadFrom(make([]byte, 1))
	}
	time.Sleep(duration)
	conn.Close()
}

func requireDnsTld(t *testing.T, order *dnsTldOrder, path dnsTldPath, want string, when string) {
	t.Helper()
	if tld := string(order.next(path, dnsTldTestTlds).tld); tld != want {
		t.Fatalf("%s: the dial took %q, want %q", when, tld, want)
	}
}

func TestDnsTldThatWentUnansweredWaitsBehindTheOther(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		order := newDnsTldTestOrder()
		requireDnsTld(t, order, dnsTldPathListener, "first.example.", "at the start")
		dnsTldTestConnection(order.next(dnsTldPathListener, dnsTldTestTlds), 1, time.Minute)
		requireDnsTld(t, order, dnsTldPathListener, "first.example.", "after an answered connection")
		dnsTldTestConnection(order.next(dnsTldPathListener, dnsTldTestTlds), 0, order.silenceTimeout-time.Nanosecond)
		requireDnsTld(t, order, dnsTldPathListener, "first.example.", "after a connection that closed before the silence timeout")

		dnsTldTestConnection(order.next(dnsTldPathListener, dnsTldTestTlds), 0, order.silenceTimeout)
		requireDnsTld(t, order, dnsTldPathListener, "second.example.", "after an unanswered connection")
		requireDnsTld(t, order, dnsTldPathExtender, "first.example.", "on the way to an extender")
		requireDnsTld(t, order, dnsTldPathRelayedListener, "first.example.", "through an extender")
		dnsTldTestConnection(order.next(dnsTldPathListener, dnsTldTestTlds), 1, 0)
		time.Sleep(order.unansweredTimeout - time.Nanosecond)
		requireDnsTld(t, order, dnsTldPathListener, "second.example.", "before the wait is over")
		time.Sleep(time.Nanosecond)
		requireDnsTld(t, order, dnsTldPathListener, "first.example.", "once the wait is over")
	})
}

func TestDnsTldsThatAllWentUnansweredTakeTurns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		order := newDnsTldTestOrder()
		for _, want := range []string{"first.example.", "second.example.", "first.example.", "second.example."} {
			requireDnsTld(t, order, dnsTldPathListener, want, "in turn")
			dnsTldTestConnection(order.next(dnsTldPathListener, dnsTldTestTlds), 0, order.silenceTimeout)
		}
	})
}

func TestDnsTldAnswerOutweighsASilentConnectionBesideIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		order := newDnsTldTestOrder()
		dial := order.next(dnsTldPathListener, dnsTldTestTlds)
		silent := dial.packetConn(&dnsTldTestPacketConn{})
		_, _ = silent.WriteTo([]byte{1}, &net.UDPAddr{})
		time.Sleep(time.Second)
		dnsTldTestConnection(dial, 1, 0)
		time.Sleep(time.Minute)
		silent.Close()
		requireDnsTld(t, order, dnsTldPathListener, "first.example.", "after a race with one answer")

		late := dial.packetConn(&dnsTldTestPacketConn{reads: 1})
		dnsTldTestConnection(dial, 0, order.silenceTimeout)
		requireDnsTld(t, order, dnsTldPathListener, "second.example.", "after an unanswered connection")
		_, _, _ = late.ReadFrom(make([]byte, 1))
		late.Close()
		requireDnsTld(t, order, dnsTldPathListener, "first.example.", "after a late answer")
	})
}

func TestDnsTldOrderStartsOverOnANetworkChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		order := newDnsTldTestOrder()
		dnsTldTestConnection(order.next(dnsTldPathListener, dnsTldTestTlds), 0, order.silenceTimeout)
		requireDnsTld(t, order, dnsTldPathListener, "second.example.", "after an unanswered connection")
		order.networkChanged()
		requireDnsTld(t, order, dnsTldPathListener, "first.example.", "after a network change")

		dial := order.next(dnsTldPathListener, dnsTldTestTlds)
		conn := dial.packetConn(&dnsTldTestPacketConn{})
		_, _ = conn.WriteTo([]byte{1}, &net.UDPAddr{})
		time.Sleep(order.silenceTimeout)
		order.networkChanged()
		conn.Close()
		requireDnsTld(t, order, dnsTldPathListener, "first.example.", "after the old network's connection closed")

		unused := order.next(dnsTldPathListener, dnsTldTestTlds).packetConn(&dnsTldTestPacketConn{})
		time.Sleep(order.silenceTimeout)
		unused.Close()
		requireDnsTld(t, order, dnsTldPathListener, "first.example.", "after a connection that sent nothing")
	})
}

func TestDnsTldSilenceIsShorterThanTheRacesStall(t *testing.T) {
	settings := DefaultClientStrategySettings()
	stallTimeout := settings.ExtenderDnsRaceStallTimeout
	if stallTimeout-250*time.Millisecond < settings.DnsTldSilenceTimeout {
		t.Errorf("extender: an attempt ends after %s, and a silence counts after %s", stallTimeout, settings.DnsTldSilenceTimeout)
	}
}

func TestDnsTldWithoutAChoiceIsNotWatched(t *testing.T) {
	packetConn := &dnsTldTestPacketConn{}
	for name, dial := range map[string]*dnsTldDial{
		"one tld":            newDnsTldTestOrder().next(dnsTldPathListener, dnsTldTestTlds[:1]),
		"outside a strategy": (*dnsTldOrder)(nil).next(dnsTldPathListener, dnsTldTestTlds),
	} {
		if string(dial.tld) != "first.example." || dial.packetConn(packetConn) != net.PacketConn(packetConn) {
			t.Errorf("%s: the dial took %q, or wrapped its socket", name, dial.tld)
		}
		dial.answered()
		dial.unanswered(time.Now())
	}
	(*dnsTldOrder)(nil).networkChanged()
}

// Loopback silent UDP peer that decodes each incoming DNS carrier query and
// records its TLD and EDNS OPT presence.
type dnsTldTestPeer struct {
	udpAddr *net.UDPAddr
	tlds    chan string
	edns    chan bool
}

func newDnsTldTestPeer(t *testing.T) *dnsTldTestPeer {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	peer := &dnsTldTestPeer{
		udpAddr: conn.LocalAddr().(*net.UDPAddr),
		tlds:    make(chan string, 16),
		edns:    make(chan bool, 16),
	}
	t.Cleanup(func() { conn.Close() })
	go func() {
		packet := make([]byte, 2048)
		var decodeBuf [1024]byte
		for {
			n, _, err := conn.ReadFromUDP(packet)
			if err != nil {
				return
			}
			_, _, _, tld, err, otherData, edns := decodeDnsRequest(
				packet[:n],
				decodeBuf,
				[][]byte{[]byte(WhodisDnsTld), []byte(LegacyDnsTld)},
			)
			if err != nil || otherData {
				continue
			}
			select {
			case peer.tlds <- string(tld):
			default:
			}
			select {
			case peer.edns <- edns:
			default:
			}
		}
	}()
	return peer
}

func (self *dnsTldTestPeer) drain() {
	for {
		select {
		case <-self.tlds:
		case <-self.edns:
		default:
			return
		}
	}
}

func (self *dnsTldTestPeer) takeTld(t *testing.T) (string, bool) {
	t.Helper()
	select {
	case tld := <-self.tlds:
		edns := <-self.edns
		self.drain()
		return tld, edns
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for a DNS carrier query")
		return "", false
	}
}

// The pump host goes with the tld: the legacy one with the legacy tld, and a
// host of the embedder's own with every tld.
func TestDnsPumpHostGoesWithTheTld(t *testing.T) {
	for _, c := range []struct {
		host string
		tld  string
		want string
	}{
		{host: DefaultDnsPumpHost, tld: DefaultDnsTld, want: DefaultDnsPumpHost},
		{host: DefaultDnsPumpHost, tld: LegacyDnsTld, want: LegacyDnsPumpHost},
		{host: "pump.example", tld: LegacyDnsTld, want: "pump.example"},
		{host: "pump.example", tld: DefaultDnsTld, want: "pump.example"},
	} {
		if host := dnsPumpHostForTld(c.host, []byte(c.tld)); host != c.want {
			t.Errorf("%s with %s: %q, want %q", c.host, c.tld, host, c.want)
		}
	}
}

// The two well-known tlds, and a silence short enough for a test's dials.
func newDnsTldTestStrategy(t *testing.T) *ClientStrategy {
	t.Helper()
	settings := DefaultClientStrategySettings()
	settings.Log = NewNoopLogger()
	settings.DnsTldSilenceTimeout = 50 * time.Millisecond
	settings.DnsTldUnansweredTimeout = time.Minute
	strategy := NewClientStrategy(t.Context(), settings)
	t.Cleanup(strategy.Close)
	return strategy
}

// The platform's dns carriers and their relayed forms encode under the tld the
// strategy's order gives: ww.dev. first, and the legacy tld once ww.dev. went
// unanswered, until the network changes.
func TestPlatformDnsCarriersFallBackToTheLegacyTld(t *testing.T) {
	for _, ptMode := range []TransportMode{TransportModeH3Dns, TransportModeH3DnsPump} {
		peer := newDnsTldTestPeer(t)
		strategy := newDnsTldTestStrategy(t)
		settings := DefaultPlatformTransportSettings()
		settings.DnsTlds = [][]byte{[]byte(WhodisDnsTld), []byte(LegacyDnsTld)}
		settings.DnsPumpHost = "127.0.0.1"
		settings.DnsPort = peer.udpAddr.Port
		transport := &PlatformTransport{settings: settings, clientStrategy: strategy, log: NewNoopLogger()}
		dial := func() string {
			peer.drain()
			candidates, wrap, err := transport.h3DialCandidatesWithResolver(t.Context(), ptMode, "127.0.0.1",
				func(context.Context, string, int) ([]*net.UDPAddr, error) {
					return []*net.UDPAddr{peer.udpAddr}, nil
				})
			if err != nil || len(candidates) != 1 {
				t.Fatalf("%s: candidates %v, %v", ptMode, candidates, err)
			}
			socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			conn, err := wrap(t.Context(), socket)
			if err != nil {
				socket.Close()
				t.Fatal(err)
			}
			if _, err := conn.WriteTo(dnsCarrierTestPacket(100, 0x21), peer.udpAddr); err != nil {
				t.Fatal(err)
			}
			tld, _ := peer.takeTld(t)
			time.Sleep(strategy.settings.DnsTldSilenceTimeout + 10*time.Millisecond)
			conn.Close()
			return tld
		}
		if tld := dial(); tld != WhodisDnsTld {
			t.Errorf("%s: the first dial encoded under %q", ptMode, tld)
		}
		if tld := dial(); tld != LegacyDnsTld {
			t.Errorf("%s: the dial after an unanswered one encoded under %q", ptMode, tld)
		}
		strategy.settings.ConnectSettings.dnsTldOrder.networkChanged()
		if tld := dial(); tld != WhodisDnsTld {
			t.Errorf("%s: the first dial of a new network encoded under %q", ptMode, tld)
		}
	}
}

// A pump host without an address counts as the tld's silence, so the next dial
// takes the other tld, and with it the legacy pump host. A lookup the caller
// ended says nothing.
func TestPumpHostWithoutAnAddressGivesTheNextDialTheLegacyTld(t *testing.T) {
	strategy := newDnsTldTestStrategy(t)
	settings := DefaultPlatformTransportSettings()
	settings.DnsTlds = [][]byte{[]byte(WhodisDnsTld), []byte(LegacyDnsTld)}
	settings.DnsPumpHost = "pump.example"
	transport := &PlatformTransport{settings: settings, clientStrategy: strategy, log: NewNoopLogger()}
	lookUp := func(ctx context.Context) {
		if _, _, err := transport.h3DialCandidatesWithResolver(ctx, TransportModeH3DnsPump, "platform.example",
			func(context.Context, string, int) ([]*net.UDPAddr, error) {
				return nil, errors.New("synthetic: no such host")
			}); err == nil {
			t.Fatal("a pump host without an address gave candidates")
		}
	}
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	lookUp(ended)
	if tld := string(transport.nextDnsTld(dnsTldPathListener).tld); tld != WhodisDnsTld {
		t.Errorf("after a lookup the caller ended the dial takes %q", tld)
	}
	lookUp(t.Context())
	if tld := string(transport.nextDnsTld(dnsTldPathListener).tld); tld != LegacyDnsTld {
		t.Errorf("after a lookup without an address the dial takes %q", tld)
	}
}

func TestExtenderDnsCarrierFallsBackToTheLegacyTld(t *testing.T) {
	peer := newDnsTldTestPeer(t)
	settings := DefaultClientStrategySettings()
	settings.Log = NewNoopLogger()
	settings.DnsTldSilenceTimeout = 50 * time.Millisecond
	settings.DnsTldUnansweredTimeout = time.Minute
	strategy := NewClientStrategy(t.Context(), settings)
	t.Cleanup(strategy.Close)

	dial := func(connectSettings *ConnectSettings, recordTld string) (string, bool) {
		peer.drain()
		ctx, cancel := context.WithTimeout(t.Context(), 4*strategy.settings.DnsTldSilenceTimeout)
		defer cancel()
		conn, _, err := dialExtenderQuic(ctx, connectSettings, &ExtenderConfig{
			Profile: ExtenderProfile{ConnectMode: ExtenderConnectModeDns, Port: peer.udpAddr.Port, DnsTld: recordTld},
			Ip:      netip.MustParseAddr("127.0.0.1"),
		}, &tls.Config{InsecureSkipVerify: true}, nil, nil)
		if err == nil {
			conn.Close()
			t.Fatal("a peer that answers nothing was dialed")
		}
		return peer.takeTld(t)
	}
	connectSettings := &strategy.settings.ConnectSettings
	if tld, edns := dial(connectSettings, WhodisDnsTld); tld != WhodisDnsTld || !edns {
		t.Errorf("first dial encoded under %q edns=%t, want %q edns=true", tld, edns, WhodisDnsTld)
	}
	if tld, edns := dial(connectSettings, WhodisDnsTld); tld != LegacyDnsTld || !edns {
		t.Errorf("dial after unanswered encoded under %q edns=%t, want %q edns=true", tld, edns, LegacyDnsTld)
	}
	for range 2 {
		if tld, _ := dial(connectSettings, LegacyDnsTld); tld != LegacyDnsTld {
			t.Errorf("extender with legacy tld encoded under %q", tld)
		}
		if tld, _ := dial(connectSettings, ""); tld != DefaultExtenderDnsTld {
			t.Errorf("extender without tld encoded under %q", tld)
		}
	}
	probeSettings := DefaultConnectSettings()
	probeSettings.Log = NewNoopLogger()
	for range 2 {
		if tld, _ := dial(probeSettings, WhodisDnsTld); tld != WhodisDnsTld {
			t.Errorf("dial outside a strategy encoded under %q, want %q", tld, WhodisDnsTld)
		}
	}
}
