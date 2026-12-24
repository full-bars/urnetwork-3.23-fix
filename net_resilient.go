package connect

import (
	"context"
	"net"
	// "net/http"

	// "os"
	// "strings"
	"fmt"
	"io"
	"time"
	// "strconv"
	// "slices"

	"crypto/tls"
	// "crypto/ecdsa"
	// "crypto/ed25519"
	// "crypto/elliptic"
	// "crypto/rand"
	// "crypto/rsa"
	// "crypto/x509"
	// "crypto/x509/pkix"
	// "encoding/pem"
	// "encoding/json"
	// "flag"
	// "log"
	// "math/big"

	// "crypto/md5"
	"encoding/binary"
	// "encoding/hex"
	// "syscall"

	mathrand "math/rand"

	"golang.org/x/crypto/cryptobyte"
	// "golang.org/x/net/idna"

	// "google.golang.org/protobuf/proto"

	"src.agwa.name/tlshacks"
)

// see https://upb-syssec.github.io/blog/2023/record-fragmentation/

// resilientLowTtl is the TTL applied to fragments the reorder technique intends
// to have dropped in flight, so the retransmit arrives after the fragments that
// followed it. IP_TTL accepts 1-255 but only 1 is useful: a packet at TTL 1 is
// discarded at the first L3 hop, and anything higher survives that hop, arrives
// first try, and reorders nothing. There is no reorder effect for an on-link
// peer either (a bridged L2 path, or the loopback the tests run over, delivers
// TTL 1 intact), so the technique only bites once a router is in the path.
//
// The value was 0, which no host may emit. Linux rejects that sockopt with
// EINVAL, so the technique was inert there. Windows accepts the sockopt, but
// RFC 1122 3.2.1.7 forbids emitting TTL 0, so it is likely dropped locally
// rather than by a router; the loss is the same either way, but that mechanism
// was never observed, only the sockopt's acceptance.
//
// Ported from urnetwork/connect#196 (fixes urnetwork/connect#195).
const resilientLowTtl = 1

// set this as the `DialTLSContext` or equivalent
// returns a tls connection
func NewResilientDialTlsContext(
	connectSettings *ConnectSettings,
	fragment bool,
	reorder bool,
) DialTlsContextFunction {
	return newResilientDialTlsContext(connectSettings, fragment, reorder, false, nil)
}

// NewResilientDialTlsContextWithSegment is NewResilientDialTlsContext with the
// combined tcp-segment mode available (see ResilientTlsConn.segment).
func NewResilientDialTlsContextWithSegment(
	connectSettings *ConnectSettings,
	fragment bool,
	reorder bool,
	segment bool,
) DialTlsContextFunction {
	return newResilientDialTlsContext(connectSettings, fragment, reorder, segment, nil)
}

