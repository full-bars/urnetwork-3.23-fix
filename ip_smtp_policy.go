package connect

import (
	"bytes"
	"encoding/binary"
	"net"
	"sync"
	"time"

	"github.com/urnetwork/connect/protocol"
	"github.com/urnetwork/glog"
)

// SMTP routing and encryption policy is enforced before the general CFAA
// policy. Port 25 is deliberately local-only. Port 465 must begin with a TLS
// ClientHello; port 587 may send only bounded SMTP negotiation until STARTTLS
// is immediately followed by a TLS ClientHello. Alternate submission ports
// take their standard port's rules: 2465 follows 465, and 2525, 2587 and 3535
// follow 587 (smtpStandardPort).
const (
	smtpLocalPort                 = 25
	smtpImplicitTlsPort           = 465
	smtpStartTlsPort              = 587
	smtpTlsClientHelloPrefixBytes = 9
	smtpMaxNegotiationBytes       = 2048
	smtpMaxCommandLineBytes       = 510 // RFC 5321's 512 includes CRLF.
	smtpMaxFlowCount              = 1024
	smtpMaxOwnerFlowCount         = 128
	smtpMaxOwnerCount             = 1024
	smtpMaxConnectionsPerHour     = 60
	smtpConnectionWindow          = time.Hour
	smtpFinLinger                 = 2 * time.Minute
	smtpFlowIdleTimeout           = 5 * time.Minute
)

var smtpLimitLogThrottle = newLogThrottle(time.Minute)

type smtpEgressVerdict uint8

const (
	smtpEgressNotApplicable smtpEgressVerdict = iota
	smtpEgressAllow
	smtpEgressReject
	// smtpEgressRejectLatched means the flow was already rejected and the
	// reset was already sent. Callers must drop silently, not re-send a
	// reset (avoids provider egress amplification for a client that ignores
	// the RST and keeps transmitting).
	smtpEgressRejectLatched
	smtpEgressConnectionLimit
)

// permitsSend reports whether the client send path may forward the packet. A
// packet the SMTP guard does not govern (every non-SMTP flow) is permitted:
// only an explicit reject, or a latched reject, stops it. Treating
// smtpEgressNotApplicable as a refusal dropped all ordinary client traffic.
func (self smtpEgressVerdict) permitsSend() bool {
	return self == smtpEgressAllow || self == smtpEgressNotApplicable
}

func smtpRoutesLocally(ipPath *IpPath) bool {
	return ipPath != nil &&
		ipPath.Protocol == IpProtocolTcp &&
		ipPath.DestinationPort == smtpLocalPort
}

func smtpNeedsEncryptionInspection(ipPath *IpPath) bool {
	if ipPath == nil || ipPath.Protocol != IpProtocolTcp {
		return false
	}
	return smtpStandardPort(ipPath.DestinationPort) != 0
}

func smtpStandardPort(port int) int {
	switch port {
	case 465, 2465:
		return smtpImplicitTlsPort
	case 587, 2525, 2587, 3535:
		return smtpStartTlsPort
	}
	return 0
}

// smtpFlowKey is the exact outbound tuple. The IP version is explicit so an
// IPv4 flow cannot collide with an IPv4-mapped IPv6 flow.
type smtpFlowKey struct {
	// ownerId namespaces provider-side flows by the authenticated remote
	// client. Tunnel clients can reuse the same virtual IP address and TCP
	// tuple, so the provider must not let one client's verdict latch another
	// client's connection. Client-side guards use the zero Id.
	ownerId         Id
	sourceIp        [net.IPv6len]byte
	destinationIp   [net.IPv6len]byte
	sourcePort      uint16
	destinationPort uint16
	ipVersion       uint8
}

func smtpFlowKeyForOwnerPath(ownerId Id, ipPath *IpPath) (smtpFlowKey, bool) {
	if ipPath == nil ||
		ipPath.Protocol != IpProtocolTcp ||
		ipPath.SourcePort < 0 || 65535 < ipPath.SourcePort ||
		ipPath.DestinationPort < 0 || 65535 < ipPath.DestinationPort {
		return smtpFlowKey{}, false
	}

	var sourceIp net.IP
	var destinationIp net.IP
	switch ipPath.Version {
	case 4:
		sourceIp = ipPath.SourceIp.To4()
		destinationIp = ipPath.DestinationIp.To4()
	case 6:
		sourceIp = ipPath.SourceIp.To16()
		destinationIp = ipPath.DestinationIp.To16()
	default:
		return smtpFlowKey{}, false
	}
	if sourceIp == nil || destinationIp == nil {
		return smtpFlowKey{}, false
	}

	key := smtpFlowKey{
		ownerId:         ownerId,
		sourcePort:      uint16(ipPath.SourcePort),
		destinationPort: uint16(ipPath.DestinationPort),
		ipVersion:       uint8(ipPath.Version),
	}
	copy(key.sourceIp[:], sourceIp)
	copy(key.destinationIp[:], destinationIp)
	return key, true
}

