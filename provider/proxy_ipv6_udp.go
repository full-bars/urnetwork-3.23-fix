package main

import (
	"context"
	"errors"
	"net"
	"strconv"
	"time"
)

// proxyIPv6UDPNoError marks a definitive IPv6 UDP negative verdict from Stage 3:
// the relay refused UDP ASSOCIATE (refused) or both IPv6 STUN servers failed
// over a proven working UDP relay.
type proxyIPv6UDPNoError struct {
	error
	// refused is true only when the relay itself failed to open or refused UDP
	// ASSOCIATE, so the proxy has no UDP relay regardless of its IPv6 TCP exit.
	refused bool
}

func (e proxyIPv6UDPNoError) Unwrap() error { return e.error }

// proxyIPv6STUNIncompleteError marks a STUN exchange that ended before the
// request was sent and a full reply window elapsed, such as a deadline setter
// or write failure, a non-timeout read error or a closed packet socket. It is
// a transport failure, not evidence that the server stayed silent.
type proxyIPv6STUNIncompleteError struct{ error }

func (e proxyIPv6STUNIncompleteError) Unwrap() error { return e.error }

func isProxyIPv6STUNIncomplete(err error) bool {
	var incomplete proxyIPv6STUNIncompleteError
	return errors.As(err, &incomplete)
}

func isSocks5UDPAssociateRefused(err error) bool {
	var replyErr *socks5ReplyError
	if !errors.As(err, &replyErr) {
		return false
	}
	return replyErr.Reply == 0x02 || replyErr.Reply == 0x07 || replyErr.Reply == 0x08
}

// proxyIPv6UDPNow is the clock used for STUN send and reply windows.
var proxyIPv6UDPNow = time.Now

// proxyIPv6UDPExit asks a pre-resolved IPv6 STUN server through an existing
// SOCKS relay. Any reply from the expected port carrying the matching 96-bit
// STUN transaction ID and an IPv6 mapped address is accepted.
func proxyIPv6UDPExit(ctx context.Context, pc net.PacketConn, destination *net.UDPAddr) (string, error) {
	if destination == nil || destination.IP == nil || destination.IP.To4() != nil || destination.IP.To16() == nil || destination.Port < 1 || destination.Port > 65535 {
		return "", errors.New("invalid IPv6 STUN destination")
	}
	buffer := make([]byte, 2048)
	request, transaction := newStunBindingRequest()
	for attempt := 0; attempt < udpCheckStunAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		deadline := proxyIPv6UDPNow().Add(udpCheckReplyTimeout)
		if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
			deadline = d
		}
		// the send is bounded like the read: a full local send buffer must not
		// hold the probe past its context
		if err := pc.SetWriteDeadline(deadline); err != nil {
			return "", proxyIPv6STUNIncompleteError{err}
		}
		if _, err := pc.WriteTo(request, destination); err != nil {
			return "", proxyIPv6STUNIncompleteError{err}
		}
		// Start the reply window after the send returns, still capped by the
		// context deadline, so a blocked local send cannot shorten the time a
		// server has to answer.
		deadline = proxyIPv6UDPNow().Add(udpCheckReplyTimeout)
		cutByCaller := false
		if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
			deadline = d
			cutByCaller = true
		}
		if err := pc.SetReadDeadline(deadline); err != nil {
			return "", proxyIPv6STUNIncompleteError{err}
		}
		for {
			n, source, err := pc.ReadFrom(buffer)
			if err != nil {
				var netErr net.Error
				if errors.As(err, &netErr) && netErr.Timeout() {
					if ctx.Err() != nil {
						return "", ctx.Err()
					}
					if cutByCaller {
						return "", proxyIPv6STUNIncompleteError{err}
					}
					// the full receive window elapsed with no reply
					break
				}
				return "", proxyIPv6STUNIncompleteError{err}
			}
			peer, ok := source.(*net.UDPAddr)
			if !ok || peer.Port != destination.Port {
				continue
			}
			if ip, ok := parseStunMappedAddress(buffer[:n], transaction); ok && ip.To4() == nil {
				return ip.String(), nil
			}
		}
	}
	return "", errors.New("the relay did not return an IPv6 STUN address")
}