func newResilientDialTlsContext(
	connectSettings *ConnectSettings,
	fragment bool,
	reorder bool,
	segment bool,
	nextProtos []string,
) DialTlsContextFunction {
	// one session ticket cache for this dial path, shared by every dial it makes
	// (Clone below keeps the pointer)
	baseTlsConfig := newClientTlsConfig(connectSettings.TlsConfig, nextProtos)
	// the Chrome hello, or Go's (net_tls_hello.go); either goes out through the
	// fragment/reorder layer as one handshake record. Which one a dial presents
	// is read at dial time from the runtime gate (net_tls_hello_gate.go).
	tlsHandshaker := newClientTlsHandshaker(connectSettings.TlsClientHelloFingerprint)
	tlsPath := resilientTlsPath(fragment, reorder, segment)

	return func(
		ctx context.Context,
		network string,
		addr string,
	) (net.Conn, error) {
		switch network {
		case "tcp", "tcp4", "tcp6":
		default:
			panic(fmt.Errorf("Resilient connections only support tcp network."))
		}

		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			panic(err)
		}

		// fmt.Printf("Extender client 1\n")

		// the handshake half of the dial: it wraps whatever connection the
		// dial produced in a resilient conn and runs the tls handshake over
		// it. It does NOT own the connect error path --
		// dialControlTlsWithFamilyFallback owns the connection, because it has
		// to read the family off it before it goes away.
		handshake := func(ctx context.Context, conn net.Conn) (net.Conn, error) {
			rconn := newResilientTlsConn(conn, fragment, reorder, segment)

			// copy and extend
			tlsConfig := baseTlsConfig.Clone()
			tlsConfig.ServerName = host

			var tlsConn net.Conn
			func() {
				tlsCtx, tlsCancel := context.WithTimeout(ctx, connectSettings.TlsTimeout)
				defer tlsCancel()
				// closes the tls connection, and rconn under it, on error
				tlsConn, err = tlsHandshaker.handshake(tlsCtx, rconn, tlsConfig)
			}()
			if err != nil {
				noteTlsHandshake(tlsPath, host, tls.ConnectionState{}, err)
				return nil, err
			}
			var tlsState tls.ConnectionState
			if chromeConn, ok := tlsConn.(*chromeTlsConn); ok {
				tlsState = chromeConn.ConnectionState()
			} else if goConn, ok := tlsConn.(*tls.Conn); ok {
				tlsState = goConn.ConnectionState()
			}
			noteTlsHandshake(tlsPath, host, tlsState, nil)
			// once the stream is established, no longer need the resilient features
			if err := rconn.Off(); err != nil {
				tlsConn.Close()
				return nil, err
			}

			return tlsConn, nil
		}

		// The resilient dialers need the family fallback as much as the normal
		// one does, and wiring it into the normal dialer alone is the wrong
		// half to have. Api posts do not race the dialers: they go through
		// HttpSerial -> serialEval, which sorts the dialers it has already
		// seen succeed by priority, and "fragment" is priority 0 while
		// "normal" is 25 -- so once a launch is warm, the fragment dialer is
		// the FIRST one every serial post tries. Before that it is one of the
		// dialers the parallel hello runs. Either way a post over a
		// blackholed ipv6 path stalled here, in a dialer with no timeout
		// classification and no strike, until serialEval's whole budget was
		// gone -- the exact stall this feature exists to remove, and with
		// nothing recorded to show for it.
		return dialRetryingWithoutTrustAnchors(ctx, func(ctx context.Context) (net.Conn, error) {
			return dialControlTlsWithFamilyFallback(
				ctx, connectSettings, "tcp", addr, connectSettings.DialContext, handshake)
		})
	}
}

// offResilientTlsConn bounds the partial-record drain that Off may perform.
// The completed TLS handshake's context cannot interrupt that raw Write.
func offResilientTlsConn(
	ctx context.Context,
	rconn *ResilientTlsConn,
	noProgressTimeout time.Duration,
) error {
	return withConnWritePhaseDeadline(ctx, rconn, noProgressTimeout, rconn.Off)
}

// adapts techniques to overcome adversarial networks
// the network uses this to the connect to the platform and extenders
// inspiraton for techniques taken from the Jigsaw project Outline SDK

type ResilientTlsConn struct {
	conn     net.Conn
	fragment bool
	reorder  bool
	// segment cuts each tls-record write of the fragment path into two tcp
	// segments, at an interior byte boundary that is NOT a record boundary.
	// With fragment it is the combined mode: a hello split across BOTH small
	// tls records AND small tcp segments, the pair a single-method
	// reassembling middlebox (russia's tspu) does not stitch back together,
	// where record fragmentation alone or tcp segmentation alone each lose
	// (foci 2025, foci-2025-0016). It needs no raw sockets -- the write
	// boundaries are the segmentation -- so it works inside the ios network
	// extension and on non-root android. It composes with reorder, which adds
	// the raw-socket ttl alternation on top where that is available.
	segment bool
	buffer  []byte

	// setTtl replaces the SetSocketTtl syscall; nil means call it directly.
	// This is a test seam so the reorder paths can be observed and made to
	// fail without a router in the way. It is a field rather than a package
	// var so that installing a seam is scoped to one connection.
	setTtl func(SocketHandle, int) error
	// ttlErr holds the first TTL failure seen on this connection, fatal ones
	// included, and is the hook a future metric would read.
	ttlErr error

	enabled bool
}

// must be created before the tls connection starts
func NewResilientTlsConn(conn net.Conn, fragment bool, reorder bool) *ResilientTlsConn {
	return newResilientTlsConn(conn, fragment, reorder, false)
}