type smtp587Phase uint8

const (
	smtp587Negotiating smtp587Phase = iota
	smtp587ExpectClientHello
)

type smtpFlowState struct {
	destinationPort int

	synSeen bool
	synSeq  uint32

	baseSequence uint32
	baseSet      bool
	stream       []byte
	parseOffset  int
	phase587     smtp587Phase

	secure       bool
	rejected     bool
	limitUntil   time.Time
	finUntil     time.Time
	lastUsed     uint64
	lastUsedTime time.Time
}

// smtpConnectionRecord is one admitted mail connection of an owner: the
// tuple, its SYN sequence and the time it opened, kept apart from the flow
// table so a retransmitted SYN is still recognized after flow eviction.
type smtpConnectionRecord struct {
	key      smtpFlowKey
	sequence uint32
	at       time.Time
	closed   bool
}

// smtpEgressGuard keeps only the bounded, pre-encryption prefix of each SMTP
// flow. Once TLS is identified the prefix remains as a retransmission guard:
// bytes that overlap the validated negotiation must match, while later TLS
// sequence space stays opaque. A fresh SYN replaces the marker on tuple reuse.
// A FIN retains the marker for a bounded linger so retransmitted encrypted
// data still passes; RST removes it immediately.
//
// A provider's flow table is shared by all of its clients, so one owner keeps at
// most smtpMaxOwnerFlowCount of the smtpMaxFlowCount entries, whatever the
// entries are. At its share an owner makes room among its own flows.
//
// The guard also limits how many mail connections each authenticated provider
// owner opens in a rolling window (smtpMaxConnectionsPerHour), so a client
// cannot send bulk mail from a provider address. It counts the SYNs that open
// a flow and keeps each owner's admitted SYN identities apart from its flows;
// the zero owner (client-side guards) has no connection limit.
//
// One lock is intentionally sufficient: it is touched only by submission
// ports (465, 587 and their alternates), and a single SMTP stream's packets
// are ordered through the lock. The map and every field have useful zero
// values, which keeps fixture-built clients safe.
type smtpEgressGuard struct {
	stateLock sync.Mutex
	flows     map[smtpFlowKey]*smtpFlowState
	// the flows of each provider owner; the zero owner is not counted
	ownerFlowCounts map[Id]int
	clock           uint64
	timeNow         func() time.Time
	// Production has no natMemoryReservation ledger; the fixed table and per-owner cap bound memory.
	ownerConnections map[Id][]smtpConnectionRecord
	nextOwnerExpiry  time.Time
}

func (self *smtpEgressGuard) inspect(ipPath *IpPath, payload []byte) smtpEgressVerdict {
	return self.inspectForOwner(Id{}, ipPath, payload)
}

// closeOwnerConnectionWithLock marks the owner's active connection record for
// key ended so a later SYN on the same tuple and sequence opens and counts a
// new downstream connection. Retained records still expire by window.
func (self *smtpEgressGuard) closeOwnerConnectionWithLock(ownerId Id, key smtpFlowKey) {
	if ownerId == (Id{}) {
		return
	}
	times := self.ownerConnections[ownerId]
	for i := range times {
		if times[i].key == key {
			times[i].closed = true
		}
	}
}

func (self *smtpEgressGuard) currentTimeWithLock() time.Time {
	if self.timeNow != nil {
		return self.timeNow()
	}
	return time.Now()
}

