package extender

import (
	"context"
	"errors"
	"net"
	"sync"

	quic "github.com/quic-go/quic-go"
)

// The bounds on quic handshakes that are not complete (EXTENDER.md A9).
//
// A quic connection takes a connection slot only once its handshake is
// complete, and by then its first packet has already cost a connection, its
// goroutines and a signed certificate. The address of that packet is only a
// claim, so counting it against a source would let anyone use up the budget of
// another. The first handshakes are taken as they come. Past a small number of
// them a new client is asked for a Retry, one round trip that proves its address
// and keeps nothing here meanwhile, and a proven address is held to the bounds a
// connection has.

// Handshakes in progress, over every udp carrier, past which a new client is
// asked to prove its address. An honest handshake ends in a few round trips, so
// this many at once is a flood or a crowd, and a crowd loses one round trip.
const extenderQuicHandshakeRetryCount = 64

// The handshakes in progress of one server. Safe for concurrent use.
type extenderQuicHandshakes struct {
	maxCount          int
	maxCountPerSource int

	stateLock sync.Mutex
	count     int
	// the handshakes of proven addresses alone, by source
	sourceCounts map[string]int
}

func newExtenderQuicHandshakes(settings *ExtenderSettings) *extenderQuicHandshakes {
	return &extenderQuicHandshakes{
		maxCount:          settings.MaxConnectionCount,
		maxCountPerSource: settings.MaxConnectionCountPerSource,
		sourceCounts:      map[string]int{},
	}
}

// Whether a client whose address is only claimed must prove it first. Half of a
// small total stays out of reach of claimed addresses.
func (self *extenderQuicHandshakes) needsAddressProof(net.Addr) bool {
	retryCount := extenderQuicHandshakeRetryCount
	if 0 < self.maxCount {
		retryCount = min(retryCount, self.maxCount/2)
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return retryCount <= self.count
}

// Counts one handshake until the returned release, which can be called more than
// once, and reports whether it is within the bounds.
func (self *extenderQuicHandshakes) begin(remoteAddr net.Addr, proven bool) (func(), bool) {
	source := connectionSource(remoteAddr)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if 0 < self.maxCount && self.maxCount <= self.count {
		return nil, false
	}
	if proven {
		if 0 < self.maxCountPerSource && self.maxCountPerSource <= self.sourceCounts[source] {
			return nil, false
		}
		self.sourceCounts[source] += 1
	}
	self.count += 1
	return sync.OnceFunc(func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.count -= 1
		if !proven {
			return
		}
		if count := self.sourceCounts[source] - 1; 0 < count {
			self.sourceCounts[source] = count
		} else {
			delete(self.sourceCounts, source)
		}
	}), true
}

type extenderQuicHandshakeContextKey struct{}

// The connection context hook of a quic transport, which runs before anything is
// made for the connection. The context ends with the connection, so a handshake
// that fails or goes silent is released there.
func (self *extenderQuicHandshakes) connContext(ctx context.Context, info *quic.ClientInfo) (context.Context, error) {
	release, ok := self.begin(info.RemoteAddr, info.AddrVerified)
	if !ok {
		return nil, errors.New("the source is over its handshake bound")
	}
	context.AfterFunc(ctx, release)
	return context.WithValue(ctx, extenderQuicHandshakeContextKey{}, release), nil
}

// Releases the handshake of a connection that completed it.
func (self *extenderQuicHandshakes) complete(quicConn *quic.Conn) {
	if release, ok := quicConn.Context().Value(extenderQuicHandshakeContextKey{}).(func()); ok {
		release()
	}
}