// newResilientTlsConn is the full form with the combined-mode tcp
// segmentation (see the `segment` field). The public three-argument
// constructor keeps every existing caller on segment off.
func newResilientTlsConn(conn net.Conn, fragment bool, reorder bool, segment bool) *ResilientTlsConn {
	return &ResilientTlsConn{
		conn:     conn,
		fragment: fragment,
		reorder:  reorder,
		segment:  segment,
		buffer:   []byte{},
		enabled:  true,
	}
}

// Off permanently disables the resilient fragment/reorder layer. It cannot be
// re-enabled: once the TLS stream has been written past, the record boundaries
// needed to realign the fragmentation are no longer known. It drains
// any partially-buffered record first — an earlier Write already returned
// len(b), nil for those bytes, so stranding them would silently lose data
// the caller believes was sent. A partial or failed drain leaves the wire
// state indeterminate: the connection is failed closed (closed, so the
// caller must not hand it back as established) and the drain error is
// returned — io.ErrShortWrite when the drain came up short with a nil
// error. Returns nil on a successful drain or when the buffer is empty.
// Off is not safe for concurrent use with Write.
func (self *ResilientTlsConn) Off() error {
	if 0 < len(self.buffer) {
		n, err := self.conn.Write(self.buffer)
		if err != nil || n < len(self.buffer) {
			if err == nil {
				err = io.ErrShortWrite
			}
			self.failConnection()
			return err
		}
		self.buffer = nil
	}
	// can't turn back on after off because we don't know where to align the tls header
	self.enabled = false
	return nil
}

// failConnection marks the connection unusable after an indeterminate write
// (a partial or failed record send: the peer has part of the bytes and the
// wire state is unknowable). The buffered record is dropped so it is never
// re-sent, the resilient layer is disabled, and the underlying connection is
// closed so later writes fail instead of appending to a corrupt stream.
func (self *ResilientTlsConn) failConnection() {
	self.buffer = nil
	self.enabled = false
	self.conn.Close()
}

// applyTtl sets the socket TTL through ttlCtl, routing via the test seam when
// one is installed so tests can observe and fail the TTL sequence without
// needing a router to actually drop packets. It is the single choke point for
// every TTL write in the resilient paths; the policy for what to do with the
// error lives in applyTtlBestEffort and restoreNativeTtl.
//
// Upstream takes a bare descriptor here. This fork routes through ttlControl so
// the descriptor is borrowed for the syscall only, never dup'd (see
// net_resilient_ttl.go), which is why the signature differs.
func (self *ResilientTlsConn) applyTtl(ttlCtl *ttlControl, ttl int) error {
	return ttlCtl.set(ttl, self.setTtl)
}

// applyTtlBestEffort applies ttl and keeps going if the syscall refuses it,
// recording only the first failure. This is the non-fatal half of a
// deliberately asymmetric policy: a TTL that will not apply costs the reorder
// property for that fragment, but the fragment still goes out whole at the
// native TTL and the record on the wire stays coherent. Failing the dial here
// would trade a working connection for no connection on any socket that
// refuses IPPROTO_IP/IP_TTL, an AF_INET6 socket for one, where
// IPV6_UNICAST_HOPS is the correct option. Rejection is often value-dependent
// rather than blanket (Linux refuses 0 and accepts 64), so a later write may
// well succeed; the first error is kept because it is the most diagnostic, not
// because it predicts the rest.
func (self *ResilientTlsConn) applyTtlBestEffort(ttlCtl *ttlControl, ttl int) {
	if err := self.applyTtl(ttlCtl, ttl); err != nil && self.ttlErr == nil {
		self.ttlErr = err
	}
}

// restoreNativeTtl puts the socket back to its native TTL and fails the
// connection closed if it cannot. This is the fatal half of the policy: unlike
// the low-TTL writes, a failure here is not confined to one fragment, since
// every later packet on the socket, the rest of the handshake included, would
// leave at resilientLowTtl and be discarded at the first L3 hop. Note this
// closes the connection even where nothing on the wire is indeterminate: the
// reorder-only path has written every block by the time it restores, so the
// record the peer holds is complete and coherent, and the connection dies only
// because the socket's future TTL is wrong. A dial failure still beats a
// handshake that hangs. The error is recorded before closing so a metric
// reading ttlErr does not miss precisely the failures that killed connections.
func (self *ResilientTlsConn) restoreNativeTtl(ttlCtl *ttlControl, nativeTtl int) error {
	if err := self.applyTtl(ttlCtl, nativeTtl); err != nil {
		if self.ttlErr == nil {
			self.ttlErr = err
		}
		self.failConnection()
		return err
	}
	return nil
}

