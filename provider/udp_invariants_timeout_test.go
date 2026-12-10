package main

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

func TestUDPInvariantCheckTimeoutNeverFallsBack(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{})
	store := newProxyUDPCheckStore(func(context.Context, *connect.ProxySettings) proxyUDPResult {
		close(started)
		<-release
		return proxyUDPResult{Status: proxyUDPNoRelay}
	})
	defer close(release)
	var direct atomic.Int32
	cs := connect.DefaultConnectSettings()
	cs.DialContextSettings = &connect.DialContextSettings{DialContext: func(context.Context, string, string) (net.Conn, error) {
		direct.Add(1)
		return nil, errors.New("unexpected host dial")
	}}
	slotUdp := newTestSlotUdp(t, &connect.ProxySettings{Network: "tcp", Address: "127.0.0.1:1"}, store)
	installProxiedUdpEgress(cs, slotUdp)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	// no answer yet: the flow is carried optimistically, and the check runs
	conn, err := cs.DialContext(ctx, "udp", "192.0.2.1:53")
	if err != nil {
		t.Fatalf("an optimistic flow was refused: %v", err)
	}
	conn.Close()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("check was not started")
	}
	if direct.Load() != 0 {
		t.Fatalf("host dials = %d", direct.Load())
	}
}

func TestUDPInvariantCheckRunsApartFromTheFlow(t *testing.T) {
	server := startFakeSocks5(t, "", "", false)
	started := make(chan struct{})
	release := make(chan struct{})
	store := newProxyUDPCheckStore(func(context.Context, *connect.ProxySettings) proxyUDPResult {
		select {
		case <-started:
		default:
			close(started)
		}
		<-release
		return proxyUDPResult{Status: proxyUDPNoRelay}
	})
	defer close(release)
	var direct atomic.Int32
	cs := connect.DefaultConnectSettings()
	cs.DialContextSettings = &connect.DialContextSettings{DialContext: func(context.Context, string, string) (net.Conn, error) {
		direct.Add(1)
		return nil, errors.New("unexpected host dial")
	}}
	slotUdp := newTestSlotUdp(t, proxySettingsFor(server), store)
	installProxiedUdpEgress(cs, slotUdp)
	conn, err := cs.DialContext(context.Background(), "udp", "192.0.2.1:53")
	if err != nil {
		t.Fatalf("an optimistic flow was refused: %v", err)
	}
	conn.Close()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the flow never asked for the check")
	}
	if direct.Load() != 0 {
		t.Fatalf("host dials = %d", direct.Load())
	}
	if server.accepts.Load() != 0 {
		t.Fatalf("the dial connected to the proxy %d times, want none", server.accepts.Load())
	}
}

func TestUDPInvariantSilentRelayNeverFallsBack(t *testing.T) {
	server := startFakeSocks5(t, "", "", false)
	destination, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer destination.Close()
	var direct atomic.Int32
	cs := connect.DefaultConnectSettings()
	cs.DialContextSettings = &connect.DialContextSettings{DialContext: func(context.Context, string, string) (net.Conn, error) {
		direct.Add(1)
		return nil, errors.New("unexpected host dial")
	}}
	installProxiedUdpEgress(cs, testSlotUdp(t, proxySettingsFor(server), stubUdpCheckStore(proxyUDPOK)))
	conn, err := cs.DialContext(context.Background(), "udp", destination.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte("test")); err != nil {
		conn.Close()
		t.Fatal(err)
	}
	if err := destination.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		conn.Close()
		t.Fatal(err)
	}
	packet := make([]byte, 16)
	n, from, err := destination.ReadFromUDP(packet)
	if err != nil {
		conn.Close()
		t.Fatal(err)
	}
	if string(packet[:n]) != "test" || from.Port != server.waitRelayPort(t) {
		conn.Close()
		t.Fatal("datagram did not arrive through the relay")
	}
	if err := conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		conn.Close()
		t.Fatal(err)
	}
	_, err = conn.Read(make([]byte, 16))
	conn.Close()
	var netErr net.Error
	if !errors.As(err, &netErr) || !netErr.Timeout() {
		t.Fatalf("read error = %v, want timeout", err)
	}
	waitForAssociations(t, server, 0)
	if direct.Load() != 0 {
		t.Fatalf("host dials = %d", direct.Load())
	}
}

func TestUDPInvariantSilentHandshakeTimeoutNeverFallsBack(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	accepted := make(chan struct{})
	closed := make(chan struct{})
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		close(accepted)
		_, _ = io.Copy(io.Discard, conn)
		close(closed)
	}()
	var direct atomic.Int32
	cs := connect.DefaultConnectSettings()
	cs.DialContextSettings = &connect.DialContextSettings{DialContext: func(context.Context, string, string) (net.Conn, error) {
		direct.Add(1)
		return nil, errors.New("unexpected host dial")
	}}
	settings := &connect.ProxySettings{Network: "tcp", Address: listener.Addr().String()}
	installProxiedUdpEgress(cs, testSlotUdp(t, settings, stubUdpCheckStore(proxyUDPOK)))
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	conn, err := cs.DialContext(ctx, "udp", "192.0.2.1:53")
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	// the association is set up on the first datagram, and the flow's own
	// deadline bounds it
	_, err = conn.Write([]byte("ping"))
	conn.Close()
	if err == nil || (!errors.Is(err, context.DeadlineExceeded) && !strings.HasSuffix(err.Error(), "relay dial failed: timed out")) {
		t.Fatalf("error = %v, want a timeout", err)
	}
	select {
	case <-accepted:
	default:
		t.Fatal("proxy was not contacted")
	}
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("control connection was not closed")
	}
	if direct.Load() != 0 {
		t.Fatalf("host dials = %d", direct.Load())
	}
}
