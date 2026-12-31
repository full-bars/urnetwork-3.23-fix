package main

import (
	"context"
	"io"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// A panic in one control command ends that connection, not the provider.
// Without the guard the panic ends this test binary.
func TestControlConnPanicIsContained(t *testing.T) {
	listener, err := net.Listen("unix", filepath.Join(t.TempDir(), "c.sock"))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		// a nil state makes the handler panic on a `get`
		serveControlListener(listener, nil)
	}()
	conn, err := net.Dial("unix", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("{\"cmd\":\"get\",\"key\":\"x\"}\n")); err != nil {
		t.Fatal(err)
	}
	if reply, err := io.ReadAll(conn); err != nil || len(reply) != 0 {
		t.Fatalf("reply=%q err=%v, want the connection closed", reply, err)
	}
	listener.Close()
	<-done
}

// A panicking worker is started again. One that returns is not.
func TestRestartOnPanic(t *testing.T) {
	originalSleep := loopSleep
	defer func() { loopSleep = originalSleep }()
	var waits []time.Duration
	loopSleep = func(_ context.Context, d time.Duration) bool {
		waits = append(waits, d)
		return true
	}
	runs := 0
	restartOnPanic(context.Background(), "test-worker", func() {
		runs++
		if runs < 3 {
			panic("worker exploded")
		}
	})
	if runs != 3 || len(waits) != 2 || waits[1] != 2*waits[0] {
		t.Fatalf("runs=%d waits=%v", runs, waits)
	}
}

// A panic in a slot's udp check loop ends that loop only.
func TestProxySlotUdpRunPanicIsContained(t *testing.T) {
	store := newProxyUDPCheckStore(func(context.Context, *connect.ProxySettings) proxyUDPResult {
		return proxyUDPResult{Status: proxyUDPNoRelay}
	})
	reported := make(chan struct{}, 1)
	slotUdp := newProxySlotUdp(
		context.Background(),
		&connect.ProxySettings{Network: "tcp", Address: "198.51.100.20:1080"},
		&proxySlotUdpSettings{},
		store,
		func(proxySlotUdpMode, error, time.Duration) {
			reported <- struct{}{}
			panic("report exploded")
		},
	)
	<-reported
	// the loop's own defer ran, so close does not hang
	slotUdp.close()
}