// inspectForOwner is the provider-side form of inspect. The authenticated
// source id is part of the key because separate remote clients commonly use
// identical tunnel addresses and ephemeral TCP tuples.
func (self *smtpEgressGuard) inspectForOwner(
	ownerId Id,
	ipPath *IpPath,
	payload []byte,
) smtpEgressVerdict {
	if !smtpNeedsEncryptionInspection(ipPath) {
		return smtpEgressNotApplicable
	}
	key, ok := smtpFlowKeyForOwnerPath(ownerId, ipPath)
	if !ok {
		return smtpEgressReject
	}

	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	if self.flows == nil {
		self.flows = map[smtpFlowKey]*smtpFlowState{}
	}
	if ipPath.Rst {
		self.deleteFlowWithLock(key)
		self.closeOwnerConnectionWithLock(ownerId, key)
		return smtpEgressAllow
	}

	// Retain half-closed flows for retransmissions. The bounded flow table
	// evicts old entries when space is needed. RST still removes immediately.
	now := self.currentTimeWithLock()
	flow := self.flows[key]
	if flow != nil && !flow.finUntil.IsZero() && !now.Before(flow.finUntil) {
		self.closeOwnerConnectionWithLock(ownerId, key)
		self.deleteFlowWithLock(key)
		flow = nil
	}
	if flow != nil && !flow.limitUntil.IsZero() && !now.Before(flow.limitUntil) {
		self.deleteFlowWithLock(key)
		flow = nil
	}
	segmentSequence := ipPath.SequenceNumber
	newOwnerConnection := false
	if ipPath.Syn {
		segmentSequence += 1
		if flow == nil || !flow.synSeen || flow.synSeq != ipPath.SequenceNumber || !flow.finUntil.IsZero() {
			if ownerId != (Id{}) {
				if self.ownerConnections == nil {
					self.ownerConnections = make(map[Id][]smtpConnectionRecord)
				}
				if !self.nextOwnerExpiry.IsZero() && !now.Before(self.nextOwnerExpiry) {
					self.nextOwnerExpiry = time.Time{}
					for owner, times := range self.ownerConnections {
						n := 0
						for n < len(times) && !times[n].at.Add(smtpConnectionWindow).After(now) {
							n++
						}
						if n == len(times) {
							delete(self.ownerConnections, owner)
						} else if n > 0 {
							self.ownerConnections[owner] = times[n:]
						}
						if n < len(times) {
							expiry := times[n].at.Add(smtpConnectionWindow)
							if self.nextOwnerExpiry.IsZero() || expiry.Before(self.nextOwnerExpiry) {
								self.nextOwnerExpiry = expiry
							}
						}
					}
				}
				times, exists := self.ownerConnections[ownerId]
				known := false
				for _, record := range times {
					if !record.closed && record.key == key && record.sequence == ipPath.SequenceNumber {
						known = true
						break
					}
				}
				if !known && (len(times) >= smtpMaxConnectionsPerHour || (!exists && len(self.ownerConnections) >= smtpMaxOwnerCount)) {
					// The refusal marker latches this tuple until the
					// owner's oldest connection leaves the window, or a
					// slot frees in the owner table, so retries do not
					// prolong the wait.
					limitUntil := now.Add(smtpConnectionWindow)
					if exists && len(times) >= smtpMaxConnectionsPerHour {
						limitUntil = times[0].at.Add(smtpConnectionWindow)
					} else if !exists && !self.nextOwnerExpiry.IsZero() {
						limitUntil = self.nextOwnerExpiry
					}
					// A refusal on a new tuple may replace another marker,
					// never a connection. Drop silently if no marker fits.
					if flow == nil && (self.ownerShareFullWithLock(ownerId) || len(self.flows) >= smtpMaxFlowCount) {
						self.deleteExpiredFlowsWithLock(now)
						if (self.ownerShareFullWithLock(ownerId) || len(self.flows) >= smtpMaxFlowCount) &&
							!self.evictRefusalMarkerWithLock(&ownerId) {
							return smtpEgressRejectLatched
						}
					}
					flow = self.newFlowWithLock(key, smtpStandardPort(ipPath.DestinationPort), now)
					flow.synSeen = true
					flow.synSeq = ipPath.SequenceNumber
					flow.rejected = true
					flow.limitUntil = limitUntil
					// Without a retained marker, silently drop this and later
					// packets rather than repeatedly emitting resets at saturation.
					if self.flows[key] != flow {
						return smtpEgressRejectLatched
					}
					if ok, suppressed := smtpLimitLogThrottle.Allow(now); ok {
						glog.Infof("[security][smtp] block reason=smtp connection limit dst_port=%d (%d more since last sample)\n", ipPath.DestinationPort, suppressed)
					}
					return smtpEgressConnectionLimit
				}
				newOwnerConnection = !known
			}
			flow = self.newFlowWithLock(key, smtpStandardPort(ipPath.DestinationPort), now)
			flow.synSeen = true
			flow.synSeq = ipPath.SequenceNumber
			flow.baseSequence = segmentSequence
			flow.baseSet = true
		}
	} else if flow == nil {
		if len(payload) == 0 {
			return smtpEgressAllow
		}
		flow = self.newFlowWithLock(key, smtpStandardPort(ipPath.DestinationPort), now)
	}

	// A provider flow that could not be retained cannot safely carry later
	// packets. Drop it without resets until capacity is available.
	if ownerId != (Id{}) && self.flows[key] != flow {
		return smtpEgressRejectLatched
	}
	if newOwnerConnection {
		self.ownerConnections[ownerId] = append(
			self.ownerConnections[ownerId],
			smtpConnectionRecord{key: key, sequence: ipPath.SequenceNumber, at: now},
		)
		expiry := now.Add(smtpConnectionWindow)
		if self.nextOwnerExpiry.IsZero() || expiry.Before(self.nextOwnerExpiry) {
			self.nextOwnerExpiry = expiry
		}
	}
	self.clock += 1
	flow.lastUsed = self.clock
	flow.lastUsedTime = now
	if ipPath.Fin && flow.finUntil.IsZero() {
		flow.finUntil = now.Add(smtpFinLinger)
		self.closeOwnerConnectionWithLock(ownerId, key)
	}
	if flow.rejected {
		return smtpEgressRejectLatched
	}
	if len(payload) == 0 {
		return smtpEgressAllow
	}
	if !flow.baseSet {
		flow.baseSequence = segmentSequence
		flow.baseSet = true
	}
	if !flow.inspectPayload(segmentSequence, payload) {
		flow.rejected = true
		return smtpEgressReject
	}
	return smtpEgressAllow
}