// writeRecord writes record whole to w. On any short or failed write the
// connection is failed closed: a partial record on the wire cannot be
// coherently retried — the buffer still holds the full record, so a retry
// would re-send the bytes already on the wire — and the layer is disabled
// and the connection closed so later writes fail instead of appending to
// the corrupt stream. A short write with a nil error is converted to
// io.ErrShortWrite so the caller never mistakes a closed connection for
// success. The buffer is not advanced here; callers advance it past the
// record only after this returns nil.
func (self *ResilientTlsConn) writeRecord(w io.Writer, record []byte) error {
	n, err := w.Write(record)
	if err == nil && n == len(record) {
		return nil
	}
	if err == nil {
		err = io.ErrShortWrite
	}
	self.failConnection()
	return err
}

// combinedSegmentMinLen is the shortest record the combined mode cuts into two
// tcp segments. Below it the record is one `Write`: a cut needs two non-empty
// halves, and splitting a 1-byte record buys no tcp-segment boundary. A real
// fragment carries at least a 5-byte record header, so this never declines a
// fragment the mode means to segment.
const combinedSegmentMinLen = 2

// writeRecordMaybeSegmented writes record to w. In the combined mode
// (`segment`) it cuts the record into two tcp segments at an interior byte
// boundary -- a write boundary that is NOT a tls record boundary -- so the
// record never lands whole in one segment and the segment boundaries fall
// inside records rather than between them. This is the half a middlebox that
// reassembles records from segment starts (or that only inspects records whole
// within a segment) does not stitch, and with the record fragmentation the
// fragment path already performs it is the combined pair of foci 2025. Each
// write fails closed exactly as `writeRecord` does: a short or failed first
// half closes the connection and never reaches the second. Without `segment`
// it is `writeRecord` unchanged, so every single-method dialer is untouched.
func (self *ResilientTlsConn) writeRecordMaybeSegmented(w io.Writer, record []byte) error {
	if !self.segment || len(record) < combinedSegmentMinLen {
		return self.writeRecord(w, record)
	}
	// cut inside the record: neither half is a whole tls record, so no segment
	// carries a complete record and no record is contained by a single segment
	cut := len(record) / 2
	if err := self.writeRecord(w, record[0:cut]); err != nil {
		return err
	}
	return self.writeRecord(w, record[cut:])
}

// writeFragmentsAlternatingTtl sends the server-name portion of the client
// hello one fragment at a time, alternating the socket TTL to force
// retransmits and out-of-order arrival, then writes the tail record. The
// TTL restore is deferred so it runs on every return path; a fragment-write
// failure closes the connection (see writeRecord), so the restore is a
// no-op there — it matters on the paths that hand the connection back
// usable. The explicit restore before the tail record is sequencing, not
// duplicate cleanup: the tail record must go out at the native TTL, which
// the deferred restore would only reach after the write.
func (self *ResilientTlsConn) writeFragmentsAlternatingTtl(tcpConn *net.TCPConn, ttlCtl *ttlControl, nativeTtl int, tlsHeader *tlsHeader, handshakeBytes []byte, serverNameValueEnd int, split int, step int) error {
	// best effort: a defer has nobody to report to
	defer func() { _ = self.applyTtl(ttlCtl, nativeTtl) }()

	self.applyTtlBestEffort(ttlCtl, resilientLowTtl)
	record := tlsHeader.reconstruct(handshakeBytes[0:split])
	if err := self.writeRecordMaybeSegmented(tcpConn, record); err != nil {
		return err
	}

	for i := split; i < serverNameValueEnd; i += step {
		var ttl int
		if 0 == mathrand.Intn(2) {
			ttl = resilientLowTtl
		} else {
			ttl = nativeTtl
		}
		// not the final restore, so best effort
		self.applyTtlBestEffort(ttlCtl, ttl)
		record := tlsHeader.reconstruct(handshakeBytes[i:min(i+step, serverNameValueEnd)])
		if err := self.writeRecordMaybeSegmented(tcpConn, record); err != nil {
			return err
		}
	}

	// checked: the tail and the rest of the handshake still have to leave
	// this socket
	if err := self.restoreNativeTtl(ttlCtl, nativeTtl); err != nil {
		return err
	}

	tailRecord := tlsHeader.reconstruct(handshakeBytes[serverNameValueEnd:])
	return self.writeRecordMaybeSegmented(tcpConn, tailRecord)
}

