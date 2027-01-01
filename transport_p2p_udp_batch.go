//go:build !js

// This file batches the native WebRTC socket's UDP writes. The first queued
// datagram is written immediately; only datagrams already waiting are gathered,
// so an idle control packet never waits for a batching timer.
//
// Only RTP datagrams are queued, and this tree does not send any until the
// native P2P fast path is ported. Batching is therefore off by default
// (WebRtcSettings.DatagramFastPathWriteQueueSize).
package connect

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/pion/transport/v5"
)

// p2pUdpBatchNet preserves a selected Pion network implementation and wraps
// only the UDP sockets it creates.
type p2pUdpBatchNet struct {
	transport.Net
	queueSize int
	batchSize int
	// socketBufferByteCount, when positive, is requested as the kernel send and
	// receive buffer of every UDP socket (the kernel clamps it to its maximum).
	// The default ~200 KB Linux buffer overflows under fast-path bursts and
	// drops the peer's ACKs, which times out the sender's whole window.
	socketBufferByteCount int
}

// newP2pUdpBatchNet creates a route-neutral socket wrapper. A zero or negative
// bound disables the wrapper and returns the selected network unchanged.
func newP2pUdpBatchNet(
	selectedNet transport.Net,
	queueSize int,
	batchSize int,
	socketBufferByteCount int,
) transport.Net {
	if selectedNet == nil || queueSize <= 0 || batchSize <= 0 {
		return selectedNet
	}
	return &p2pUdpBatchNet{
		Net:                   selectedNet,
		queueSize:             queueSize,
		batchSize:             min(queueSize, batchSize),
		socketBufferByteCount: socketBufferByteCount,
	}
}

// applyP2pUdpSocketBuffers requests the configured kernel buffers on a socket
// that supports them. Failures are ignored: the kernel default still works,
// just with more loss under bursts.
func applyP2pUdpSocketBuffers(connection any, byteCount int) {
	if byteCount <= 0 {
		return
	}
	if setter, ok := connection.(interface{ SetReadBuffer(int) error }); ok {
		_ = setter.SetReadBuffer(byteCount)
	}
	if setter, ok := connection.(interface{ SetWriteBuffer(int) error }); ok {
		_ = setter.SetWriteBuffer(byteCount)
	}
}

// ListenUDP wraps an ICE UDP socket with the bounded write pipeline.
func (self *p2pUdpBatchNet) ListenUDP(
	network string,
	localAddress *net.UDPAddr,
) (transport.UDPConn, error) {
	connection, err := self.Net.ListenUDP(network, localAddress)
	if err != nil {
		return nil, err
	}
	applyP2pUdpSocketBuffers(connection, self.socketBufferByteCount)
	return newP2pUdpBatchConn(connection, network, self.queueSize, self.batchSize, false), nil
}

// ListenPacket covers Pion call sites that request the net.PacketConn shape.
func (self *p2pUdpBatchNet) ListenPacket(
	network string,
	address string,
) (net.PacketConn, error) {
	connection, err := self.Net.ListenPacket(network, address)
	if err != nil {
		return nil, err
	}
	udpConnection, ok := connection.(transport.UDPConn)
	if !ok {
		return connection, nil
	}
	applyP2pUdpSocketBuffers(udpConnection, self.socketBufferByteCount)
	return newP2pUdpBatchConn(
		udpConnection,
		network,
		self.queueSize,
		self.batchSize,
		false,
	), nil
}

// DialUDP applies the same write behavior to TURN or other connected UDP
// sockets created through Pion's network abstraction.
func (self *p2pUdpBatchNet) DialUDP(
	network string,
	localAddress *net.UDPAddr,
	remoteAddress *net.UDPAddr,
) (transport.UDPConn, error) {
	connection, err := self.Net.DialUDP(network, localAddress, remoteAddress)
	if err != nil {
		return nil, err
	}
	// A dialed socket is connected: it has one peer and refuses WriteTo*.
	return newP2pUdpBatchConn(connection, network, self.queueSize, self.batchSize, true), nil
}

// One queued write owns a pooled copy and a value-form destination.
type p2pUdpQueuedWrite struct {
	packet  []byte
	address netip.AddrPort
}

// p2pUdpBatchWriter hides the platform-specific sendmmsg implementation. It
// returns how many writes went out before the one the error is about.
type p2pUdpBatchWriter interface {
	writeBatch(writes []p2pUdpQueuedWrite) (int, error)
}

// writeP2pUdpBatch writes a batch of writeCount datagrams with as many sendmmsg
// calls as it takes. send makes one, from the datagram at writtenCount on, and
// gives the count of the call. That is -1 with the error for a call whose first
// datagram is refused, whatever the calls before it wrote.
func writeP2pUdpBatch(writeCount int, send func(writtenCount int) (int, error)) (int, error) {
	writtenCount := 0
	for writtenCount < writeCount {
		count, err := send(writtenCount)
		writtenCount += max(0, count)
		if err != nil || count <= 0 {
			return writtenCount, err
		}
	}
	return writtenCount, nil
}