// newFlowWithLock returns a new flow for key, in place of the one the tuple had.
// The flow is kept in the table only when there is room for it: in the owner's
// share (smtpMaxOwnerFlowCount) and in the table (smtpMaxFlowCount). Room is
// made from expired entries, then from refusal markers before live flows
// when the table is full and the owner has room in its share. Another owner's
// flow is never evicted: that would kill its live session. A flow that is not
// kept guards only the current packet; the callers see that it is not in the
// table.
func (self *smtpEgressGuard) newFlowWithLock(key smtpFlowKey, destinationPort int, now time.Time) *smtpFlowState {
	flow := &smtpFlowState{destinationPort: destinationPort}
	self.deleteFlowWithLock(key)
	if self.ownerShareFullWithLock(key.ownerId) || smtpMaxFlowCount <= len(self.flows) {
		self.deleteExpiredFlowsWithLock(now)
	}
	if self.ownerShareFullWithLock(key.ownerId) && !self.evictFlowWithLock(key.ownerId) {
		return flow
	}
	if smtpMaxFlowCount <= len(self.flows) &&
		!self.evictRefusalMarkerWithLock(nil) &&
		!self.evictFlowWithLock(key.ownerId) {
		return flow
	}
	self.flows[key] = flow
	if key.ownerId != (Id{}) {
		if self.ownerFlowCounts == nil {
			self.ownerFlowCounts = map[Id]int{}
		}
		self.ownerFlowCounts[key.ownerId] += 1
	}
	return flow
}

// ownerShareFullWithLock reports whether a provider owner holds its whole share
// of the flow table. The zero owner, a client's own guard, has the table to
// itself.
func (self *smtpEgressGuard) ownerShareFullWithLock(ownerId Id) bool {
	return ownerId != (Id{}) && smtpMaxOwnerFlowCount <= self.ownerFlowCounts[ownerId]
}

// deleteFlowWithLock is the one place a flow leaves the table, so that the
// owner's count follows it.
func (self *smtpEgressGuard) deleteFlowWithLock(key smtpFlowKey) {
	if _, ok := self.flows[key]; !ok {
		return
	}
	delete(self.flows, key)
	if self.ownerFlowCounts[key.ownerId] <= 1 {
		delete(self.ownerFlowCounts, key.ownerId)
	} else {
		self.ownerFlowCounts[key.ownerId] -= 1
	}
}

// deleteExpiredFlowsWithLock removes the flows whose FIN linger, refusal or idle
// time is over.
func (self *smtpEgressGuard) deleteExpiredFlowsWithLock(now time.Time) {
	for key, flow := range self.flows {
		if (!flow.finUntil.IsZero() && !now.Before(flow.finUntil)) ||
			(!flow.limitUntil.IsZero() && !now.Before(flow.limitUntil)) ||
			(!flow.lastUsedTime.IsZero() && !now.Before(flow.lastUsedTime.Add(smtpFlowIdleTimeout))) {
			self.closeOwnerConnectionWithLock(key.ownerId, key)
			self.deleteFlowWithLock(key)
		}
	}
}

