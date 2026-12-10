package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/urnetwork/connect"
)

// Client udp egress for a proxied identity.
//
// The local user nat dials each client udp flow through the identity's
// connect settings. For a proxied identity those carry ProxySettings, and the
// engine's proxy dialer is golang.org/x/net/proxy's SOCKS5 client, which only
// implements CONNECT: every udp dial failed with "network not implemented"
// before the proxy was contacted, so a proxied identity dropped all tunneled
// udp (dns, stun, quic, games) while tcp worked.
//
// installProxiedUdpEgress gives the nat's udp settings a dialer that carries a
// flow through the proxy's udp relay instead (socks5_udp.go): one udp
// association per flow, returned as a net.Conn bound to the flow's destination.
// Tcp is not touched; the nat's tcp settings are a separate copy and keep the
// CONNECT path.
//
// Rules:
//   - the relay is gated on the per-proxy udp check (proxy_udp_check.go), the
//     same answer the h3 factory uses. ok and unknown are allowed (the relay is
//     the proxy either way, and unknown is checked again sooner); no-relay and
//     exit-mismatch are refused at once. The slot runs the check in the
//     background (proxy_slot_udp.go): a flow never waits for the proxy, and
//     until the first answer the slot is optimistic, carrying flows up to a
//     small cap with a short setup bound. A proxy that fails its check opens its
//     circuit and is checked again after 10 s, doubling to 30 minutes
//   - a refused or failed flow is an error, never a socket on the host. A host
//     socket would put the identity's udp at the box's own address instead of
//     the proxy's exit. A dial error makes the nat answer the client with an
//     unreachable, so apps move on quickly
//   - an ipv6 destination is relayed only through a proxy whose udp check
//     measured the relay over ipv6 (proxyUDPCheckStore.ipv6UDPAllowed), and it
//     is refused at once through every other proxy, because a v6 datagram sent
//     through a relay without an ipv6 exit would vanish instead of failing fast
//   - the association lives exactly as long as the flow: closing the conn
//     closes the relay socket and the association's control connection, and it
//     is set up on the flow's first datagram, not when the flow is dialed. Each
//     flow holds a tcp connection on the proxy, so proxied identities close
//     idle udp flows sooner than the nat default (proxiedUdpFlowIdleTimeout).
//     An association that fails to set up or drops makes the whole slot tcp
//     only (proxy_slot_udp.go)
//   - bytes are counted by the nat the same way as a direct socket (trackDirect
//     wraps the returned conn with the identity's bandwidth counters)
//
// The returned conn is opaque (not a syscall.Conn). Two consequences, both
// intended: egress ttl realism counts these flows as socket-unavailable (a ttl
// on the hop to the proxy would mean nothing), and the nat's shared socket
// lifecycle cannot register them. That lifecycle is off for every identity
// today; enabling it for proxied identities would dial each flow twice.

const (
	// the connect and handshake bound of one association, as the tcp path
	// bounds its proxy dials. The flow's first datagram starts it
	proxiedUdpRelayDialTimeout = 15 * time.Second
	// read and idle timeout of a proxied identity's udp flows. The nat ends a
	// flow when either direction is silent this long (read timeout for
	// replies, idle timeout for sends), so this is long enough for one-way
	// keepalives and still frees one-shot flows like dns well before the
	// 300s default
	proxiedUdpFlowIdleTimeout = 120 * time.Second
)

var (
	errProxiedUdpNoRelay       = errors.New("proxy udp check: no udp relay")
	errProxiedUdpExitMismatch  = errors.New("proxy udp check: udp exits from another address than tcp")
	errProxiedUdpBadNetwork    = errors.New("proxy udp: unsupported network")
	errProxiedUdpBadAddress    = errors.New("proxy udp: destination is not an ip address")
	errProxiedUdpIpv6Refused   = errors.New("proxy udp: ipv6 destinations are not relayed")
	errProxiedUdpFamilyRefused = errors.New("proxy udp: destination family does not match the requested network")
)

// applyIdentityNatConnectSettings gives an identity's local user nat the
// identity's connect settings, so client tcp and udp egress the way the
// identity does. For a proxied identity tcp keeps the proxy's CONNECT path and
// udp goes through the proxy's udp relay. slotUdp is the slot's udp manager
// (proxy_slot_udp.go); nil is a direct identity, whose settings are untouched.
func applyIdentityNatConnectSettings(localUserNatSettings *connect.LocalUserNatSettings, connectSettings connect.ConnectSettings, slotUdp *proxySlotUdp) {
	localUserNatSettings.TcpBufferSettings.ConnectSettings = connectSettings
	localUserNatSettings.UdpBufferSettings.ConnectSettings = connectSettings
	if slotUdp == nil {
		return
	}
	installProxiedUdpEgress(&localUserNatSettings.UdpBufferSettings.ConnectSettings, slotUdp)
	udpBufferSettings := localUserNatSettings.UdpBufferSettings
	udpBufferSettings.ReadTimeout = min(udpBufferSettings.ReadTimeout, proxiedUdpFlowIdleTimeout)
	udpBufferSettings.IdleTimeout = min(udpBufferSettings.IdleTimeout, proxiedUdpFlowIdleTimeout)
}