// p2pUdpBatchWriterFallback is used when a platform has no sendmmsg or a
// custom Pion network does not expose a concrete UDP socket.
type p2pUdpBatchWriterFallback struct {
	connection transport.UDPConn
	// connected sockets have one peer and refuse WriteTo* with
	// net.ErrWriteToConnected, so they send through Write.
	connected bool
}

// writeBatch completes every ready write or returns the first socket error.
func (self *p2pUdpBatchWriterFallback) writeBatch(
	writes []p2pUdpQueuedWrite,
) (int, error) {
	udpConnection, concrete := self.connection.(*net.UDPConn)
	for writeIndex, write := range writes {
		var byteCount int
		var err error
		switch {
		case self.connected:
			byteCount, err = self.connection.Write(write.packet)
		case concrete:
			byteCount, err = udpConnection.WriteToUDPAddrPort(
				write.packet,
				write.address,
			)
		default:
			byteCount, err = self.connection.WriteToUDP(
				write.packet,
				net.UDPAddrFromAddrPort(write.address),
			)
		}
		if err != nil {
			return writeIndex, err
		}
		if byteCount != len(write.packet) {
			return writeIndex, io.ErrShortWrite
		}
	}
	return len(writes), nil
}

// p2pUdpBatchConn adds a bounded userspace socket buffer in front of the
// kernel socket. It implements ICE's optional AddrPortReaderWriter interface
// so wrapping the socket does not reintroduce per-packet net.Addr allocations.
type p2pUdpBatchConn struct {
	transport.UDPConn
	ctx               context.Context
	cancel            context.CancelFunc
	writes            chan p2pUdpQueuedWrite
	batchSize         int
	writer            p2pUdpBatchWriter
	writerLock        sync.Mutex
	workerWaitGroup   sync.WaitGroup
	closeOnce         sync.Once
	stateLock         sync.Mutex
	closed            bool
	writeError        error
	spaceMonitor      *Monitor
	writeDeadlineLock sync.Mutex
	writeDeadline     time.Time
	// writeDeadlineMonitor wakes writes waiting for queue space whenever the
	// write deadline changes, so they can re-evaluate it.
	writeDeadlineMonitor *Monitor
	// connected is set for a socket from DialUDP, which has one peer and
	// refuses every WriteTo* with net.ErrWriteToConnected.
	connected bool
}

// newP2pUdpBatchConn starts one writer that preserves socket write order.
func newP2pUdpBatchConn(
	connection transport.UDPConn,
	network string,
	queueSize int,
	batchSize int,
	connected bool,
) *p2pUdpBatchConn {
	ctx, cancel := context.WithCancel(context.Background())
	batchConnection := &p2pUdpBatchConn{
		UDPConn:              connection,
		ctx:                  ctx,
		cancel:               cancel,
		writes:               make(chan p2pUdpQueuedWrite, queueSize),
		batchSize:            batchSize,
		writer:               newP2pUdpBatchWriter(connection, network, batchSize, connected),
		spaceMonitor:         NewMonitor(),
		writeDeadlineMonitor: NewMonitor(),
		connected:            connected,
	}
	batchConnection.workerWaitGroup.Add(1)
	go HandleError(batchConnection.run)
	return batchConnection
}

// run immediately writes the first item, then drains only items already
// available. Every queued owner is returned even when the socket fails.
func (self *p2pUdpBatchConn) run() {
	defer self.workerWaitGroup.Done()
	defer func() {
		for {
			select {
			case write := <-self.writes:
				MessagePoolReturn(write.packet)
			default:
				return
			}
		}
	}()

	room := NewDatagramRoomLimit(
		func(datagram []byte, destination netip.AddrPort) error {
			_, err := self.writeBatch([]p2pUdpQueuedWrite{{packet: datagram, address: destination}})
			if err != nil && !datagramWriteFoundNoRoom(err) && !datagramWriteEndedSocket(err) {
				return nil // this datagram failed, but the socket is still usable
			}
			return err
		},
		func(err error) {
			self.stop(err)
		},
	)
	defer room.Close()

	writes := make([]p2pUdpQueuedWrite, self.batchSize)
	for {
		var first p2pUdpQueuedWrite
		select {
		case <-self.ctx.Done():
			return
		case first = <-self.writes:
		}
		self.spaceMonitor.NotifyAll()
		writes[0] = first
		writeCount := 1
	drain:
		for writeCount < len(writes) {
			select {
			case write := <-self.writes:
				writes[writeCount] = write
				writeCount += 1
			default:
				break drain
			}
		}
		self.spaceMonitor.NotifyAll()

		err := self.writeAll(writes[:writeCount], room)
		for writeIndex := range writeCount {
			MessagePoolReturn(writes[writeIndex].packet)
			writes[writeIndex] = p2pUdpQueuedWrite{}
		}
		if err != nil {
			self.stop(err)
			return
		}
	}
}

