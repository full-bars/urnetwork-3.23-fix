package main

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// Closing an endpoint ends a setup that is still waiting for the proxy's
// ASSOCIATE reply. The write returns net.ErrClosed at once and the slot is not
// told the proxy failed.
func TestSlotUdpEndpointCloseEndsAPendingSetup(t *testing.T) {
	// a proxy that takes the connection and never answers the handshake
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { listener.Close() })
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			accepted <- conn
		}
	}()
	proxySettings := &connect.ProxySettings{Network: "tcp", Address: listener.Addr().String()}
	var failures atomic.Int32
	endpoint := newSlotUdpEndpoint(context.Background(), proxySettings, 30*time.Second, func(*slotUdpEndpoint, error) {
		failures.Add(1)
	}, nil)

	result := make(chan error, 1)
	go func() {
		_, err := endpoint.WriteTo([]byte("ping"), &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 9})
		result <- err
	}()
	select {
	case conn := <-accepted:
		t.Cleanup(func() { conn.Close() })
	case <-time.After(5 * time.Second):
		t.Fatalf("the endpoint never reached the proxy")
	}
	endpoint.Close()
	select {
	case err := <-result:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("write error = %v, want net.ErrClosed", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("the write stayed in setup after the endpoint was closed")
	}
	if got := failures.Load(); got != 0 {
		t.Fatalf("a close was reported as %d proxy failures", got)
	}
}

// A failure from an endpoint the slot no longer holds is stale. It must not
// open the circuit again after a later check closed it.
func TestProxySlotUdpIgnoresAStaleEndpointFailure(t *testing.T) {
	proxySettings := &connect.ProxySettings{Network: "tcp", Address: "127.0.0.1:1"}
	slotUdp := newTestSlotUdp(t, proxySettings, globalProxyUDPCheck)
	packetConn, err := slotUdp.openPacketConn(context.Background())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	stale := packetConn.(*slotUdpEndpoint)
	// an earlier opening closed the endpoint and dropped it from the slot
	if endpoints := slotUdp.setTcpOnly(nil, errors.New("check failed")); len(endpoints) != 1 {
		t.Fatalf("opening closed %d endpoints, want 1", len(endpoints))
	}
	slotUdp.setMode(proxySlotUdpEnabled, proxyUDPOK, nil)
	slotUdp.endpointFailed(stale, errors.New("late drop"))
	if mode, _ := slotUdp.currentMode(); mode != proxySlotUdpEnabled {
		t.Fatalf("a stale endpoint failure opened the circuit: mode = %v", mode)
	}
	// a live endpoint's failure still opens it
	live, err := slotUdp.openPacketConn(context.Background())
	if err != nil {
		t.Fatalf("open live: %v", err)
	}
	slotUdp.endpointFailed(live.(*slotUdpEndpoint), errors.New("drop"))
	if mode, _ := slotUdp.currentMode(); mode != proxySlotUdpTcpOnly {
		t.Fatalf("a live endpoint failure left mode = %v", mode)
	}
}

// A slot whose context has ended hands out no endpoint.
func TestProxySlotUdpAdmitsNothingAfterItsContextEnds(t *testing.T) {
	proxySettings := &connect.ProxySettings{Network: "tcp", Address: "127.0.0.1:1"}
	ctx, cancel := context.WithCancel(context.Background())
	slotUdp := newProxySlotUdp(ctx, proxySettings, testProxySlotUdpSettings(), globalProxyUDPCheck, nil)
	t.Cleanup(slotUdp.close)
	cancel()
	if packetConn, err := slotUdp.openPacketConn(context.Background()); err == nil {
		packetConn.Close()
		t.Fatalf("an endpoint was admitted after the slot's context ended")
	}
}

// The circuit opens with the check's verdict in one step, so no flow sees
// tcp-only with the verdict still unknown.
func TestProxySlotUdpOpensTheCircuitWithItsVerdict(t *testing.T) {
	proxySettings := &connect.ProxySettings{Network: "tcp", Address: "127.0.0.1:1"}
	slotUdp := newTestSlotUdp(t, proxySettings, globalProxyUDPCheck)
	verdict := proxyUDPNoRelay
	slotUdp.openCircuit(nil, errors.New("no relay"), &verdict)
	mode, got := slotUdp.currentMode()
	if mode != proxySlotUdpTcpOnly || got != proxyUDPNoRelay {
		t.Fatalf("mode = %v, verdict = %v", mode, got)
	}
}

// A proxy that refuses the ASSOCIATE command for good sends the slot to the
// long ladder, although the relay dial error is sanitized before the slot
// sees it.
func TestProxiedUdpRelayDialErrorKeepsARefusalClass(t *testing.T) {
	proxySettings := &connect.ProxySettings{Network: "tcp", Address: "127.0.0.1:1"}
	refused := proxiedUdpRelayDialError(proxySettings, &socks5ReplyError{Reply: 0x07})
	if !socks5UdpRefusalHolds(refused) {
		t.Fatalf("a command-not-supported reply lost its class: %v", refused)
	}
	if strings.Contains(refused.Error(), "7") && strings.Contains(refused.Error(), "reply") {
		t.Fatalf("the raw reply leaked into %q", refused.Error())
	}
	if socks5UdpRefusalHolds(proxiedUdpRelayDialError(proxySettings, &socks5ReplyError{Reply: 0x05})) {
		t.Fatalf("a connection-refused reply was treated as a standing refusal")
	}
}
