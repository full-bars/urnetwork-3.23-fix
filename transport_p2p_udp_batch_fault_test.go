//go:build !js

// Deterministic coverage for UDP batch write errors that concern one datagram
// or one moment. No test here touches a real socket, sleeps on wall time, or
// depends on the platform batch syscall.
package connect

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
)

// p2pUdpBatchFailWriter records each datagram it writes and fails the datagram
// whose second byte is in failWith, as a real socket can.
type p2pUdpBatchFailWriter struct {
	stateLock sync.Mutex
	written   []byte
	failWith  map[byte]error
}

func (self *p2pUdpBatchFailWriter) writeBatch(
	writes []p2pUdpQueuedWrite,
) (int, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for writeIndex, write := range writes {
		if err, ok := self.failWith[write.packet[1]]; ok {
			return writeIndex, err
		}
		self.written = append(self.written, write.packet[1])
	}
	return len(writes), nil
}

func (self *p2pUdpBatchFailWriter) writtenPackets() []byte {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([]byte(nil), self.written...)
}

// warmP2pUdpBatchMessagePool starts the package pool's background goroutine
// outside a synctest bubble, where a durable block would end the bubble.
func warmP2pUdpBatchMessagePool() {
	packet := MessagePoolCopy([]byte{0x80})
	MessagePoolReturn(packet)
}

func p2pUdpBatchSyscallError(errno syscall.Errno) error {
	return &net.OpError{
		Op:  "write",
		Net: "udp",
		Err: os.NewSyscallError("write", errno),
	}
}

// newP2pUdpBatchFaultTestConn builds the production queue around a fake socket
// and a controlled writer, with the worker left stopped so a test can prefetch
// a known batch.
func newP2pUdpBatchFaultTestConn(
	writer p2pUdpBatchWriter,
	queueSize int,
	batchSize int,
	start bool,
) *p2pUdpBatchConn {
	ctx, cancel := context.WithCancel(context.Background())
	connection := &p2pUdpBatchConn{
		UDPConn:              newP2pUdpBatchTestSocket(nil),
		ctx:                  ctx,
		cancel:               cancel,
		writes:               make(chan p2pUdpQueuedWrite, queueSize),
		batchSize:            batchSize,
		writer:               writer,
		spaceMonitor:         NewMonitor(),
		writeDeadlineMonitor: NewMonitor(),
	}
	if start {
		connection.workerWaitGroup.Add(1)
		go HandleError(connection.run)
	}
	return connection
}

func startP2pUdpBatchFaultTestConn(connection *p2pUdpBatchConn) {
	connection.workerWaitGroup.Add(1)
	go HandleError(connection.run)
}

// An error about one datagram or one moment is that datagram's loss: the
// datagram is dropped, the rest of the batch and later writes go out, and the
// socket stays usable, as on an unwrapped UDP socket.
func TestP2pUdpBatchConnDropsPerDatagramErrorAndKeepsSocket(t *testing.T) {
	for _, testCase := range []struct {
		name string
		err  error
	}{
		{"EMSGSIZE", p2pUdpBatchSyscallError(syscall.EMSGSIZE)},
		{"EPERM", p2pUdpBatchSyscallError(syscall.EPERM)},
		{"ENETUNREACH", p2pUdpBatchSyscallError(syscall.ENETUNREACH)},
		{"EHOSTUNREACH", p2pUdpBatchSyscallError(syscall.EHOSTUNREACH)},
		{"ECONNREFUSED", p2pUdpBatchSyscallError(syscall.ECONNREFUSED)},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			warmP2pUdpBatchMessagePool()
			synctest.Test(t, func(t *testing.T) {
				writer := &p2pUdpBatchFailWriter{
					failWith: map[byte]error{2: testCase.err},
				}
				connection := newP2pUdpBatchFaultTestConn(writer, 8, 4, false)
				defer connection.Close()
				destination := netip.MustParseAddrPort("127.0.0.1:32132")
				for _, packetId := range []byte{1, 2, 3, 4} {
					if _, err := connection.WriteToAddrPort(
						[]byte{0x80, packetId},
						destination,
					); err != nil {
						t.Fatal(err)
					}
				}
				startP2pUdpBatchFaultTestConn(connection)
				synctest.Wait()
				select {
				case <-connection.ctx.Done():
					t.Fatalf(
						"a per-datagram %s error ended the socket: %v",
						testCase.name,
						connection.writeError,
					)
				default:
				}
				if written := writer.writtenPackets(); !bytes.Equal(
					written,
					[]byte{1, 3, 4},
				) {
					t.Fatalf("written %v, want [1 3 4]", written)
				}
				if _, err := connection.WriteToAddrPort(
					[]byte{0x80, 5},
					destination,
				); err != nil {
					t.Fatalf("write after a per-datagram error: %v", err)
				}
				synctest.Wait()
				if written := writer.writtenPackets(); !bytes.Equal(
					written,
					[]byte{1, 3, 4, 5},
				) {
					t.Fatalf("written %v, want [1 3 4 5]", written)
				}
			})
		})
	}
}

// Only an error that means the socket itself is unusable ends it, and its
// error becomes the deterministic error of later writes.
func TestP2pUdpBatchConnEndsSocketOnUnusableSocketError(t *testing.T) {
	for _, testCase := range []struct {
		name string
		err  error
	}{
		{"ErrClosed", net.ErrClosed},
		{"EBADF", p2pUdpBatchSyscallError(syscall.EBADF)},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			warmP2pUdpBatchMessagePool()
			synctest.Test(t, func(t *testing.T) {
				writer := &p2pUdpBatchFailWriter{
					failWith: map[byte]error{1: testCase.err},
				}
				connection := newP2pUdpBatchFaultTestConn(writer, 8, 4, false)
				defer connection.Close()
				destination := netip.MustParseAddrPort("127.0.0.1:32134")
				if _, err := connection.WriteToAddrPort(
					[]byte{0x80, 1},
					destination,
				); err != nil {
					t.Fatal(err)
				}
				startP2pUdpBatchFaultTestConn(connection)
				synctest.Wait()
				select {
				case <-connection.ctx.Done():
				default:
					t.Fatalf(
						"an unusable-socket %s error left the socket open",
						testCase.name,
					)
				}
				if _, err := connection.WriteToAddrPort(
					[]byte{0x80, 2},
					destination,
				); !errors.Is(err, testCase.err) {
					t.Fatalf("future write error = %v, want %v", err, testCase.err)
				}
			})
		})
	}
}