// writeAll writes the batch in order. A datagram the system has no room for at
// that moment is lost, as in any full queue on its path, and the ones after it
// are written: macOS and iOS refuse it while the interface's queue is full. room
// ends the socket if it stays full. A write error about one datagram or one
// moment loses that datagram and the batch goes on; only an error that means
// the socket can no longer be written ends it here.
func (self *p2pUdpBatchConn) writeAll(writes []p2pUdpQueuedWrite, room *DatagramRoomLimit) error {
	for 0 < len(writes) {
		writtenCount, err := self.writeBatch(writes)
		if 0 < writtenCount {
			room.Passed()
		}
		if err != nil {
			if len(writes) <= writtenCount {
				if datagramWriteEndedSocket(err) {
					return err
				}
				return nil
			}
			if room.Refused(err, writes[writtenCount].packet, writes[writtenCount].address) {
				writes = writes[writtenCount+1:]
				continue
			}
			if datagramWriteEndedSocket(err) {
				return err
			}
			writes = writes[writtenCount+1:]
			continue
		}
		if writtenCount != len(writes) {
			return errors.New("p2p UDP batch made partial progress")
		}
		return nil
	}
	return nil
}

// datagramWriteEndedSocket reports whether a write error means the socket
// itself can no longer be written. A closed socket, a bad descriptor or a
// non-socket descriptor ends it; errors about one datagram or one moment, such
// as EMSGSIZE, EPERM, ENETUNREACH, EHOSTUNREACH or ECONNREFUSED, fail only that
// datagram on an unwrapped socket and leave it usable.
func datagramWriteEndedSocket(err error) bool {
	return errors.Is(err, net.ErrClosed) ||
		errors.Is(err, os.ErrClosed) ||
		errors.Is(err, syscall.EBADF) ||
		errors.Is(err, syscall.ENOTSOCK)
}

// writeBatch gives the writer one batch at a time: the room limit's last try
// comes from beside the worker.
func (self *p2pUdpBatchConn) writeBatch(writes []p2pUdpQueuedWrite) (int, error) {
	self.writerLock.Lock()
	defer self.writerLock.Unlock()
	return self.writer.writeBatch(writes)
}

// stop atomically rejects future enqueues before closing the kernel socket.
func (self *p2pUdpBatchConn) stop(err error) error {
	self.stateLock.Lock()
	if self.closed {
		self.stateLock.Unlock()
		return nil
	}
	self.closed = true
	self.writeError = err
	self.cancel()
	self.stateLock.Unlock()
	self.spaceMonitor.NotifyAll()
	return self.UDPConn.Close()
}

// enqueue copies the caller-owned packet before reporting socket acceptance.
func (self *p2pUdpBatchConn) enqueue(
	packet []byte,
	address netip.AddrPort,
) (int, error) {
	if len(packet) == 0 || !address.IsValid() {
		return 0, errors.New("invalid p2p UDP write")
	}
	// RTP and RTCP have the version-two high bits. Keep STUN, DTLS/SCTP, and
	// TURN control on their original synchronous socket path; only the
	// negotiated SRTP media lane benefits from the added userspace pipeline.
	if packet[0]&0xc0 != 0x80 {
		return self.writeDirect(packet, address)
	}
	ownedPacket := MessagePoolCopy(packet)
	write := p2pUdpQueuedWrite{
		packet:  ownedPacket,
		address: address,
	}

	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		spaceNotify := self.spaceMonitor.NotifyChannel()
		deadlineNotify := self.writeDeadlineMonitor.NotifyChannel()
		self.writeDeadlineLock.Lock()
		deadline := self.writeDeadline
		self.writeDeadlineLock.Unlock()
		var timerChannel <-chan time.Time
		if deadline.IsZero() {
			if timer != nil {
				timer.Stop()
			}
		} else {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				MessagePoolReturn(ownedPacket)
				return 0, os.ErrDeadlineExceeded
			}
			timerChannel = resetOrCreateTimer(&timer, remaining)
		}
		self.stateLock.Lock()
		if self.closed {
			err := self.writeError
			self.stateLock.Unlock()
			MessagePoolReturn(ownedPacket)
			if err == nil {
				err = net.ErrClosed
			}
			return 0, err
		}
		select {
		case self.writes <- write:
			self.stateLock.Unlock()
			return len(packet), nil
		default:
			self.stateLock.Unlock()
		}
		select {
		case <-self.ctx.Done():
		case <-spaceNotify:
		case <-deadlineNotify:
		case <-timerChannel:
		}
	}
}

