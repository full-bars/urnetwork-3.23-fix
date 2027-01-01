//go:build !js

// Deterministic coverage for the queue's write deadline: it bounds the queue,
// and never reaches the socket, whose expired write deadline fails every later
// write.
package connect

import (
	"bytes"
	"errors"
	"net/netip"
	"os"
	"sync"
	"testing"
	"time"
)

// A write deadline that passes while the worker writes to the socket leaves the
// socket open: the next write, with the deadline cleared as Pion's mux does,
// goes out. Before, the worker's timeout error ended the socket for good.
func TestP2pUdpBatchConnExpiredWriteDeadlineKeepsTheSocket(t *testing.T) {
	socket := newP2pUdpBatchTestSocket(nil)
	socket.writeEntered = make(chan struct{})
	socket.writeRelease = make(chan struct{})
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			close(socket.writeRelease)
		})
	}
	connection := newP2pUdpBatchConn(socket, "udp4", 8, 4, false)
	t.Cleanup(func() {
		connection.Close()
	})
	t.Cleanup(release)

	destination := netip.MustParseAddrPort("127.0.0.1:32130")
	deadline := time.Now().Add(time.Hour)
	if err := connection.SetWriteDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	if _, err := connection.WriteToAddrPort([]byte{0x80, 1}, destination); err != nil {
		t.Fatal(err)
	}
	select {
	case <-socket.writeEntered:
	case <-time.After(10 * time.Second):
		t.Fatal("the worker did not write")
	}
	// the deadline passes while the worker is inside the socket write
	socket.setClock(deadline.Add(time.Second))
	release()
	select {
	case got := <-socket.written:
		if !bytes.Equal(got, []byte{0x80, 1}) {
			t.Fatalf("wrote %x", got)
		}
	case <-connection.ctx.Done():
		t.Fatalf("an expired write deadline closed the socket: %v", connection.writeError)
	case <-time.After(10 * time.Second):
		t.Fatal("the queued packet was not written")
	}

	if err := connection.SetWriteDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, err := connection.WriteToAddrPort([]byte{0x80, 2}, destination); err != nil {
		t.Fatalf("write with the deadline cleared: %v", err)
	}
	select {
	case got := <-socket.written:
		if !bytes.Equal(got, []byte{0x80, 2}) {
			t.Fatalf("wrote %x", got)
		}
	case <-connection.ctx.Done():
		t.Fatalf("the socket ended: %v", connection.writeError)
	case <-time.After(10 * time.Second):
		t.Fatal("the packet after the cleared deadline was not written")
	}
	if _, seen := socket.socketWriteDeadline(); seen {
		t.Fatal("the queue set the socket's write deadline")
	}
}

// SetDeadline still sets the socket's read deadline, and neither deadline
// entry point sets the socket's write deadline.
func TestP2pUdpBatchConnSetDeadlineKeepsTheReadDeadline(t *testing.T) {
	socket := newP2pUdpBatchTestSocket(nil)
	connection := newP2pUdpBatchConn(socket, "udp4", 8, 4, false)
	defer connection.Close()

	deadline := time.Now().Add(time.Hour)
	if err := connection.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	readDeadline, readSeen := socket.socketReadDeadline()
	if !readSeen || !readDeadline.Equal(deadline) {
		t.Fatalf("socket read deadline = %s (%t), want %s", readDeadline, readSeen, deadline)
	}
	if _, seen := socket.socketWriteDeadline(); seen {
		t.Fatal("SetDeadline set the socket's write deadline")
	}
	if err := connection.SetWriteDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, seen := socket.socketWriteDeadline(); seen {
		t.Fatal("SetWriteDeadline set the socket's write deadline")
	}
}

// A control write already past the write deadline fails as it did on the
// socket, without closing it, and goes out once the deadline is cleared.
func TestP2pUdpBatchConnControlWritePastDeadline(t *testing.T) {
	socket := newP2pUdpBatchTestSocket(nil)
	connection := newP2pUdpBatchConn(socket, "udp4", 8, 4, false)
	defer connection.Close()

	destination := netip.MustParseAddrPort("127.0.0.1:32131")
	control := []byte{0x16, 0xfe, 0xfd, 1}
	if err := connection.SetWriteDeadline(time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := connection.WriteToAddrPort(control, destination); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("control write past the deadline = %v", err)
	}
	if err := connection.SetWriteDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, err := connection.WriteToAddrPort(control, destination); err != nil {
		t.Fatalf("control write after the cleared deadline: %v", err)
	}
	select {
	case got := <-socket.written:
		if !bytes.Equal(got, control) {
			t.Fatalf("wrote %x", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the control packet was not written")
	}
}