// evictRefusalMarkerWithLock removes one refusal marker, restricted to ownerId
// when supplied. A marker stands for a connection that was never opened, so no
// session depends on it: without it the client's next retry of that tuple is
// refused with one more reset.
func (self *smtpEgressGuard) evictRefusalMarkerWithLock(ownerId *Id) bool {
	for key, flow := range self.flows {
		if ownerId != nil && key.ownerId != *ownerId {
			continue
		}
		if !flow.limitUntil.IsZero() {
			self.deleteFlowWithLock(key)
			return true
		}
	}
	return false
}

// evictFlowWithLock removes one flow to make room for a new one. It prefers
// expendable entries belonging to the INSERTING OWNER: rejected flows
// (secure or not) and still-negotiating flows. It preserves an established,
// non-rejected secure flow unless every entry in the table is one; losing its
// marker would make the next opaque TLS record look like a fresh plaintext
// negotiation, and the provider would reset a valid session. Rejected flows
// are safe to evict (a retry is re-inspected) and negotiating flows re-parse
// their bounded prefix. Both passes are full scans so the choice is
// deterministic.
//
// Scoping the scan to the inserting owner's flows means one client can never
// evict another client's flow.
func (self *smtpEgressGuard) evictFlowWithLock(ownerId Id) bool {
	var oldestKey smtpFlowKey
	var oldestUse uint64
	found := false
	for candidateKey, candidate := range self.flows {
		if candidateKey.ownerId != ownerId {
			continue
		}
		if candidate.secure && !candidate.rejected {
			continue
		}
		if !found || candidate.lastUsed < oldestUse {
			oldestKey = candidateKey
			oldestUse = candidate.lastUsed
			found = true
		}
	}
	if !found {
		for candidateKey, candidate := range self.flows {
			if candidateKey.ownerId != ownerId {
				continue
			}
			if !found || candidate.lastUsed < oldestUse {
				oldestKey = candidateKey
				oldestUse = candidate.lastUsed
				found = true
			}
		}
	}
	if found {
		self.deleteFlowWithLock(oldestKey)
		return true
	}
	return false
}

func (self *smtpFlowState) inspectPayload(sequence uint32, payload []byte) bool {
	if self.secure {
		return self.inspectSecureRetransmission(sequence, payload)
	}

	// TCP serial arithmetic is safe here because the retained prefix is at
	// most 2 KiB, far below the half-sequence-space ambiguity boundary.
	relative := int64(int32(sequence - self.baseSequence))
	if relative < 0 || int64(len(self.stream)) < relative {
		// A gap cannot be forwarded safely: bytes hidden in the gap could turn
		// an apparently harmless suffix into AUTH or plaintext credentials.
		return false
	}

	offset := int(relative)
	overlap := len(self.stream) - offset
	if len(payload) < overlap {
		overlap = len(payload)
	}
	if 0 < overlap && !bytes.Equal(self.stream[offset:offset+overlap], payload[:overlap]) {
		// A retransmission must reproduce the bytes already validated for that
		// sequence range. Conflicting overlap is a fail-closed stream splice.
		return false
	}
	if overlap == len(payload) {
		return true
	}

	newBytes := payload[overlap:]
	limit := smtpTlsClientHelloPrefixBytes
	if self.destinationPort == smtpStartTlsPort {
		limit = smtpMaxNegotiationBytes
	}
	remainingCapacity := limit - len(self.stream)
	retainedBytes := newBytes
	if remainingCapacity < len(retainedBytes) {
		retainedBytes = retainedBytes[:remainingCapacity]
	}
	self.stream = append(self.stream, retainedBytes...)

	var valid bool
	switch self.destinationPort {
	case smtpImplicitTlsPort:
		valid, self.secure = tlsClientHelloStreamPrefix(self.stream)
	case smtpStartTlsPort:
		valid, self.secure = self.inspect587Stream()
	default:
		return false
	}
	if self.secure {
		// Keep only the already-bounded verified prefix. It prevents a
		// conflicting retransmission from replacing the negotiation bytes after
		// the connection has moved into opaque TLS sequence space.
		return valid
	}
	// More unverified bytes than the bounded prefix can represent fail closed.
	return valid && len(retainedBytes) == len(newBytes)
}