// installProxiedUdpEgress points the udp dials of connectSettings at the slot's
// udp manager. Non-udp dials keep the dialer connectSettings had. A nil slotUdp
// (the direct identity) leaves the settings untouched.
func installProxiedUdpEgress(connectSettings *connect.ConnectSettings, slotUdp *proxySlotUdp) {
	if slotUdp == nil {
		return
	}
	// the dialer a non-udp dial would have used, resolved now so the closure
	// does not read the settings it is installed on
	var otherDialContext connect.DialContextFunction
	if previous := connectSettings.DialContextSettings; previous != nil && previous.DialContext != nil {
		otherDialContext = previous.DialContext
	} else {
		base := *connectSettings
		base.DialContextSettings = nil
		otherDialContext = func(ctx context.Context, network string, addr string) (net.Conn, error) {
			if base.ProxySettings == nil {
				return base.NetDialer().DialContext(ctx, network, addr)
			}
			return base.ProxySettings.NewDialContext(ctx, base.NetDialer())(ctx, network, addr)
		}
	}
	connectSettings.DialContextSettings = &connect.DialContextSettings{
		DialContext: func(ctx context.Context, network string, addr string) (net.Conn, error) {
			switch network {
			case "udp", "udp4", "udp6":
				return slotUdp.dialUdp(ctx, network, addr)
			default:
				return otherDialContext(ctx, network, addr)
			}
		},
	}
}

// proxiedUdpRelayDialError names a failed association without echoing the
// address the dialer was given. The underlying net error carries that address
// verbatim (userinfo and token path included) and this message reaches operator
// logs.
func proxiedUdpRelayDialError(proxySettings *connect.ProxySettings, err error) error {
	if ctxErr := proxySettingsContextErr(err); ctxErr != nil {
		return ctxErr
	}
	sanitized := fmt.Errorf("proxy udp through %s: relay dial failed: %s", udpProxyIdentity(proxySettings), dialFailureClass(err))
	if socks5UdpRefusalHolds(err) {
		// the sanitized text has dropped the reply, so the class travels
		// beside it for the retry ladder
		return &proxiedUdpRelayRefusal{error: sanitized}
	}
	return sanitized
}

// proxiedUdpRelayRefusal is a sanitized relay dial error whose raw cause was a
// refusal that asking again does not change, so the slot retries on the long
// ladder.
type proxiedUdpRelayRefusal struct {
	error
}

func (self *proxiedUdpRelayRefusal) Unwrap() error { return self.error }

// proxySettingsContextErr is the context error an association's dial ended
// with, if any, so a canceled flow joins its own cancellation.
func proxySettingsContextErr(err error) error {
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	return nil
}

// proxiedUdpDestination parses a flow's destination. The nat always dials an
// ip literal; a name would need a resolution that does not go through the
// proxy, so it is refused. An ipv6 literal is parsed too, and dialProxiedUdp
// decides whether the proxy may relay it (see the file header).
func proxiedUdpDestination(network string, addr string) (*net.UDPAddr, error) {
	host, portText, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return nil, errProxiedUdpBadAddress
	}
	port, err := net.LookupPort("udp", portText)
	if err != nil {
		return nil, err
	}
	ip4 := ip.To4()
	switch network {
	case "udp":
	case "udp4":
		if ip4 == nil {
			return nil, errProxiedUdpFamilyRefused
		}
	case "udp6":
		if ip4 != nil {
			return nil, errProxiedUdpFamilyRefused
		}
	default:
		return nil, errProxiedUdpBadNetwork
	}
	if ip4 == nil {
		// an ipv6 destination: whether the identity may relay it is decided by
		// dialProxiedUdp from the measured ipv6 result of the proxy
		return &net.UDPAddr{IP: ip.To16(), Port: port}, nil
	}
	return &net.UDPAddr{IP: ip4, Port: port}, nil
}

// proxiedUdpConn is a socks5 udp association bound to one destination. Writes
// become relay datagrams to the destination, and reads only return datagrams
// the relay says came from it. Safe for one reader and one writer at a time,
// as the nat uses it.
type proxiedUdpConn struct {
	relayed     net.PacketConn
	destination *net.UDPAddr
	onReply     func()
	replyOnce   sync.Once
}