// writeBlocksAlternatingTtl sends the record in blocks, alternating the
// socket TTL to force retransmits and out-of-order arrival. The TTL restore
// is deferred so it runs on every return path; a block-write failure closes
// the connection (see writeRecord), so the restore is a no-op there — it
// matters on the paths that hand the connection back usable.
func (self *ResilientTlsConn) writeBlocksAlternatingTtl(tcpConn *net.TCPConn, ttlCtl *ttlControl, nativeTtl int, tlsBytes []byte, blockSize int) error {
	// best effort: a defer has nobody to report to
	defer func() { _ = self.applyTtl(ttlCtl, nativeTtl) }()

	for i := 0; i*blockSize < len(tlsBytes); i += 1 {
		var ttl int
		if 0 == i%2 {
			ttl = resilientLowTtl
		} else {
			ttl = nativeTtl
		}
		// not the final restore, so best effort
		self.applyTtlBestEffort(ttlCtl, ttl)
		b := tlsBytes[i*blockSize : min((i+1)*blockSize, len(tlsBytes))]
		if err := self.writeRecord(tcpConn, b); err != nil {
			return err
		}
	}

	// checked: the rest of the handshake still has to leave this socket
	return self.restoreNativeTtl(ttlCtl, nativeTtl)
}

// Write sends b over the underlying connection. While enabled, TLS records
// are intercepted before the write: handshake records (content type 22) that
// carry a server name are fragmented only when fragment is set, and sent
// with alternating socket TTLs only when reorder is set and the underlying
// connection is a *net.TCPConn; every other record is flushed as-is. On
// success Write returns len(b), nil even when part of b remains buffered
// awaiting a complete record; a failure flushing a buffered record drops
// the buffer, disables the layer, and closes the connection (see
// writeRecord), so a later retry cannot append to a corrupt stream. When
// disabled, Write forwards directly to the underlying connection.
func (self *ResilientTlsConn) Write(b []byte) (int, error) {
	if self.enabled {
		self.buffer = append(self.buffer, b...)
		for 5 <= len(self.buffer) {
			tlsHeader := parseTlsHeader(self.buffer[0:5])
			if 5+int(tlsHeader.contentLength) <= len(self.buffer) {
				if tlsHeader.contentType == 22 {
					// handshake
					handshakeBytes := self.buffer[5 : 5+tlsHeader.contentLength]
					clientHello, meta := UnmarshalClientHello(handshakeBytes)
					if clientHello != nil && clientHello.Info.ServerName != nil {
						// send the server name one character at a time
						// for each fragment, alternate the ttl of the connection to force retransmits and out-of-order arrival

						// initialSplitLen := mathrand.Intn((meta.ServerNameValueEnd+meta.ServerNameValueStart)/2-meta.ServerNameValueStart)
						split := meta.ServerNameValueStart + mathrand.Intn((meta.ServerNameValueEnd+meta.ServerNameValueStart)/2-meta.ServerNameValueStart)
						step := 1 + mathrand.Intn(meta.ServerNameValueEnd-split)
						blockSize := 64

						// a fragment write failed after earlier fragments of this
						// record were already sent: the peer has part of the
						// record while the buffer still holds all of it. The
						// record cannot be coherently retried — resending from
						// the start would duplicate the fragments already on
						// the wire. Fail the connection: drop the buffered
						// record, disable the layer, and close the connection
						// so a later retry cannot append to the corrupt
						// stream. (Handled by writeRecord below.)

						if tcpConn, ok := self.conn.(*net.TCPConn); ok {

							if self.fragment && self.reorder {
								tcpConn.SetNoDelay(true)

								ttlCtl, err := newTtlControl(tcpConn)
								if err != nil {
									// nothing has hit the wire yet: the buffer
									// still holds the whole record and the wire
									// is clean. The close is for caller-retry
									// safety: b was already appended to the
									// buffer, so a retry would double-append.
									self.failConnection()
									return 0, err
								}

								nativeTtl := ttlCtl.get()
								if nativeTtl <= 0 {
									// syscall failed or returned a value we can't safely restore
									// (setting back to 0 would drop all packets at the first hop)
									record := tlsHeader.reconstruct(handshakeBytes)
									if err := self.writeRecord(tcpConn, record); err != nil {
										return 0, err
									}
									self.buffer = self.buffer[5+tlsHeader.contentLength:]
									continue
								}

								if err := self.writeFragmentsAlternatingTtl(tcpConn, ttlCtl, nativeTtl, tlsHeader, handshakeBytes, meta.ServerNameValueEnd, split, step); err != nil {
									return 0, err
								}

							} else if self.fragment {

								if self.segment {
									// the two writes of a record must leave as two segments: without
									// NODELAY Nagle may coalesce them and erase the cut. The segmentation
									// is best effort: Go already enables TCP_NODELAY, and the kernel may
									// still merge small writes.
									tcpConn.SetNoDelay(true)
								}

								record := tlsHeader.reconstruct(handshakeBytes[0:split])
								if err := self.writeRecordMaybeSegmented(tcpConn, record); err != nil {
									return 0, err
								}

								for i := split; i < meta.ServerNameValueEnd; i += step {
									record := tlsHeader.reconstruct(handshakeBytes[i:min(i+step, meta.ServerNameValueEnd)])
									if err := self.writeRecordMaybeSegmented(tcpConn, record); err != nil {
										return 0, err
									}
								}

								record = tlsHeader.reconstruct(handshakeBytes[meta.ServerNameValueEnd:])
								if err := self.writeRecordMaybeSegmented(tcpConn, record); err != nil {
									return 0, err
								}

							} else if self.reorder {

								tlsBytes := tlsHeader.reconstruct(handshakeBytes)

								tcpConn.SetNoDelay(true)

								ttlCtl, err := newTtlControl(tcpConn)
								if err != nil {
									// nothing has hit the wire yet: the buffer
									// still holds the whole record and the wire
									// is clean. The close is for caller-retry
									// safety: b was already appended to the
									// buffer, so a retry would double-append.
									self.failConnection()
									return 0, err
								}

								nativeTtl := ttlCtl.get()
								if nativeTtl <= 0 {
									// syscall failed; fall back to a single write
									if err := self.writeRecord(tcpConn, tlsBytes); err != nil {
										return 0, err
									}
									self.buffer = self.buffer[5+tlsHeader.contentLength:]
									continue
								}

								if err := self.writeBlocksAlternatingTtl(tcpConn, ttlCtl, nativeTtl, tlsBytes, blockSize); err != nil {
									return 0, err
								}

							} else {
								record := tlsHeader.reconstruct(handshakeBytes)
								if err := self.writeRecord(tcpConn, record); err != nil {
									return 0, err
								}
							}

						} else {

							if self.fragment {
								// no SetNoDelay here: a generic net.Conn exposes no socket option
								// and there are no raw sockets on this path. The write boundaries
								// are the segmentation only when the conn is the socket itself;
								// behind a proxy the proxy re-segments.
								record := tlsHeader.reconstruct(handshakeBytes[0:split])
								if err := self.writeRecordMaybeSegmented(self.conn, record); err != nil {
									return 0, err
								}

								for i := split; i < meta.ServerNameValueEnd; i += step {
									record := tlsHeader.reconstruct(handshakeBytes[i:min(i+step, meta.ServerNameValueEnd)])
									if err := self.writeRecordMaybeSegmented(self.conn, record); err != nil {
										return 0, err
									}
								}

								record = tlsHeader.reconstruct(handshakeBytes[meta.ServerNameValueEnd:])
								if err := self.writeRecordMaybeSegmented(self.conn, record); err != nil {
									return 0, err
								}
							} else {
								record := tlsHeader.reconstruct(handshakeBytes)
								if err := self.writeRecord(self.conn, record); err != nil {
									return 0, err
								}
							}

						}

					} else {
						// flush the raw record; a short or failed write leaves a
						// partial record on the wire, so writeRecord fails closed
						if err := self.writeRecord(self.conn, self.buffer[0:5+tlsHeader.contentLength]); err != nil {
							return 0, err
						}
					}
				} else {
					// flush the raw record; a short or failed write leaves a
					// partial record on the wire, so writeRecord fails closed
					if err := self.writeRecord(self.conn, self.buffer[0:5+tlsHeader.contentLength]); err != nil {
						return 0, err
					}
				}

				self.buffer = self.buffer[5+tlsHeader.contentLength:]
			} else {
				break
			}
		}
		return len(b), nil
	} else {
		return self.conn.Write(b)
	}
}

