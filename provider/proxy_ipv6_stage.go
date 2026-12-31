package main

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/urnetwork/connect"
)

// proxyIPv4ControlTargets are the IPv4 endpoints for the fresh control dial
// that decides whether an IPv6 timeout counts as no.
var proxyIPv4ControlTargets = []string{"1.1.1.1", "8.8.8.8"}

// proxyIPv6StunServers are the STUN services for stage 3, resolved as IPv6.
var proxyIPv6StunServers = []string{"stun.l.google.com:19302", "stun.cloudflare.com:3478"}

// proxyIPv6ConfirmDelay is the pause between two negative Stage 1 passes so a
// transient reset, hangup or general failure under load cannot become a hard no.
var proxyIPv6ConfirmDelay = 250 * time.Millisecond

// proxyIPv6ConfirmWait sleeps for the confirmation pause. A variable so tests
// can observe the delay or skip the wait without sleeping.
var proxyIPv6ConfirmWait = func(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// proxyIPv6Dials groups the functions of the three stages so a test can
// replace them and keep the probe deterministic.
type proxyIPv6Dials struct {
	connect func(context.Context, *connect.ProxySettings, string) (byte, error)
	control func(context.Context, *connect.ProxySettings, string) (byte, error)
	tcpExit func(context.Context, *connect.ProxySettings) (string, error)
	udpExit func(context.Context, *connect.ProxySettings) (string, error)
}

func defaultProxyIPv6Dials() proxyIPv6Dials {
	return proxyIPv6Dials{
		connect: probeProxyIPv6Connect,
		control: probeProxyIPv4Connect,
		tcpExit: proxyIPv6TCPExit,
		udpExit: proxyIPv6STUNExit,
	}
}

// probeProxyIPv4Connect opens a standalone SOCKS connection through the proxy
// to an IPv4 target. It is the same shape as the stage 1 probe, so a success
// proves the proxy forwards traffic in this run.
func probeProxyIPv4Connect(ctx context.Context, settings *connect.ProxySettings, target string) (byte, error) {
	ip := net.ParseIP(target)
	if ip == nil || ip.To4() == nil {
		return 0, errors.New("invalid IPv4 target")
	}
	network := settings.Network
	if network == "" {
		network = "tcp"
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, network, settings.Address)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	deadline := time.Now().Add(udpCheckReplyTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return 0, err
	}
	user, password := "", ""
	if settings.Auth != nil {
		user, password = settings.Auth.User, settings.Auth.Password
	}
	if err := proxyIPv6Greet(conn, user, password); err != nil {
		return 0, err
	}
	request := []byte{5, 1, 0, 1}
	request = append(request, ip.To4()...)
	request = binary.BigEndian.AppendUint16(request, 443)
	if _, err := conn.Write(request); err != nil {
		return 0, err
	}
	return readSocks5ConnectCode(conn)
}

// readSocks5ConnectCode reads a SOCKS5 CONNECT reply and returns its reply
// code. A malformed reply is an error.
func readSocks5ConnectCode(conn net.Conn) (byte, error) {
	var head [4]byte
	if _, err := io.ReadFull(conn, head[:]); err != nil {
		return 0, err
	}
	if head[0] != 5 {
		return 0, errors.New("invalid SOCKS reply version")
	}
	if head[2] != 0 {
		return 0, errors.New("invalid SOCKS reply reserved byte")
	}
	var addressBytes int
	switch head[3] {
	case 1:
		addressBytes = 4
	case 4:
		addressBytes = 16
	case 3:
		var length [1]byte
		if _, err := io.ReadFull(conn, length[:]); err != nil {
			return 0, err
		}
		addressBytes = int(length[0])
	default:
		return 0, errors.New("invalid SOCKS address type")
	}
	if _, err := io.CopyN(io.Discard, conn, int64(addressBytes+2)); err != nil {
		return 0, err
	}
	return head[1], nil
}

// proxyIPv4ControlAlive runs the fresh control of the same run: one SOCKS
// connection through the proxy to an IPv4 target. A reply that proves the proxy
// forwarded to the target means it forwards traffic, so a timeout on IPv6 is a
// real IPv6 result.
func proxyIPv4ControlAlive(ctx context.Context, settings *connect.ProxySettings, targets []string, dial func(context.Context, *connect.ProxySettings, string) (byte, error)) bool {
	for _, target := range targets {
		if ctx.Err() != nil {
			return false
		}
		// only a reply that proves the proxy forwarded to the target counts: a
		// success, or a connection refused by the target itself. A ruleset
		// refusal or a network failure says the proxy did not forward
		if code, err := dial(ctx, settings, target); err == nil && (code == 0 || code == 5) {
			return true
		}
	}
	return false
}

const (
	proxyIPv6AAAACacheTTL        = 10 * time.Minute
	proxyIPv6AAAACacheMaxEntries = 64
)

type proxyIPv6AAAACacheEntry struct {
	ips     []net.IP
	expires time.Time
}

type proxyIPv6AAAACache struct {
	mu      sync.Mutex
	entries map[string]proxyIPv6AAAACacheEntry
	ttl     time.Duration
	now     func() time.Time
	lookup  func(context.Context, string) ([]net.IPAddr, error)
}

func newProxyIPv6AAAACache(ttl time.Duration, now func() time.Time, lookup func(context.Context, string) ([]net.IPAddr, error)) *proxyIPv6AAAACache {
	if ttl <= 0 {
		ttl = proxyIPv6AAAACacheTTL
	}
	if now == nil {
		now = time.Now
	}
	if lookup == nil {
		lookup = func(ctx context.Context, host string) ([]net.IPAddr, error) {
			resolved, err := connect.LookupPlatformNetIP(ctx, "ip", host)
			addrs := make([]net.IPAddr, 0, len(resolved))
			for _, addr := range resolved {
				addrs = append(addrs, net.IPAddr{IP: net.IP(addr.AsSlice()), Zone: addr.Zone()})
			}
			return addrs, err
		}
	}
	return &proxyIPv6AAAACache{
		entries: make(map[string]proxyIPv6AAAACacheEntry),
		ttl:     ttl,
		now:     now,
		lookup:  lookup,
	}
}

func (c *proxyIPv6AAAACache) resolve(ctx context.Context, host string) ([]net.IP, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip.To4() != nil {
			return nil, errors.New("host has no IPv6 address")
		}
		return []net.IP{ip}, nil
	}
	now := c.now()
	c.mu.Lock()
	if entry, ok := c.entries[host]; ok && now.Before(entry.expires) {
		out := append([]net.IP(nil), entry.ips...)
		c.mu.Unlock()
		return out, nil
	}
	c.mu.Unlock()

	addrs, err := c.lookup(ctx, host)
	if err != nil {
		return nil, err
	}
	var ips []net.IP
	for _, addr := range addrs {
		if addr.IP != nil && addr.IP.To4() == nil && addr.IP.To16() != nil {
			ips = append(ips, addr.IP)
		}
	}
	if len(ips) == 0 {
		return nil, errors.New("host has no IPv6 address")
	}
	c.mu.Lock()
	if len(c.entries) >= proxyIPv6AAAACacheMaxEntries {
		for k, v := range c.entries {
			if !now.Before(v.expires) {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= proxyIPv6AAAACacheMaxEntries {
			c.entries = make(map[string]proxyIPv6AAAACacheEntry)
		}
	}
	c.entries[host] = proxyIPv6AAAACacheEntry{
		ips:     append([]net.IP(nil), ips...),
		expires: now.Add(c.ttl),
	}
	c.mu.Unlock()
	return ips, nil
}

var defaultProxyIPv6AAAACache = newProxyIPv6AAAACache(proxyIPv6AAAACacheTTL, time.Now, nil)

func proxyIPv6ExitHosts() []string {
	hosts := make([]string, 0, 1+len(proxyIPv6ExitFallbackHosts))
	if proxyIPv6ExitHost != "" {
		hosts = append(hosts, proxyIPv6ExitHost)
	}
	for _, h := range proxyIPv6ExitFallbackHosts {
		if h != "" && h != proxyIPv6ExitHost {
			hosts = append(hosts, h)
		}
	}
	return hosts
}

// proxyIPv6TCPExit learns the IPv6 TCP exit address of the proxy (stage 2) by
// asking the configured IPv6 address services through the proxy.
func proxyIPv6TCPExit(ctx context.Context, settings *connect.ProxySettings) (string, error) {
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, address)
	}
	return proxyIPv6TCPExitWith(ctx, settings, proxyIPv6ExitHosts(), defaultProxyIPv6AAAACache.resolve, dial)
}