// Read returns the next datagram from the destination. The loop skips
// datagrams from anywhere else and ends with the read deadline or the
// association, like socks5PacketConn.ReadFrom.
func (self *proxiedUdpConn) Read(b []byte) (int, error) {
	for {
		n, from, err := self.relayed.ReadFrom(b)
		if err != nil {
			return 0, err
		}
		source, ok := from.(*net.UDPAddr)
		if !ok || source.Port != self.destination.Port || !source.IP.Equal(self.destination.IP) {
			// another destination's datagram on this association, which a
			// connected udp socket would not deliver either
			continue
		}
		if self.onReply != nil {
			self.replyOnce.Do(self.onReply)
		}
		return n, nil
	}
}

// Write sends one datagram to the destination through the relay.
func (self *proxiedUdpConn) Write(b []byte) (int, error) {
	return self.relayed.WriteTo(b, self.destination)
}

// Close closes the relay socket and the association's control connection.
func (self *proxiedUdpConn) Close() error {
	return self.relayed.Close()
}

func (self *proxiedUdpConn) LocalAddr() net.Addr           { return self.relayed.LocalAddr() }
func (self *proxiedUdpConn) RemoteAddr() net.Addr          { return self.destination }
func (self *proxiedUdpConn) SetDeadline(t time.Time) error { return self.relayed.SetDeadline(t) }
func (self *proxiedUdpConn) SetReadDeadline(t time.Time) error {
	return self.relayed.SetReadDeadline(t)
}
func (self *proxiedUdpConn) SetWriteDeadline(t time.Time) error {
	return self.relayed.SetWriteDeadline(t)
}

// proxiedUdpRefusalReason is why a proxied identity refused a client udp flow.
type proxiedUdpRefusalReason int

const (
	proxiedUdpRefusalNoRelay proxiedUdpRefusalReason = iota
	proxiedUdpRefusalExitMismatch
	proxiedUdpRefusalAssociation
	proxiedUdpRefusalIpv6
)

func (self proxiedUdpRefusalReason) String() string {
	switch self {
	case proxiedUdpRefusalNoRelay:
		return "no-relay"
	case proxiedUdpRefusalExitMismatch:
		return "exit-mismatch"
	case proxiedUdpRefusalIpv6:
		return "ipv6 destination"
	default:
		return "association failed"
	}
}

const (
	// one line per identity and reason per interval, so a client that retries
	// a refused flow does not flood the log
	proxiedUdpRefusalLogInterval = 10 * time.Minute
	// the stats forget every identity once they hold this many, so they stay
	// bounded on a host with churning proxy lists
	proxiedUdpRefusalMaxKeys = 4096
)

// proxiedUdpRefusalKey is one identity and reason.
type proxiedUdpRefusalKey struct {
	proxyKey string
	reason   proxiedUdpRefusalReason
}

// proxiedUdpRefusal is the refusals of one identity and reason since its last
// log line.
type proxiedUdpRefusal struct {
	lastLogTime  time.Time
	refusedCount uint64
	totalCount   uint64
}

// proxiedUdpRefusalStats counts the client udp flows each proxied identity
// refused, by reason, and logs them throttled per identity and reason. Safe
// for concurrent use.
type proxiedUdpRefusalStats struct {
	stateLock   sync.Mutex
	keyRefusals map[proxiedUdpRefusalKey]*proxiedUdpRefusal
}

var proxiedUdpRefusals = &proxiedUdpRefusalStats{
	keyRefusals: map[proxiedUdpRefusalKey]*proxiedUdpRefusal{},
}

// note counts one refused flow and logs it when the identity's interval for
// the reason has passed, with the count since its previous line.
func (self *proxiedUdpRefusalStats) note(proxySettings *connect.ProxySettings, reason proxiedUdpRefusalReason) {
	key := proxiedUdpRefusalKey{proxyKey: proxySettings.Key(), reason: reason}
	now := time.Now()
	logCount := func() uint64 {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		refusal := self.keyRefusals[key]
		if refusal == nil {
			if proxiedUdpRefusalMaxKeys <= len(self.keyRefusals) {
				clear(self.keyRefusals)
			}
			refusal = &proxiedUdpRefusal{}
			self.keyRefusals[key] = refusal
		}
		refusal.refusedCount += 1
		refusal.totalCount += 1
		if !refusal.lastLogTime.IsZero() && now.Sub(refusal.lastLogTime) < proxiedUdpRefusalLogInterval {
			return 0
		}
		refusal.lastLogTime = now
		count := refusal.refusedCount
		refusal.refusedCount = 0
		return count
	}()
	if 0 < logCount {
		tlog("[proxy][udp] %s client udp refused: %s (%d since the last line for this proxy)\n", udpProxyIdentity(proxySettings), reason, logCount)
	}
}

// count is how many flows of an identity were refused for reason.
func (self *proxiedUdpRefusalStats) count(proxySettings *connect.ProxySettings, reason proxiedUdpRefusalReason) uint64 {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if refusal := self.keyRefusals[proxiedUdpRefusalKey{proxyKey: proxySettings.Key(), reason: reason}]; refusal != nil {
		return refusal.totalCount
	}
	return 0
}