// Read forwards to the underlying connection; the resilient layer only
// transforms writes, never reads.
func (self *ResilientTlsConn) Read(b []byte) (int, error) {
	return self.conn.Read(b)
}

// Close closes the underlying connection, completing the net.Conn
// implementation that tls.Client runs over.
func (self *ResilientTlsConn) Close() error {
	return self.conn.Close()
}

// LocalAddr returns the underlying connection's local address.
func (self *ResilientTlsConn) LocalAddr() net.Addr {
	return self.conn.LocalAddr()
}

// RemoteAddr returns the underlying connection's remote address.
func (self *ResilientTlsConn) RemoteAddr() net.Addr {
	return self.conn.RemoteAddr()
}

// SetDeadline forwards the deadline to the underlying connection.
func (self *ResilientTlsConn) SetDeadline(t time.Time) error {
	return self.conn.SetDeadline(t)
}

// SetReadDeadline forwards the read deadline to the underlying connection.
func (self *ResilientTlsConn) SetReadDeadline(t time.Time) error {
	return self.conn.SetReadDeadline(t)
}

// SetWriteDeadline forwards the write deadline to the underlying connection.
func (self *ResilientTlsConn) SetWriteDeadline(t time.Time) error {
	return self.conn.SetWriteDeadline(t)
}