func (self *smtpFlowState) inspectSecureRetransmission(sequence uint32, payload []byte) bool {
	// The connection may legitimately advance past half of the TCP sequence
	// space over its lifetime, so the offset is unsigned here: once the flow
	// is secure only overlap with the retained negotiation prefix matters,
	// and any segment outside that prefix is opaque TLS data. The offset
	// stays uint32 so the comparison is correct on 32-bit platforms (a cast
	// to int before the bound check would wrap negative past 2^31 and panic
	// on the slice). The signed arithmetic stays in the negotiation phase,
	// where the bounded prefix makes gap detection fail closed. Deliberate
	// divergence from upstream, whose signed check falsely rejects (and
	// latches) a secure flow after 2^31 bytes of sequence space. One
	// residual edge remains: a flow that advances past a full 2^32 bytes
	// wraps the offset back into the prefix range and is compared against
	// the retained bytes, which can reject at exactly the wrap. That is far
	// beyond realistic SMTP session sizes and is inherent to not tracking
	// total progress after TLS starts.
	offset := uint32(sequence - self.baseSequence)
	if uint32(len(self.stream)) <= offset {
		return true
	}
	start := int(offset) // offset < len(stream) <= 2048, safe on 32-bit
	overlap := len(self.stream) - start
	if len(payload) < overlap {
		overlap = len(payload)
	}
	return bytes.Equal(self.stream[start:start+overlap], payload[:overlap])
}

// tlsClientHelloStreamPrefix validates the TLS record header and handshake
// header as bytes arrive. A complete prefix is nine bytes: TLS Handshake,
// legacy record version, a sane non-empty record, ClientHello, and a sane
// ClientHello body length. The ClientHello body may span TLS records. The
// matcher is a heuristic: it enforces TLS discipline against accidental
// plaintext and naive misconfiguration, not against a determined client that
// can craft a plausible 9-byte prefix followed by arbitrary bytes.
func tlsClientHelloStreamPrefix(stream []byte) (valid bool, complete bool) {
	if smtpTlsClientHelloPrefixBytes < len(stream) {
		stream = stream[:smtpTlsClientHelloPrefixBytes]
	}
	for index, value := range stream {
		switch index {
		case 0:
			if value != 0x16 { // Handshake record.
				return false, false
			}
		case 1:
			if value != 0x03 {
				return false, false
			}
		case 2:
			if value < 0x01 || 0x04 < value {
				return false, false
			}
		case 5:
			if value != 0x01 { // ClientHello handshake message.
				return false, false
			}
		}
	}
	if 5 <= len(stream) {
		recordBytes := int(binary.BigEndian.Uint16(stream[3:5]))
		if recordBytes < 4 || 1<<14 < recordBytes {
			return false, false
		}
	}
	if len(stream) < smtpTlsClientHelloPrefixBytes {
		return true, false
	}
	handshakeBytes := int(stream[6])<<16 | int(stream[7])<<8 | int(stream[8])
	// 41 bytes is the minimum ClientHello body (legacy version, random,
	// empty session id, one cipher suite, and one compression method).
	if handshakeBytes < 41 || 1<<20 < handshakeBytes {
		return false, false
	}
	return true, true
}

func (self *smtpFlowState) inspect587Stream() (valid bool, secure bool) {
	for {
		if self.phase587 == smtp587ExpectClientHello {
			return tlsClientHelloStreamPrefix(self.stream[self.parseOffset:])
		}
		if self.parseOffset == len(self.stream) {
			return true, false
		}

		remaining := self.stream[self.parseOffset:]
		lineEnd := bytes.Index(remaining, []byte("\r\n"))
		if lineEnd < 0 {
			return validPartialSmtpNegotiationLine(remaining), false
		}
		if smtpMaxCommandLineBytes < lineEnd ||
			bytes.IndexByte(remaining[:lineEnd], '\r') >= 0 ||
			bytes.IndexByte(remaining[:lineEnd], '\n') >= 0 {
			return false, false
		}

		command, ok := completeSmtpNegotiationCommand(remaining[:lineEnd])
		if !ok {
			return false, false
		}
		self.parseOffset += lineEnd + 2
		if command == smtpCommandStartTls {
			self.phase587 = smtp587ExpectClientHello
		}
	}
}

type smtpCommand uint8

const (
	smtpCommandEhlo smtpCommand = iota
	smtpCommandHelo
	smtpCommandQuit
	smtpCommandStartTls
)

var smtpNegotiationCommands = [...]struct {
	name    string
	command smtpCommand
}{
	// Keep the pre-TLS vocabulary deliberately smaller than SMTP itself:
	// identify the client, request TLS, or leave. Transaction commands and
	// extensible commands such as NOOP are unnecessary before encryption and
	// could otherwise carry arbitrary caller-supplied text.
	{name: "EHLO", command: smtpCommandEhlo},
	{name: "HELO", command: smtpCommandHelo},
	{name: "QUIT", command: smtpCommandQuit},
	{name: "STARTTLS", command: smtpCommandStartTls},
}