// proxyIPv6TCPExitAttemptLimit bounds one Stage 2 address attempt, including
// the host lookup on its first attempt and its proxy dial, so a slow service
// cannot spend the whole 15 second stage budget before the fallback host is
// tried. Three udpCheckReplyTimeout windows cover greeting, CONNECT reply, and
// HTTP exchange.
const proxyIPv6TCPExitAttemptLimit = 6 * time.Second

func proxyIPv6TCPExitWith(
	ctx context.Context,
	settings *connect.ProxySettings,
	hosts []string,
	resolve func(context.Context, string) ([]net.IP, error),
	dial func(context.Context, string, string) (net.Conn, error),
) (string, error) {
	network := settings.Network
	if network == "" {
		network = "tcp"
	}
	type hostAddresses struct {
		host     string
		ips      []net.IP
		resolved bool
	}
	entries := make([]hostAddresses, len(hosts))
	for i, host := range hosts {
		entries[i] = hostAddresses{host: host}
	}
	var lastErr error
	// Resolve each host only when its first address attempt is needed, so a
	// slow fallback lookup cannot run before a cached primary address is tried.
	// Try one address per host per round so a slow service cannot use the whole
	// stage budget before the fallback host gets a turn. Each address attempt
	// has its own bounded context that covers the host lookup on its first
	// attempt and the proxy dial.
	for index := 0; ; index++ {
		attempted := false
		for i := range entries {
			entry := &entries[i]
			if !entry.resolved && index > 0 {
				continue
			}
			if entry.resolved && index >= len(entry.ips) {
				continue
			}
			if err := ctx.Err(); err != nil {
				return "", err
			}
			attemptCtx, cancel := context.WithTimeout(ctx, proxyIPv6TCPExitAttemptLimit)
			if !entry.resolved {
				entry.resolved = true
				ips, err := resolve(attemptCtx, entry.host)
				if err != nil {
					cancel()
					if ctx.Err() != nil {
						return "", ctx.Err()
					}
					lastErr = err
					continue
				}
				var ipv6 []net.IP
				for _, ip := range ips {
					if ip != nil && ip.To4() == nil && ip.To16() != nil {
						ipv6 = append(ipv6, ip)
					}
				}
				entry.ips = ipv6
				if index >= len(entry.ips) {
					cancel()
					continue
				}
			}
			attempted = true
			ip := entry.ips[index]
			conn, err := dial(attemptCtx, network, settings.Address)
			if err != nil {
				cancel()
				if ctx.Err() != nil {
					return "", ctx.Err()
				}
				lastErr = err
				continue
			}
			exit, err := proxyIPv6HTTPExitOnConnHost(attemptCtx, conn, settings, ip, entry.host)
			conn.Close()
			cancel()
			if err == nil {
				return exit, nil
			}
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			lastErr = err
		}
		if !attempted {
			break
		}
	}
	if lastErr == nil {
		lastErr = errors.New("the exit service has no IPv6 address")
	}
	return "", lastErr
}