func proxyIPv6UDPStatus(tcpExit, udpExit string) string {
	tcp := net.ParseIP(tcpExit)
	udp := net.ParseIP(udpExit)
	if tcp == nil || tcp.To4() != nil || udp == nil || udp.To4() != nil {
		return "unknown"
	}
	if !tcp.Equal(udp) {
		return "mismatch"
	}
	return "yes"
}

// resolveProxyIPv4UDPAddr resolves a host:port to an IPv4 UDP address with the
// probe's context so a slow DNS lookup ends with the probe.
func resolveProxyIPv4UDPAddr(ctx context.Context, server string) (*net.UDPAddr, error) {
	return resolveProxyIPv4UDPAddrWith(ctx, server, defaultProxyIPv4STUNCache.lookup)
}

func resolveProxyIPv4UDPAddrWith(
	ctx context.Context,
	server string,
	lookup func(context.Context, string, string) ([]net.IP, error),
) (*net.UDPAddr, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	host, portText, err := net.SplitHostPort(server)
	if err != nil {
		return nil, err
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port <= 0 || port > 65535 {
		return nil, errors.New("invalid STUN port")
	}
	if ip := net.ParseIP(host); ip != nil {
		ip4 := ip.To4()
		if ip4 == nil {
			return nil, errors.New("the STUN host has no IPv4 address")
		}
		return &net.UDPAddr{IP: ip4, Port: port}, nil
	}
	ips, err := lookup(ctx, "ip4", host)
	if err != nil {
		return nil, err
	}
	for _, ip := range ips {
		if ip4 := ip.To4(); ip4 != nil {
			return &net.UDPAddr{IP: ip4, Port: port}, nil
		}
	}
	return nil, errors.New("the STUN host has no IPv4 address")
}

// proxyIPv4STUNAlive checks whether an already-opened SOCKS5 UDP relay carries
// IPv4 STUN datagrams right now. Used by Stage 3 when the store has no fresh
// IPv4 UDP verdict so IPv6 STUN silence is only classified as "no" on a proven
// working relay.
func proxyIPv4STUNAlive(ctx context.Context, pc net.PacketConn) bool {
	return proxyIPv4STUNAliveWith(ctx, pc, udpCheckStunServers, resolveProxyIPv4UDPAddr, defaultProxyIPv4STUNCache.forget)
}

func proxyIPv4STUNAliveWith(
	ctx context.Context,
	pc net.PacketConn,
	servers []string,
	resolve func(context.Context, string) (*net.UDPAddr, error),
	// silent is told about a server that let a full wait pass.
	silent func(server string),
) bool {
	buffer := make([]byte, 2048)
	for _, server := range servers {
		if ctx.Err() != nil {
			return false
		}
		// Bound each lookup like the IPv6 STUN lookups so a stalled first
		// resolver leaves the remaining stage time for the fallback host.
		lookupCtx, cancelLookup := context.WithTimeout(ctx, 2*udpCheckReplyTimeout)
		destination, err := resolve(lookupCtx, server)
		cancelLookup()
		if err != nil {
			if ctx.Err() != nil {
				return false
			}
			continue
		}
		request, transaction := newStunBindingRequest()
		deadline := time.Now().Add(udpCheckReplyTimeout)
		if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
			deadline = d
		}
		if err := pc.SetWriteDeadline(deadline); err != nil {
			return false
		}
		if _, err := pc.WriteTo(request, destination); err != nil {
			continue
		}
		if err := pc.SetReadDeadline(deadline); err != nil {
			return false
		}
		for {
			n, _, err := pc.ReadFrom(buffer)
			if err != nil {
				var timeout net.Error
				if errors.As(err, &timeout) && timeout.Timeout() && ctx.Err() == nil {
					silent(server)
				}
				break
			}
			if _, ok := parseStunMappedAddress(buffer[:n], transaction); ok {
				return true
			}
		}
	}
	return false
}