func validPartialSmtpNegotiationLine(line []byte) bool {
	if smtpMaxCommandLineBytes+1 < len(line) {
		return false
	}
	if 0 < len(line) && line[len(line)-1] == '\r' {
		line = line[:len(line)-1]
	}
	if smtpMaxCommandLineBytes < len(line) {
		return false
	}
	if bytes.IndexByte(line, '\r') >= 0 || bytes.IndexByte(line, '\n') >= 0 ||
		!validSmtpAscii(line) {
		return false
	}

	token, argument, separated := splitSmtpCommand(line)
	if !separated {
		for _, candidate := range smtpNegotiationCommands {
			if asciiCasePrefix(candidate.name, token) {
				return true
			}
		}
		return false
	}

	command, ok := smtpNegotiationCommand(token)
	if !ok {
		return false
	}
	switch command {
	case smtpCommandEhlo, smtpCommandHelo:
		return true
	case smtpCommandQuit, smtpCommandStartTls:
		return len(bytes.Trim(argument, " \t")) == 0
	default:
		return false
	}
}

func completeSmtpNegotiationCommand(line []byte) (smtpCommand, bool) {
	if len(line) == 0 || !validSmtpAscii(line) {
		return 0, false
	}
	token, argument, _ := splitSmtpCommand(line)
	command, ok := smtpNegotiationCommand(token)
	if !ok {
		return 0, false
	}
	switch command {
	case smtpCommandEhlo, smtpCommandHelo:
		// Constrain the argument to a real EHLO/HELO shape: a domain or an
		// [addr-literal], e.g. "mail.example.com" or "[1.2.3.4]". Unbounded
		// arbitrary printable text (up to 510 bytes) would make 587 a
		// newly-reachable arbitrary-ASCII relay channel.
		if !validSmtpHeloArgument(argument) {
			return 0, false
		}
	case smtpCommandQuit, smtpCommandStartTls:
		if len(bytes.Trim(argument, " \t")) != 0 {
			return 0, false
		}
	}
	return command, true
}

// validSmtpHeloArgument accepts a domain (letters, digits, dots, hyphens) or
// an [addr-literal] (IPv4 / bracketed IPv6). Rejects spaces, control
// characters, and anything that is not a plausible hostname.
func validSmtpHeloArgument(argument []byte) bool {
	argument = bytes.Trim(argument, " \t")
	if len(argument) == 0 {
		return false
	}
	if argument[0] == '[' {
		// [addr-literal]: non-empty, no spaces, ends with ].
		if len(argument) < 3 || argument[len(argument)-1] != ']' {
			return false
		}
		inner := argument[1 : len(argument)-1]
		return len(inner) > 0 && validSmtpHostname(inner, true)
	}
	return validSmtpHostname(argument, false)
}

// validSmtpHostname checks hostname chars: alnum, dot, hyphen (and colon for
// IPv6 literals). No spaces or control bytes.
func validSmtpHostname(s []byte, allowColon bool) bool {
	for _, b := range s {
		if 'a' <= b && b <= 'z' || 'A' <= b && b <= 'Z' || '0' <= b && b <= '9' || b == '.' || b == '-' {
			continue
		}
		if allowColon && b == ':' {
			continue
		}
		return false
	}
	return true
}

func splitSmtpCommand(line []byte) (token []byte, argument []byte, separated bool) {
	for index, value := range line {
		if value == ' ' || value == '\t' {
			return line[:index], line[index+1:], true
		}
	}
	return line, nil, false
}

func smtpNegotiationCommand(token []byte) (smtpCommand, bool) {
	for _, candidate := range smtpNegotiationCommands {
		if asciiCaseEqual(candidate.name, token) {
			return candidate.command, true
		}
	}
	return 0, false
}

func asciiCasePrefix(candidate string, prefix []byte) bool {
	if len(candidate) < len(prefix) {
		return false
	}
	return asciiCaseEqual(candidate[:len(prefix)], prefix)
}

func asciiCaseEqual(candidate string, value []byte) bool {
	if len(candidate) != len(value) {
		return false
	}
	for index, b := range value {
		if 'a' <= b && b <= 'z' {
			b -= 'a' - 'A'
		}
		if candidate[index] != b {
			return false
		}
	}
	return true
}