// writeDirect preserves the pre-fast-path socket semantics for every control
// and compatibility datagram.
func (self *p2pUdpBatchConn) writeDirect(
	packet []byte,
	address netip.AddrPort,
) (int, error) {
	self.writeDeadlineLock.Lock()
	deadline := self.writeDeadline
	self.writeDeadlineLock.Unlock()
	if !deadline.IsZero() && !time.Now().Before(deadline) {
		return 0, os.ErrDeadlineExceeded
	}
	if self.connected {
		// a connected socket has one peer and refuses WriteTo*
		return self.UDPConn.Write(packet)
	}
	if udpConnection, ok := self.UDPConn.(*net.UDPConn); ok {
		return udpConnection.WriteToUDPAddrPort(packet, address)
	}
	return self.UDPConn.WriteToUDP(packet, net.UDPAddrFromAddrPort(address))
}

// WriteToAddrPort is ICE's allocation-free send entry point.
func (self *p2pUdpBatchConn) WriteToAddrPort(
	packet []byte,
	address netip.AddrPort,
) (int, error) {
	return self.enqueue(packet, address)
}

// WriteToUDPAddrPort preserves the concrete UDP method used by newer Pion.
func (self *p2pUdpBatchConn) WriteToUDPAddrPort(
	packet []byte,
	address netip.AddrPort,
) (int, error) {
	return self.enqueue(packet, address)
}

// WriteTo adapts net.PacketConn callers to the value-form queue.
func (self *p2pUdpBatchConn) WriteTo(
	packet []byte,
	address net.Addr,
) (int, error) {
	udpAddress, ok := address.(*net.UDPAddr)
	if !ok || udpAddress == nil {
		return self.UDPConn.WriteTo(packet, address)
	}
	return self.enqueue(packet, udpAddress.AddrPort())
}

// WriteToUDP adapts the legacy UDP address entry point.
func (self *p2pUdpBatchConn) WriteToUDP(
	packet []byte,
	address *net.UDPAddr,
) (int, error) {
	if address == nil {
		return 0, errors.New("nil p2p UDP destination")
	}
	return self.enqueue(packet, address.AddrPort())
}

// Write queues to the connected UDP peer when one exists.
func (self *p2pUdpBatchConn) Write(packet []byte) (int, error) {
	remoteAddress, ok := self.RemoteAddr().(*net.UDPAddr)
	if !ok || remoteAddress == nil {
		return self.UDPConn.Write(packet)
	}
	return self.enqueue(packet, remoteAddress.AddrPort())
}

// ReadFromAddrPort preserves ICE's allocation-free receive entry point.
func (self *p2pUdpBatchConn) ReadFromAddrPort(
	packet []byte,
) (int, netip.AddrPort, error) {
	if connection, ok := self.UDPConn.(interface {
		ReadFromUDPAddrPort([]byte) (int, netip.AddrPort, error)
	}); ok {
		return connection.ReadFromUDPAddrPort(packet)
	}
	byteCount, address, err := self.UDPConn.ReadFromUDP(packet)
	if err != nil || address == nil {
		return byteCount, netip.AddrPort{}, err
	}
	return byteCount, address.AddrPort(), nil
}

// ReadFromUDPAddrPort preserves the concrete UDP receive method.
func (self *p2pUdpBatchConn) ReadFromUDPAddrPort(
	packet []byte,
) (int, netip.AddrPort, error) {
	return self.ReadFromAddrPort(packet)
}

// SetWriteDeadline bounds how long a write waits for queue space, and a direct
// write on the caller's side. It never reaches the socket: a socket write
// deadline that passes fails every later write of the worker with
// os.ErrDeadlineExceeded, and the worker ends the socket for good. A waiting
// write is woken to re-evaluate the new deadline.
func (self *p2pUdpBatchConn) SetWriteDeadline(deadline time.Time) error {
	self.writeDeadlineLock.Lock()
	self.writeDeadline = deadline
	self.writeDeadlineLock.Unlock()
	self.writeDeadlineMonitor.NotifyAll()
	return nil
}

// SetDeadline sets the queue's write side as SetWriteDeadline does, and the
// socket's read side.
func (self *p2pUdpBatchConn) SetDeadline(deadline time.Time) error {
	self.writeDeadlineLock.Lock()
	self.writeDeadline = deadline
	self.writeDeadlineLock.Unlock()
	self.writeDeadlineMonitor.NotifyAll()
	return self.UDPConn.SetReadDeadline(deadline)
}

// Close rejects future writes, closes the socket, and returns queued owners.
func (self *p2pUdpBatchConn) Close() error {
	var closeErr error
	self.closeOnce.Do(func() {
		closeErr = self.stop(net.ErrClosed)
		self.workerWaitGroup.Wait()
	})
	return closeErr
}