// probeProxyIPv6StagePass runs one Stage 1 pass. Any pass with a ruleset
// refusal (0x02), including one mixed with a transient failure, is confirmed
// against unrelated IPv6 destinations before it can record a hard no. The
// third result reports that confirmation ran.
func probeProxyIPv6StagePass(ctx context.Context, settings *connect.ProxySettings, dial func(context.Context, *connect.ProxySettings, string) (byte, error)) (proxyIPv6Status, []proxyIPv6Attempt, bool) {
	status, attempts := probeProxyIPv6Attempts(ctx, settings, proxyIPv6Targets, dial)
	policyChecked := false
	if status != proxyIPv6Yes && ctx.Err() == nil && proxyIPv6AttemptsHaveRulesetRefusal(attempts) {
		status = confirmProxyIPv6PolicyRefusal(ctx, settings, proxyIPv6PolicyConfirmTargets, dial)
		policyChecked = true
	}
	return status, attempts, policyChecked
}

// proxyIPv6STUNExit learns the IPv6 UDP exit address of the proxy (stage 3) by
// asking IPv6 STUN services through the relay.
func proxyIPv6STUNExit(ctx context.Context, settings *connect.ProxySettings) (string, error) {
	return proxyIPv6STUNExitWith(ctx, settings, proxyIPv6StunServers, probeProxyUDPRelay, resolveProxyIPv6UDPAddr, proxyIPv6UDPExit, proxyIPv4STUNAlive)
}