func validSmtpAscii(value []byte) bool {
	for _, b := range value {
		if b == '\t' {
			continue
		}
		if b < 0x20 || 0x7e < b {
			return false
		}
	}
	return true
}

// tcpRstForPolicyReject returns an RFC 793 reset addressed to the source of a
// rejected TCP packet. It shares the LocalUserNat orphan-reset builder so ACK
// and sequence behavior, IP checksums, and TCP checksums stay identical.
func tcpRstForPolicyReject(packet []byte) []byte {
	if len(packet) == 0 {
		return nil
	}
	ipVersion := int(packet[0] >> 4)
	var ipProtocol ipProtocolNumber
	var sourceIp net.IP
	var destinationIp net.IP
	var transport []byte
	var ok bool
	switch ipVersion {
	case 4:
		ipProtocol, sourceIp, destinationIp, transport, ok = parseIpv4(packet)
	case 6:
		ipProtocol, sourceIp, destinationIp, transport, ok = parseIpv6(packet)
	default:
		return nil
	}
	if !ok || ipProtocol != ipProtocolNumberTcp {
		return nil
	}
	var tcp parsedTcp
	if !parseTcpPacket(sourceIp, destinationIp, transport, &tcp) || tcp.rst {
		return nil
	}
	return tcpRstForOrphan(ipVersion, &tcp)
}

// deliverTcpPolicyReset builds an RFC 793 reset for a rejected TCP packet and
// hands it to the receive callback. The reset buffer is owned by this
// function and is valid only for the duration of the callback; the callback
// must not retain it. A callback that needs the reset beyond the call (for
// example to frame it for the tunnel) must take a read-only share, which the
// message pool refcount protects until the frame releases it. The reset bytes
// are reverse-addressed (destination back to source) while the passed ipPath
// is the original forward path; consumers must not key routing off the path
// alone. This matches the existing rstFlow delivery pattern.
func deliverTcpPolicyReset(
	receive ReceivePacketFunction,
	source TransferPath,
	provideMode protocol.ProvideMode,
	ipPath *IpPath,
	packet []byte,
) {
	reset := tcpRstForPolicyReject(packet)
	if reset == nil {
		return
	}
	defer MessagePoolReturn(reset)
	if receive != nil {
		HandleError(func() {
			receive(source, provideMode, ipPath, reset)
		})
	}
}

// tcpRstForOrphan returns an RFC 793 reset addressed to the source of the
// parsed TCP packet. Ported from upstream with the raw protocol number
// constant adapted to the fork's ipProtocolNumberTcp spelling.
func tcpRstForOrphan(ipVersion int, tcp *parsedTcp) []byte {
	var ipHeaderByteCount int
	switch ipVersion {
	case 4:
		ipHeaderByteCount = Ipv4HeaderSizeWithoutExtensions
	case 6:
		ipHeaderByteCount = Ipv6HeaderSize
	default:
		return nil
	}

	packet := MessagePoolGet(ipHeaderByteCount + TcpHeaderSizeWithoutExtensions)
	switch ipVersion {
	case 4:
		writeIpv4Header(packet, ipProtocolNumberTcp, tcp.destinationIp, tcp.sourceIp)
	case 6:
		writeIpv6Header(packet, ipProtocolNumberTcp, tcp.destinationIp, tcp.sourceIp)
	}

	t := packet[ipHeaderByteCount:]
	binary.BigEndian.PutUint16(t[0:2], uint16(tcp.destinationPort))
	binary.BigEndian.PutUint16(t[2:4], uint16(tcp.sourcePort))
	var seq uint32
	var ackNumber uint32
	flags := byte(tcpFlagRst)
	if tcp.ack {
		seq = tcp.ackNumber
	} else {
		ackNumber = tcp.seq + uint32(len(tcp.payload))
		if tcp.syn {
			ackNumber += 1
		}
		if tcp.fin {
			ackNumber += 1
		}
		flags |= tcpFlagAck
	}
	binary.BigEndian.PutUint32(t[4:8], seq)
	binary.BigEndian.PutUint32(t[8:12], ackNumber)
	// data offset, no options
	t[12] = byte(TcpHeaderSizeWithoutExtensions/4) << 4
	t[13] = flags
	// window
	t[14] = 0
	t[15] = 0
	// checksum, set below
	t[16] = 0
	t[17] = 0
	// urgent
	t[18] = 0
	t[19] = 0
	binary.BigEndian.PutUint16(t[16:18], transportChecksum(ipProtocolNumberTcp, tcp.destinationIp, tcp.sourceIp, t))
	return packet
}