type tlsHeader struct {
	contentType   byte
	tlsVersion    uint16
	contentLength uint16
}

func parseTlsHeader(b []byte) *tlsHeader {
	return &tlsHeader{
		contentType:   b[0],
		tlsVersion:    binary.BigEndian.Uint16(b[1:3]),
		contentLength: binary.BigEndian.Uint16(b[3:5]),
	}
}

// reconstruct frames content as a standalone TLS record: it allocates a
// 5+len(content) slice carrying this record's content type and version with
// the length field recomputed from len(content). Used to re-frame the
// client-hello fragments that Write emits.
func (self *tlsHeader) reconstruct(content []byte) []byte {
	b := make([]byte, 5+len(content))
	b[0] = self.contentType
	binary.BigEndian.PutUint16(b[1:3], self.tlsVersion)
	binary.BigEndian.PutUint16(b[3:5], uint16(len(content)))
	copy(b[5:5+len(content)], content)
	return b
}

// https://github.com/AGWA/tlshacks/blob/main/client_hello.go

type clientHelloMeta struct {
	ServerNameValueStart int
	ServerNameValueEnd   int
}

func UnmarshalClientHello(handshakeBytes []byte) (*tlshacks.ClientHelloInfo, *clientHelloMeta) {
	info := &tlshacks.ClientHelloInfo{Raw: handshakeBytes}
	meta := &clientHelloMeta{}
	handshakeMessage := cryptobyte.String(handshakeBytes)

	handshakeMessageLength := len(handshakeMessage)

	var messageType uint8
	if !handshakeMessage.ReadUint8(&messageType) || messageType != 1 {
		// fmt.Printf("hello 1\n")
		return nil, nil
	}

	handshakeStart := handshakeMessageLength - len(handshakeMessage)

	var clientHello cryptobyte.String
	if !handshakeMessage.ReadUint24LengthPrefixed(&clientHello) || !handshakeMessage.Empty() {
		// fmt.Printf("hello 2\n")
		return nil, nil
	}

	clientHelloLength := len(clientHello)

	if !clientHello.ReadUint16((*uint16)(&info.Version)) {
		// fmt.Printf("hello 3\n")
		return nil, nil
	}

	if !clientHello.ReadBytes(&info.Random, 32) {
		// fmt.Printf("hello 4\n")
		return nil, nil
	}

	if !clientHello.ReadUint8LengthPrefixed((*cryptobyte.String)(&info.SessionID)) {
		// fmt.Printf("hello 5\n")
		return nil, nil
	}

	var cipherSuites cryptobyte.String
	if !clientHello.ReadUint16LengthPrefixed(&cipherSuites) {
		// fmt.Printf("hello 6\n")
		return nil, nil
	}
	info.CipherSuites = []tlshacks.CipherSuite{}
	for !cipherSuites.Empty() {
		var suite uint16
		if !cipherSuites.ReadUint16(&suite) {
			// fmt.Printf("hello 7\n")
			return nil, nil
		}
		info.CipherSuites = append(info.CipherSuites, tlshacks.MakeCipherSuite(suite))
	}

	var compressionMethods cryptobyte.String
	if !clientHello.ReadUint8LengthPrefixed(&compressionMethods) {
		// fmt.Printf("hello 8\n")
		return nil, nil
	}
	info.CompressionMethods = []tlshacks.CompressionMethod{}
	for !compressionMethods.Empty() {
		var method uint8
		if !compressionMethods.ReadUint8(&method) {
			// fmt.Printf("hello 9\n")
			return nil, nil
		}
		info.CompressionMethods = append(info.CompressionMethods, tlshacks.CompressionMethod(method))
	}

	info.Extensions = []tlshacks.Extension{}

	if clientHello.Empty() {
		// fmt.Printf("hello 10\n")
		return info, meta
	}

	clientHelloStart := clientHelloLength - len(clientHello)

	var extensions cryptobyte.String
	if !clientHello.ReadUint16LengthPrefixed(&extensions) {
		// fmt.Printf("hello 11\n")
		return nil, nil
	}
	extensionsLength := len(extensions)

	extensionParsers := map[uint16]func([]byte) tlshacks.ExtensionData{
		0:  tlshacks.ParseServerNameData,
		10: tlshacks.ParseSupportedGroupsData,
		11: tlshacks.ParseECPointFormatsData,
		16: tlshacks.ParseALPNData,
		18: tlshacks.ParseEmptyExtensionData,
		22: tlshacks.ParseEmptyExtensionData,
		23: tlshacks.ParseEmptyExtensionData,
		49: tlshacks.ParseEmptyExtensionData,
	}

	for !extensions.Empty() {
		var extType uint16
		var extData cryptobyte.String

		start := extensionsLength - len(extensions)
		if !extensions.ReadUint16(&extType) || !extensions.ReadUint16LengthPrefixed(&extData) {
			// fmt.Printf("hello 12\n")
			return nil, nil
		}
		end := extensionsLength - len(extensions)

		parseData := extensionParsers[extType]
		if parseData == nil {
			parseData = tlshacks.ParseUnknownExtensionData
		}
		data := parseData(extData)

		info.Extensions = append(info.Extensions, tlshacks.Extension{
			Type:    extType,
			Name:    tlshacks.Extensions[extType].Name,
			Grease:  tlshacks.Extensions[extType].Grease,
			Private: tlshacks.Extensions[extType].Private,
			Data:    data,
		})

		switch extType {
		case 0:
			info.Info.ServerName = &data.(*tlshacks.ServerNameData).HostName
			meta.ServerNameValueStart = handshakeStart + clientHelloStart + start
			meta.ServerNameValueEnd = handshakeStart + clientHelloStart + end
		case 16:
			info.Info.Protocols = data.(*tlshacks.ALPNData).Protocols
		case 18:
			info.Info.SCTs = true
		}

	}

	if !clientHello.Empty() {
		// fmt.Printf("hello 13\n")
		return nil, nil
	}

	info.Info.JA3String = tlshacks.JA3String(info)
	info.Info.JA3Fingerprint = tlshacks.JA3Fingerprint(info.Info.JA3String)

	// fmt.Printf("hello 14\n")
	return info, meta
}