func proxyIPv6STUNExitWith(
	ctx context.Context,
	settings *connect.ProxySettings,
	servers []string,
	openRelay func(context.Context, *connect.ProxySettings) (net.PacketConn, error),
	resolve func(context.Context, string) (*net.UDPAddr, error),
	stunV6 func(context.Context, net.PacketConn, *net.UDPAddr) (string, error),
	stunV4Alive func(context.Context, net.PacketConn) bool,
) (string, error) {
	pc, err := openRelay(ctx, settings)
	if err != nil {
		if ctx.Err() == nil && isSocks5UDPAssociateRefused(err) {
			return "", proxyIPv6UDPNoError{error: err, refused: true}
		}
		return "", err
	}
	defer pc.Close()
	var lastErr error
	// conclusive counts STUN servers that completed a sent request and a full
	// reply window with no answer. A server whose exchange failed on local I/O
	// (closed socket, failed deadline setter, non-timeout read error) says
	// nothing about the proxy or its path to that server.
	conclusive := 0
	for _, server := range servers {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		// Bound each lookup so a stalled resolver cannot spend the whole stage
		// budget before the fallback host is tried. One server's full STUN
		// exchange is 2*udpCheckReplyTimeout; the stage context still caps the
		// lookup when less time remains.
		lookupCtx, cancelLookup := context.WithTimeout(ctx, 2*udpCheckReplyTimeout)
		destination, err := resolve(lookupCtx, server)
		cancelLookup()
		if err != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			lastErr = err
			continue
		}
		exit, err := stunV6(ctx, pc, destination)
		if err == nil {
			return exit, nil
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if !isProxyIPv6STUNIncomplete(err) {
			conclusive++
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = errors.New("the relay did not return an IPv6 STUN address")
	}
	// Only declare IPv6 UDP "no" when every configured IPv6 STUN server
	// completed an unanswered request, the context was not cut short, AND the
	// UDP relay is proven working (fresh IPv4 ok or a live IPv4 STUN check).
	if ctx.Err() == nil && len(servers) > 0 && conclusive == len(servers) {
		// Recheck the cached IPv4 proof at the moment of the decision: it may
		// have passed its five minute limit while earlier stages or STUN ran.
		stageNow := proxyIPv6StageClockFrom(ctx)()
		ipv4Evidence, hasIPv4 := ipv4UDPEvidenceFromContext(ctx)
		relayWorking := hasIPv4 && ipv4Evidence.status == proxyUDPOK && ipv4Evidence.live(stageNow)
		if !relayWorking && stunV4Alive != nil {
			relayWorking = stunV4Alive(ctx, pc)
		}
		if relayWorking && ctx.Err() == nil {
			return "", proxyIPv6UDPNoError{error: lastErr}
		}
	}
	return "", lastErr
}

// resolveProxyIPv6UDPAddr resolves a host:port to an IPv6 UDP address with the
// probe's context and the short AAAA cache, so a slow lookup ends with the probe.
func resolveProxyIPv6UDPAddr(ctx context.Context, server string) (*net.UDPAddr, error) {
	return resolveProxyIPv6UDPAddrWith(ctx, server, defaultProxyIPv6AAAACache.resolve)
}

func resolveProxyIPv6UDPAddrWith(ctx context.Context, server string, resolve func(context.Context, string) ([]net.IP, error)) (*net.UDPAddr, error) {
	host, portText, err := net.SplitHostPort(server)
	if err != nil {
		return nil, err
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port <= 0 || port > 65535 {
		return nil, errors.New("invalid STUN port")
	}
	ips, err := resolve(ctx, host)
	if err != nil {
		return nil, err
	}
	for _, ip := range ips {
		if ip.To4() == nil {
			return &net.UDPAddr{IP: ip, Port: port}, nil
		}
	}
	return nil, errors.New("the STUN host has no IPv6 address")
}

// proxyIPv6StageNow returns the clock used to compute per-stage deadlines.
// Tests can replace it to verify independent stage budgets without sleeping.
var proxyIPv6StageNow = time.Now

// proxyIPv6StageDispatchKey carries the dispatch time and the stage clock
// reading when it was sampled. The stage derives its base at its own start by
// adding the time elapsed since that reading, so the wait for the store lock,
// context setup and the probe call are all counted before a cached proof is
// trusted.
type proxyIPv6StageDispatchKey struct{}

type proxyIPv6StageDispatch struct {
	base time.Time
	ref  time.Time
}

func withProxyIPv6StageDispatch(ctx context.Context, base, ref time.Time) context.Context {
	return context.WithValue(ctx, proxyIPv6StageDispatchKey{}, proxyIPv6StageDispatch{base: base, ref: ref})
}

func proxyIPv6StageDispatchFrom(ctx context.Context) (proxyIPv6StageDispatch, bool) {
	dispatch, ok := ctx.Value(proxyIPv6StageDispatchKey{}).(proxyIPv6StageDispatch)
	if !ok || dispatch.base.IsZero() {
		return proxyIPv6StageDispatch{}, false
	}
	return dispatch, true
}

// proxyIPv6StageClockKey carries the stage's logical clock into Stage 3 so a
// decision made after STUN compares evidence expiry against the same time base
// as the sweep, including time spent in earlier stages.
type proxyIPv6StageClockKey struct{}

func withProxyIPv6StageClock(ctx context.Context, clock func() time.Time) context.Context {
	return context.WithValue(ctx, proxyIPv6StageClockKey{}, clock)
}

func proxyIPv6StageClockFrom(ctx context.Context) func() time.Time {
	if clock, ok := ctx.Value(proxyIPv6StageClockKey{}).(func() time.Time); ok && clock != nil {
		return clock
	}
	return proxyIPv6StageNow
}

func newProxyIPv6StageContext(ctx context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	return context.WithDeadline(ctx, proxyIPv6StageNow().Add(limit))
}

// runProxyIPv6Stage measures the IPv6 capability of one identity and returns
// the new result. The second return value is false when the run stopped before
// it could measure anything, so the caller keeps the previous result.
func runProxyIPv6Stage(ctx context.Context, settings *connect.ProxySettings, previous proxyIPv6Result, now time.Time, dials proxyIPv6Dials) (proxyIPv6Result, bool) {
	if ctx.Err() != nil {
		return previous, false
	}
	// Decision time inside the stage: the dispatch time plus the injectable
	// clock elapsed since the stage started, so a cached proof that expires
	// during the wait for the stage, Stage 1, 2 or 3 is rechecked before it can
	// produce a negative.
	stageStart := proxyIPv6StageNow()
	stageBase := now
	if dispatch, ok := proxyIPv6StageDispatchFrom(ctx); ok {
		stageBase = dispatch.base
		if !dispatch.ref.IsZero() {
			if elapsed := stageStart.Sub(dispatch.ref); elapsed > 0 {
				stageBase = stageBase.Add(elapsed)
			}
		}
	}
	currentTime := func() time.Time {
		elapsed := proxyIPv6StageNow().Sub(stageStart)
		if elapsed < 0 {
			elapsed = 0
		}
		return stageBase.Add(elapsed)
	}
	// Stage 1: own 15s budget. A negative from soft failures (timeout, reset,
	// 0x01) needs a second independent pass after a short pause, so transient
	// load does not become a hard no.
	stage1Ctx, cancel1 := newProxyIPv6StageContext(ctx, udpCheckOverallLimit)
	status, attempts, policyChecked := probeProxyIPv6StagePass(stage1Ctx, settings, dials.connect)
	// If pass 1 was inconclusive but can become "no" when IPv4 control proves
	// the proxy forwards traffic, run IPv4 control once. A pass that failed
	// with a ruleset refusal stays out of this path: its confirmation result
	// already decides it, and the control cannot tell destination policy from
	// missing IPv6.
	if status == proxyIPv6Unknown && stage1Ctx.Err() == nil && !policyChecked && !proxyIPv6PolicyOnlyFailure(attempts) && classifyProxyIPv6Attempts(attempts, true) == proxyIPv6No {
		if proxyIPv4ControlAlive(stage1Ctx, settings, proxyIPv4ControlTargets, dials.control) {
			// Confirm a soft negative with a second full pass: a single reset,
			// hangup or 0x01 under load must not record a 24 hour hard no.
			if waitErr := proxyIPv6ConfirmWait(stage1Ctx, proxyIPv6ConfirmDelay); waitErr == nil && stage1Ctx.Err() == nil {
				secondStatus, secondAttempts, secondPolicyChecked := probeProxyIPv6StagePass(stage1Ctx, settings, dials.connect)
				switch {
				case secondStatus == proxyIPv6Yes:
					status = proxyIPv6Yes
				case secondStatus == proxyIPv6No:
					status = proxyIPv6No
				case stage1Ctx.Err() == nil && !secondPolicyChecked && !proxyIPv6PolicyOnlyFailure(secondAttempts) && classifyProxyIPv6Attempts(secondAttempts, true) == proxyIPv6No:
					status = proxyIPv6No
				}
			}
		}
	}
	stage1Err := stage1Ctx.Err()
	cancel1()
	if stage1Err != nil && status != proxyIPv6Yes {
		return previous, false
	}

	// Stages 2 and 3 only run after a stage 1 yes, and each gets its own 15s
	// budget so a slow TCP exit lookup cannot starve Stage 3's STUN check.
	udp := "unknown"
	var tcpExit, udpExit string
	var tcpExitAt time.Time
	if status == proxyIPv6Yes {
		reusedTCPExit := false
		if cached, observedAt, ok := previous.freshTCPExit(currentTime()); ok {
			tcpExit = cached
			tcpExitAt = observedAt
			reusedTCPExit = true
		} else {
			stage2Ctx, cancel2 := newProxyIPv6StageContext(ctx, udpCheckOverallLimit)
			if exit, err := dials.tcpExit(stage2Ctx, settings); err == nil && exit != "" {
				tcpExit = exit
				// Record the decision clock, not the earlier sweep stamp, so
				// queue time and Stage 2 lookup time do not age the exit early.
				tcpExitAt = currentTime()
			}
			cancel2()
		}

		ipv4Evidence, hasIPv4 := ipv4UDPEvidenceFromContext(ctx)
		if hasIPv4 && ipv4Evidence.status == proxyUDPNoRelay && ipv4Evidence.relayUnavailable && ipv4Evidence.live(currentTime()) {
			// A fresh typed UDP ASSOCIATE refusal proves the proxy has no UDP
			// relay even if the IPv6 TCP exit lookup failed. A relay that
			// opened but answered no IPv4 STUN may still carry IPv6 UDP, and
			// proof past its limit must not decide the stage, so both run
			// Stage 3 on its own evidence.
			udp = "no"
		} else {
			stage3Ctx, cancel3 := newProxyIPv6StageContext(ctx, udpCheckOverallLimit)
			stage3Ctx = withProxyIPv6StageClock(stage3Ctx, currentTime)
			if exit6, err := dials.udpExit(stage3Ctx, settings); err == nil && exit6 != "" && tcpExit != "" {
				decisionNow := currentTime()
				tcpExitFresh := !tcpExitAt.IsZero() && !tcpExitAt.After(decisionNow) && decisionNow.Sub(tcpExitAt) < proxyTCPExitMaxAge
				if !tcpExitFresh || (reusedTCPExit && proxyIPv6UDPStatus(tcpExit, exit6) == "mismatch") {
					// Confirm a mismatch against a fresh TCP exit in case the
					// proxy rotated its IPv6 exit address, and refresh a TCP
					// observation that expired while Stage 3 ran before trusting
					// a matching UDP exit. If the refresh fails, keep udp unknown.
					if freshExit, freshErr := dials.tcpExit(stage3Ctx, settings); freshErr == nil && freshExit != "" {
						tcpExit = freshExit
						tcpExitAt = currentTime()
						udpExit = exit6
						udp = proxyIPv6UDPStatus(tcpExit, udpExit)
					}
				} else {
					udpExit = exit6
					udp = proxyIPv6UDPStatus(tcpExit, udpExit)
				}
			} else if err != nil && stage3Ctx.Err() == nil && ctx.Err() == nil {
				var udpNo proxyIPv6UDPNoError
				if errors.As(err, &udpNo) {
					// Recheck the reused TCP exit before a negative: it may
					// have expired while Stage 1, 2 or 3 ran.
					tcpExitFresh := tcpExit != "" && !tcpExitAt.IsZero() && currentTime().Sub(tcpExitAt) < proxyTCPExitMaxAge
					if udpNo.refused || tcpExitFresh {
						// A relay refusal proves the proxy has no UDP relay
						// even without a TCP exit. STUN silence only counts
						// when Stage 2 (or its fresh cache) proved the IPv6
						// TCP exit and that proof is still fresh now.
						udp = "no"
					}
				}
			}
			cancel3()
		}
	}

	// A stage budget that ran out after IPv6 TCP was established does not undo
	// that evidence: the exit checks stopped, so record the yes with what was
	// learned and the UDP result as unknown (unless Stage 3 already finished).
	// A run that was cancelled, or that had no yes yet, observed nothing
	// reliable: keep the previous result instead of recording the interruption
	// as an answer.
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) && status == proxyIPv6Yes {
			res := previous.measured(now, status, udp, tcpExit, udpExit)
			if !tcpExitAt.IsZero() {
				res.tcpExitAt = tcpExitAt
			}
			return res, true
		}
		return previous, false
	}
	res := previous.measured(now, status, udp, tcpExit, udpExit)
	if !tcpExitAt.IsZero() {
		res.tcpExitAt = tcpExitAt
	}
	return res, true
}

