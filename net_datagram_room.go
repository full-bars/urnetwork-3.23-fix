package connect

import (
	"bytes"
	"errors"
	"net/netip"
	"sync"
	"syscall"
	"time"
)

// How long a socket may find no room for any datagram before its carrier ends.
// It is quic-go's sendNoRoomLimit, for the sockets that quic-go does not write,
// with the reasons given there: a slow link's full queue moves, and lets one of
// many datagrams through in this time. One that lets none through stands still,
// and the carrier's own silence would show it much later, since the peer goes on
// sending. It must end before the client gives up on what it carries: an exit
// leaves 12 s after its last acknowledgement while its carrier is up
// (MultiClientSettings.WarmAckTimeout), and a carrier that has ended stops that
// clock. As there, small datagrams that get through beside refused large ones
// keep the carrier.
const datagramRoomLimit = 5 * time.Second

// DatagramRoomLimit is what a carrier does about datagrams its socket had no
// room for (datagramWriteFoundNoRoom). Each is lost, as in any full queue on its
// path, and the carrier goes on. Once none got through for datagramRoomLimit the
// carrier ends, with the error of the first. The writer tells it of every write
// (Passed, Refused).
//
// The first refused datagram is kept and written once more at the limit, so a
// carrier that had nothing else to send in the meantime does not end for a queue
// that has room again.
type DatagramRoomLimit struct {
	write func(datagram []byte, destination netip.AddrPort) error
	end   func(err error)

	stateLock sync.Mutex
	// the first refusal since a datagram got through, nil if there is none
	refusal *datagramRefusal
	closed  bool
}

type datagramRefusal struct {
	err         error
	datagram    []byte
	destination netip.AddrPort
	// released as the refusal clears: its function reaches the carrier, which
	// can close first
	timer *releasableTimer
}

// NewDatagramRoomLimit makes the limit of one socket. write writes one datagram
// to it, beside the carrier's writer, and end ends the carrier without waiting
// for its writer.
func NewDatagramRoomLimit(
	write func(datagram []byte, destination netip.AddrPort) error,
	end func(err error),
) *DatagramRoomLimit {
	return &DatagramRoomLimit{
		write: write,
		end:   end,
	}
}

// Passed notes that a datagram got through.
func (self *DatagramRoomLimit) Passed() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.clearLocked()
}

// Refused notes a datagram that was not written, and reports whether it is only
// lost, for want of room. Any other error is the socket's end. The datagram
// stays the caller's.
func (self *DatagramRoomLimit) Refused(err error, datagram []byte, destination netip.AddrPort) bool {
	if !datagramWriteFoundNoRoom(err) {
		return false
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.closed || self.refusal != nil {
		return true
	}
	refusal := &datagramRefusal{
		err:         err,
		datagram:    bytes.Clone(datagram),
		destination: destination,
	}
	refusal.timer = newReleasableTimer(datagramRoomLimit, func() { self.tryAgain(refusal) })
	self.refusal = refusal
	return true
}

// Close ends the limit with its carrier.
func (self *DatagramRoomLimit) Close() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.closed = true
	self.clearLocked()
}

func (self *DatagramRoomLimit) clearLocked() {
	if self.refusal != nil {
		self.refusal.timer.Release()
		self.refusal = nil
	}
}

func (self *DatagramRoomLimit) tryAgain(refusal *datagramRefusal) {
	if !self.isCurrent(refusal) {
		return
	}
	err := self.write(refusal.datagram, refusal.destination)
	if err == nil {
		self.clearRefusal(refusal)
		return
	}
	// a datagram may have got through beside this one
	if !self.isCurrent(refusal) {
		return
	}
	if datagramWriteFoundNoRoom(err) {
		err = refusal.err
	}
	self.end(err)
}

// clearRefusal clears refusal if it still stands. A retry can finish after a
// datagram got through and a newer refusal started, and that one keeps its timer.
func (self *DatagramRoomLimit) clearRefusal(refusal *datagramRefusal) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.refusal == refusal {
		self.clearLocked()
	}
}

func (self *DatagramRoomLimit) isCurrent(refusal *datagramRefusal) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.refusal == refusal
}

// Whether a datagram write failed only for want of room in the kernel now:
// that datagram is lost, as at a full queue, and its socket is fine. EAGAIN
// (EWOULDBLOCK) is a nonblocking socket's full send buffer. ENOBUFS is a full
// interface output queue, which Darwin and the BSDs return for a datagram even
// on a nonblocking socket. Go's net writes wait for room only on EAGAIN, so a
// write returns ENOBUFS to its caller. 10055 is winsock's WSAENOBUFS; no other
// system returns it.
//
// Upstream keeps this in ip.go.
func datagramWriteFoundNoRoom(err error) bool {
	return errors.Is(err, syscall.EAGAIN) ||
		errors.Is(err, syscall.EWOULDBLOCK) ||
		errors.Is(err, syscall.ENOBUFS) ||
		errors.Is(err, syscall.Errno(10055))
}
