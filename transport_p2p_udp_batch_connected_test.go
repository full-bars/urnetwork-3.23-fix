//go:build !js

// Deterministic coverage for UDP sockets the batch network dials, which are
// connected, and for the socket write deadline: both need no kernel.
package connect

import (
	"bytes"
	"errors"
	"net"
	"net/netip"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/pion/transport/v5"
)

// p2pUdpBatchTestSocket stands in for a UDP socket. Like Go, it answers
// WriteTo* with net.ErrWriteToConnected when connected, and a write made after
// its socket write deadline returns os.ErrDeadlineExceeded.
type p2pUdpBatchTestSocket struct {
	transport.UDPConn

	remote  *net.UDPAddr
	written chan []byte

	stateLock         sync.Mutex
	clock             time.Time
	readDeadline      time.Time
	readDeadlineSeen  bool
	writeDeadline     time.Time
	writeDeadlineSeen bool

	// writeEntered is closed when a write starts, and the write then waits for
	// writeRelease, when they are set.
	writeEntered chan struct{}
	enteredOnce  sync.Once
	writeRelease chan struct{}
}

func newP2pUdpBatchTestSocket(remote *net.UDPAddr) *p2pUdpBatchTestSocket {
	return &p2pUdpBatchTestSocket{
		remote:  remote,
		written: make(chan []byte, 16),
		clock:   time.Now(),
	}
}

func (self *p2pUdpBatchTestSocket) Close() error { return nil }

func (self *p2pUdpBatchTestSocket) LocalAddr() net.Addr {
	return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 32128}
}

func (self *p2pUdpBatchTestSocket) RemoteAddr() net.Addr {
	if self.remote == nil {
		return nil
	}
	return self.remote
}

func (self *p2pUdpBatchTestSocket) SetReadDeadline(deadline time.Time) error {
	self.stateLock.Lock()
	self.readDeadline = deadline
	self.readDeadlineSeen = true
	self.stateLock.Unlock()
	return nil
}

func (self *p2pUdpBatchTestSocket) SetWriteDeadline(deadline time.Time) error {
	self.stateLock.Lock()
	self.writeDeadline = deadline
	self.writeDeadlineSeen = true
	self.stateLock.Unlock()
	return nil
}

func (self *p2pUdpBatchTestSocket) SetDeadline(deadline time.Time) error {
	if err := self.SetReadDeadline(deadline); err != nil {
		return err
	}
	return self.SetWriteDeadline(deadline)
}

func (self *p2pUdpBatchTestSocket) Write(packet []byte) (int, error) {
	if self.remote == nil {
		return 0, errors.New("write on an unconnected test socket")
	}
	return self.recordWrite(packet)
}

func (self *p2pUdpBatchTestSocket) WriteTo(packet []byte, address net.Addr) (int, error) {
	if self.remote != nil {
		return 0, net.ErrWriteToConnected
	}
	return self.recordWrite(packet)
}

func (self *p2pUdpBatchTestSocket) WriteToUDP(packet []byte, address *net.UDPAddr) (int, error) {
	if self.remote != nil {
		return 0, net.ErrWriteToConnected
	}
	return self.recordWrite(packet)
}

func (self *p2pUdpBatchTestSocket) WriteToUDPAddrPort(
	packet []byte,
	address netip.AddrPort,
) (int, error) {
	if self.remote != nil {
		return 0, net.ErrWriteToConnected
	}
	return self.recordWrite(packet)
}

func (self *p2pUdpBatchTestSocket) recordWrite(packet []byte) (int, error) {
	if self.writeEntered != nil {
		self.enteredOnce.Do(func() {
			close(self.writeEntered)
		})
		<-self.writeRelease
	}
	self.stateLock.Lock()
	deadline := self.writeDeadline
	now := self.clock
	self.stateLock.Unlock()
	if !deadline.IsZero() && !now.Before(deadline) {
		return 0, os.ErrDeadlineExceeded
	}
	self.written <- bytes.Clone(packet)
	return len(packet), nil
}

// setClock moves the socket's clock, for a write deadline that passed while
// the writer was inside a kernel write.
func (self *p2pUdpBatchTestSocket) setClock(now time.Time) {
	self.stateLock.Lock()
	self.clock = now
	self.stateLock.Unlock()
}

func (self *p2pUdpBatchTestSocket) socketWriteDeadline() (time.Time, bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.writeDeadline, self.writeDeadlineSeen
}

func (self *p2pUdpBatchTestSocket) socketReadDeadline() (time.Time, bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.readDeadline, self.readDeadlineSeen
}

// p2pUdpBatchTestDialNet hands DialUDP a prepared socket, connected as the
// socket it stands for is.
type p2pUdpBatchTestDialNet struct {
	transport.Net
	socket transport.UDPConn
}

func (self *p2pUdpBatchTestDialNet) DialUDP(
	network string,
	localAddress *net.UDPAddr,
	remoteAddress *net.UDPAddr,
) (transport.UDPConn, error) {
	return self.socket, nil
}

// A socket from DialUDP is connected, so Pion's TURN DTLS handshake writes
// control datagrams and media through Write, never WriteTo*. Before, every one
// of them failed with net.ErrWriteToConnected, and a queued media write ended
// the socket.
func TestP2pUdpBatchNetDialUDPWritesToItsPeer(t *testing.T) {
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 32129}
	socket := newP2pUdpBatchTestSocket(remote)
	batchNet := newP2pUdpBatchNet(
		&p2pUdpBatchTestDialNet{socket: socket},
		8,
		4,
		0,
	)
	connection, err := batchNet.DialUDP("udp4", nil, remote)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()

	control := []byte{0x16, 0xfe, 0xfd, 1}
	if _, err := connection.Write(control); err != nil {
		t.Fatalf("control write on a connected socket: %v", err)
	}
	packets := [][]byte{{0x80, 1}, {0x80, 2}, {0x80, 3}}
	for _, packet := range packets {
		if _, err := connection.Write(packet); err != nil {
			t.Fatalf("queued write on a connected socket: %v", err)
		}
	}
	for _, want := range append([][]byte{control}, packets...) {
		select {
		case got := <-socket.written:
			if !bytes.Equal(got, want) {
				t.Fatalf("wrote %x, want %x", got, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("packet %x was not written", want)
		}
	}
}