// ipv4UDPStatusKey carries the store's fresh IPv4 UDP verdict into the IPv6
// stages so they can classify IPv6 UDP without redundant relay checks.
type ipv4UDPStatusKey struct{}

// ipv4UDPEvidence is the store's fresh IPv4 UDP verdict and whether the proxy
// refused UDP ASSOCIATE with a typed reply. A relay that opened but answered
// no IPv4 STUN, or an open error that may pass later, leaves relayUnavailable
// false, because the proxy may still carry IPv6 UDP.
type ipv4UDPEvidence struct {
	status           proxyUDPStatus
	relayUnavailable bool
	// expires is when this verdict stops counting as live proof for the IPv6
	// stages. Zero is never live: evidence must carry its expiry.
	expires time.Time
}

func (e ipv4UDPEvidence) live(now time.Time) bool {
	return !e.expires.IsZero() && now.Before(e.expires)
}

func withIPv4UDPStatus(ctx context.Context, status proxyUDPStatus) context.Context {
	return withIPv4UDPEvidence(ctx, ipv4UDPEvidence{status: status, expires: proxyIPv6StageNow().Add(proxyIPv4UDPProofMaxAge)})
}

func withIPv4UDPEvidence(ctx context.Context, evidence ipv4UDPEvidence) context.Context {
	return context.WithValue(ctx, ipv4UDPStatusKey{}, evidence)
}

func ipv4UDPEvidenceFromContext(ctx context.Context) (ipv4UDPEvidence, bool) {
	evidence, ok := ctx.Value(ipv4UDPStatusKey{}).(ipv4UDPEvidence)
	return evidence, ok
}

func ipv4UDPStatusFromContext(ctx context.Context) (proxyUDPStatus, bool) {
	evidence, ok := ipv4UDPEvidenceFromContext(ctx)
	return evidence.status, ok
}

// ipv6SweepKey marks a context that belongs to a check the background UDP sweep
// started. Only such checks run the IPv6 stage.
type ipv6SweepKey struct{}

func withIPv6Sweep(ctx context.Context) context.Context {
	return context.WithValue(ctx, ipv6SweepKey{}, true)
}

func ipv6SweepFromContext(ctx context.Context) bool {
	sweep, _ := ctx.Value(ipv6SweepKey{}).(bool)
	return sweep
}
