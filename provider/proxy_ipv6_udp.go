package main

import (
	"context"
	"errors"
	"net"
	"time"
)

// proxyIPv6UDPNoError marks a definitive IPv6 UDP negative verdict from Stage 3
// (for example a SOCKS5 UDP ASSOCIATE refusal or both IPv6 STUN servers failing
// over a proven working UDP relay).
type proxyIPv6UDPNoError struct{ error }

func (e proxyIPv6UDPNoError) Unwrap() error { return e.error }

func isSocks5UDPAssociateRefused(err error) bool {
	var replyErr *socks5ReplyError
	if !errors.As(err, &replyErr) {
		return false
	}
	return replyErr.Reply == 0x02 || replyErr.Reply == 0x07 || replyErr.Reply == 0x08
}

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
		deadline := time.Now().Add(udpCheckReplyTimeout)
		if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
			deadline = d
		}
		// the send is bounded like the read: a full local send buffer must not
		// hold the probe past its context
		if err := pc.SetWriteDeadline(deadline); err != nil {
			return "", err
		}
		if _, err := pc.WriteTo(request, destination); err != nil {
			return "", err
		}
		if err := pc.SetReadDeadline(deadline); err != nil {
			return "", err
		}
		for {
			n, source, err := pc.ReadFrom(buffer)
			if err != nil {
				break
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

// proxyIPv4STUNAlive checks whether an already-opened SOCKS5 UDP relay carries
// IPv4 STUN datagrams right now. Used by Stage 3 when the store has no fresh
// IPv4 UDP verdict so IPv6 STUN silence is only classified as "no" on a proven
// working relay.
func proxyIPv4STUNAlive(ctx context.Context, pc net.PacketConn) bool {
	buffer := make([]byte, 2048)
	for _, server := range udpCheckStunServers {
		if ctx.Err() != nil {
			return false
		}
		destination, err := net.ResolveUDPAddr("udp4", server)
		if err != nil {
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
				break
			}
			if _, ok := parseStunMappedAddress(buffer[:n], transaction); ok {
				return true
			}
		}
	}
	return false
}
