package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"syscall"
	"time"

	"github.com/urnetwork/connect"
)

type proxyIPv6Status string

// proxyIPv6Result is kept per proxy identity. A zero value represents an
// identity that has not yet been probed.
type proxyIPv6Result struct {
	Status   proxyIPv6Status `json:"status,omitempty"`
	Source   string          `json:"source,omitempty"`
	UDP      string          `json:"udp,omitempty"`
	TCPExit  string          `json:"tcp_exit,omitempty"`
	UDPExit  string          `json:"udp_exit,omitempty"`
	At       time.Time       `json:"at,omitempty"`
	Interval time.Duration   `json:"interval,omitempty"`
	// restored marks a record the store loaded from disk that no measurement of
	// this process has replaced yet. It is in memory only: it carries no json
	// tag, so the state file keeps exactly the fields it always had, and the
	// store hands it to the dual stack gate with the record.
	restored bool
	// tcpExitAt is when TCPExit was actually observed from an IPv6 exit service
	// rather than reused from cache. In memory only: no json tag.
	tcpExitAt time.Time
}

func (r proxyIPv6Result) due(now time.Time) bool {
	return r.At.IsZero() || r.Interval <= 0 || !now.Before(r.At.Add(r.Interval))
}

// retain keeps previous evidence long enough to calculate the next interval.
func (r proxyIPv6Result) retain(now time.Time) bool {
	return !r.At.IsZero() && !r.At.After(now) && r.Interval > 0 && now.Sub(r.At) < 2*r.Interval
}

// valid checks persisted data before exposing it to callers.
func (r proxyIPv6Result) valid(now time.Time) bool {
	if r.At.IsZero() {
		return r == (proxyIPv6Result{})
	}
	if r.At.After(now) || r.Interval <= 0 || r.Interval > 7*24*time.Hour || (r.Status != proxyIPv6Yes && r.Status != proxyIPv6No && r.Status != proxyIPv6Unknown) || (r.Source != "measured" && r.Source != "observed") {
		return false
	}
	if r.UDP != "" && r.UDP != "yes" && r.UDP != "no" && r.UDP != "unknown" && r.UDP != "mismatch" {
		return false
	}
	for _, raw := range []string{r.TCPExit, r.UDPExit} {
		if raw != "" {
			ip := net.ParseIP(raw)
			if ip == nil || ip.To4() != nil {
				return false
			}
		}
	}
	if r.UDP == "yes" {
		// ipv6UDPAllowed admits IPv6 UDP on a yes, and its contract is that the
		// UDP exit is the TCP exit: compare the parsed addresses
		tcp, udp := net.ParseIP(r.TCPExit), net.ParseIP(r.UDPExit)
		if tcp == nil || udp == nil || !tcp.Equal(udp) {
			return false
		}
	}
	return true
}

// freshTCPExit returns the cached IPv6 TCP exit address and when it was
// observed if it is still within proxyTCPExitMaxAge. Like the IPv4 path, reuse
// requires a non-zero observation time so a restart cannot extend the window.
func (r proxyIPv6Result) freshTCPExit(now time.Time) (string, time.Time, bool) {
	if r.TCPExit == "" {
		return "", time.Time{}, false
	}
	ip := net.ParseIP(r.TCPExit)
	if ip == nil || ip.To4() != nil {
		return "", time.Time{}, false
	}
	observedAt := r.tcpExitAt
	if observedAt.IsZero() || observedAt.After(now) || now.Sub(observedAt) >= proxyTCPExitMaxAge {
		return "", time.Time{}, false
	}
	return ip.String(), observedAt, true
}

var (
	proxyIPv6YesUDPUnknownSteps = []time.Duration{time.Hour, 2 * time.Hour, 4 * time.Hour, 12 * time.Hour}
	proxyIPv6YesUDPNoSteps      = []time.Duration{6 * time.Hour, 12 * time.Hour, 24 * time.Hour, 72 * time.Hour}
)

func nextProxyIPv6BackoffStep(steps []time.Duration, sameState bool, previousInterval time.Duration) time.Duration {
	if !sameState || previousInterval < steps[0] {
		return steps[0]
	}
	for _, step := range steps {
		if step > previousInterval {
			return step
		}
	}
	return steps[len(steps)-1]
}

// measured records a new observation and calculates its next check without
// deriving a result from any other proxy.
func (r proxyIPv6Result) measured(now time.Time, status proxyIPv6Status, udp, tcpExit, udpExit string) proxyIPv6Result {
	var interval time.Duration
	switch {
	case status == proxyIPv6Yes && udp == "unknown":
		same := r.Status == proxyIPv6Yes && r.UDP == "unknown"
		interval = nextProxyIPv6BackoffStep(proxyIPv6YesUDPUnknownSteps, same, r.Interval)
	case status == proxyIPv6Yes && udp == "no":
		same := r.Status == proxyIPv6Yes && r.UDP == "no"
		interval = nextProxyIPv6BackoffStep(proxyIPv6YesUDPNoSteps, same, r.Interval)
	case status == proxyIPv6Yes:
		// transitioning from yes/unknown or yes/no to yes/yes (or mismatch)
		// starts fresh from the normal yes base interval.
		prevStatus := r.Status
		if r.Status == proxyIPv6Yes && r.UDP != udp {
			prevStatus = ""
		}
		interval = proxyIPv6Interval(status, prevStatus, r.Interval)
	default:
		interval = proxyIPv6Interval(status, r.Status, r.Interval)
	}
	var tcpExitAt time.Time
	if tcpExit != "" {
		tcpExitAt = now
	}
	return proxyIPv6Result{
		Status: status, Source: "measured", UDP: udp, TCPExit: tcpExit, UDPExit: udpExit,
		At: now, Interval: interval, tcpExitAt: tcpExitAt,
	}
}

const (
	proxyIPv6Unknown proxyIPv6Status = "unknown"
	proxyIPv6Yes     proxyIPv6Status = "yes"
	proxyIPv6No      proxyIPv6Status = "no"
)

// proxyIPv6Targets are the IPv6 endpoints for the Stage 1 reachability probe.
// They are public DNS resolvers, so a proxy whose rules block only these
// destinations must not read as having no IPv6: see
// proxyIPv6PolicyConfirmTargets.
var proxyIPv6Targets = []string{"2606:4700:4700::1111", "2001:4860:4860::8888"}

// proxyIPv6PolicyConfirmTargets are unrelated public IPv6 destinations used to
// confirm a Stage 1 pass that failed only with ruleset refusals (0x02). Quad9
// addresses are a different operator and network from both probe targets, so a
// destination policy that blocks the probe targets alone still reaches them.
var proxyIPv6PolicyConfirmTargets = []string{"2620:fe::fe", "2620:fe::9"}

var proxyIPv6ExitHost = "api6.ipify.org"

var proxyIPv6ExitFallbackHosts = []string{"ipv6.icanhazip.com"}

// proxyIPv6ConnectTimeout identifies a timeout after the CONNECT request was
// sent, rather than a timeout reaching or authenticating to the proxy.
type proxyIPv6ConnectTimeout struct{ error }

func (e proxyIPv6ConnectTimeout) Unwrap() error { return e.error }

// proxyIPv6ConnectHangup identifies an EOF or connection reset while reading
// the SOCKS5 CONNECT reply, after the greeting and CONNECT request succeeded.
type proxyIPv6ConnectHangup struct{ error }

func (e proxyIPv6ConnectHangup) Unwrap() error { return e.error }

// winsockECONNRESET is Winsock's WSAECONNRESET (10054) and
// winsockECONNABORTED is WSAECONNABORTED (10053). Go's syscall.ECONNRESET on
// Windows does not match them, so check the errno values directly without build
// tags.
const (
	winsockECONNRESET   syscall.Errno = 10054
	winsockECONNABORTED syscall.Errno = 10053
)

func isProxyIPv6ConnectHangupErr(err error) bool {
	if errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) {
		return true
	}
	var errno syscall.Errno
	return errors.As(err, &errno) && (errno == winsockECONNRESET || errno == winsockECONNABORTED)
}

// proxyIPv6Reply classifies only replies that establish reachability or a
// specific IPv6 routing or ruleset refusal. Other errors do not establish
// capability on their own.
func proxyIPv6Reply(code byte) proxyIPv6Status {
	switch code {
	case 0, 5:
		return proxyIPv6Yes
	case 2, 3, 4, 8:
		return proxyIPv6No
	default:
		return proxyIPv6Unknown
	}
}

func proxyIPv6Interval(status, previous proxyIPv6Status, previousInterval time.Duration) time.Duration {
	base, cap := time.Hour, 12*time.Hour
	switch status {
	case proxyIPv6Yes:
		base, cap = 12*time.Hour, 7*24*time.Hour
	case proxyIPv6No:
		base, cap = 24*time.Hour, 7*24*time.Hour
	}
	if status != previous || previousInterval < base {
		return base
	}
	if previousInterval >= cap/2 {
		return cap
	}
	return previousInterval * 2
}

// probeProxyIPv6Connect opens a standalone SOCKS connection. It sends no
// application payload and does not enter the tracked data path.
func probeProxyIPv6Connect(ctx context.Context, settings *connect.ProxySettings, target string) (byte, error) {
	ip := net.ParseIP(target)
	if ip == nil || ip.To4() != nil {
		return 0, errors.New("invalid IPv6 target")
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
	return proxyIPv6ConnectOnConn(ctx, conn, settings, ip)
}

func proxyIPv6ConnectOnConn(ctx context.Context, conn net.Conn, settings *connect.ProxySettings, ip net.IP) (byte, error) {
	return proxyIPv6ConnectOnConnPort(ctx, conn, settings, ip, 443)
}

func proxyIPv6ConnectOnConnPort(ctx context.Context, conn net.Conn, settings *connect.ProxySettings, ip net.IP, port uint16) (byte, error) {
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
	request := []byte{5, 1, 0, 4}
	request = append(request, ip.To16()...)
	request = binary.BigEndian.AppendUint16(request, port)
	if _, err := conn.Write(request); err != nil {
		return 0, err
	}
	// the reply gets a full window that starts now, so the time spent on the
	// greeting does not shorten it. The caller deadline stays a hard limit, and
	// a reply cut short by it proves nothing about the proxy
	replyDeadline := time.Now().Add(udpCheckReplyTimeout)
	cutByCaller := false
	if d, ok := ctx.Deadline(); ok && d.Before(replyDeadline) {
		replyDeadline = d
		cutByCaller = true
	}
	if err := conn.SetReadDeadline(replyDeadline); err != nil {
		return 0, err
	}
	var header [4]byte
	if _, err := io.ReadFull(conn, header[:]); err != nil {
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			if !cutByCaller {
				return 0, proxyIPv6ConnectTimeout{err}
			}
			return 0, err
		}
		if !cutByCaller && ctx.Err() == nil && isProxyIPv6ConnectHangupErr(err) {
			return 0, proxyIPv6ConnectHangup{err}
		}
		return 0, err
	}
	if header[0] != 5 || header[2] != 0 {
		return 0, errors.New("invalid SOCKS reply")
	}
	var addressBytes int
	switch header[3] {
	case 1:
		addressBytes = 4
	case 4:
		addressBytes = 16
	case 3:
		var length [1]byte
		if _, err := io.ReadFull(conn, length[:]); err != nil {
			if !cutByCaller && ctx.Err() == nil && isProxyIPv6ConnectHangupErr(err) {
				return 0, proxyIPv6ConnectHangup{err}
			}
			return 0, err
		}
		addressBytes = int(length[0])
	default:
		return 0, errors.New("invalid SOCKS address type")
	}
	if _, err := io.CopyN(io.Discard, conn, int64(addressBytes+2)); err != nil {
		if !cutByCaller && ctx.Err() == nil && isProxyIPv6ConnectHangupErr(err) {
			return 0, proxyIPv6ConnectHangup{err}
		}
		return 0, err
	}
	return header[1], nil
}

// proxyIPv6HTTPExitOnConn uses a previously resolved IPv6 address so each
// proxy receives the same destination without doing its own DNS lookup.
func proxyIPv6HTTPExitOnConn(ctx context.Context, conn net.Conn, settings *connect.ProxySettings, ip net.IP) (string, error) {
	return proxyIPv6HTTPExitOnConnHost(ctx, conn, settings, ip, proxyIPv6ExitHost)
}

func proxyIPv6HTTPExitOnConnHost(ctx context.Context, conn net.Conn, settings *connect.ProxySettings, ip net.IP, host string) (string, error) {
	if ip == nil || ip.To4() != nil || ip.To16() == nil {
		return "", errors.New("invalid IPv6 target")
	}
	if host == "" {
		host = proxyIPv6ExitHost
	}
	code, err := proxyIPv6ConnectOnConnPort(ctx, conn, settings, ip, 80)
	if err != nil {
		return "", err
	}
	if code != 0 {
		return "", errors.New("SOCKS CONNECT refused")
	}
	// the tunnel is open: the HTTP exchange gets its own window that starts now,
	// so a slow greeting and CONNECT do not leave the GET with an expired write
	// deadline. The caller's deadline stays the hard limit.
	exchangeDeadline := time.Now().Add(udpCheckReplyTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(exchangeDeadline) {
		exchangeDeadline = d
	}
	if err := conn.SetDeadline(exchangeDeadline); err != nil {
		return "", err
	}
	if _, err := fmt.Fprintf(conn, "GET / HTTP/1.0\r\nHost: %s\r\nConnection: close\r\n\r\n", host); err != nil {
		return "", err
	}
	response, err := http.ReadResponse(bufio.NewReader(io.LimitReader(conn, tcpExitReplyMaxBytes)), nil)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", errors.New("address service rejected request")
	}
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return "", err
	}
	exit := net.ParseIP(strings.TrimSpace(string(body)))
	if exit == nil || exit.To4() != nil {
		return "", errors.New("address service returned no IPv6 address")
	}
	return exit.String(), nil
}

// proxyIPv6Greet retains transport errors for timeout classification.
func proxyIPv6Greet(conn net.Conn, user, password string) error {
	if len(user) > 255 || len(password) > 255 {
		return errors.New("invalid SOCKS credentials")
	}
	greeting := []byte{5, 1, 0}
	if user != "" {
		greeting = []byte{5, 2, 0, 2}
	}
	if _, err := conn.Write(greeting); err != nil {
		return err
	}
	var response [2]byte
	if _, err := io.ReadFull(conn, response[:]); err != nil {
		return err
	}
	if response[0] != 5 {
		return errors.New("invalid SOCKS greeting")
	}
	switch response[1] {
	case 0:
		return nil
	case 2:
		if user == "" {
			return errors.New("SOCKS authentication unavailable")
		}
		auth := append([]byte{1, byte(len(user))}, user...)
		auth = append(auth, byte(len(password)))
		auth = append(auth, password...)
		if _, err := conn.Write(auth); err != nil {
			return err
		}
		if _, err := io.ReadFull(conn, response[:]); err != nil {
			return err
		}
		if response != [2]byte{1, 0} {
			return errors.New("SOCKS authentication failed")
		}
		return nil
	default:
		return errors.New("SOCKS authentication unavailable")
	}
}

type proxyIPv6Attempt struct {
	code byte
	err  error
}

func probeProxyIPv6(ctx context.Context, settings *connect.ProxySettings, ipv4Control bool) proxyIPv6Status {
	return probeProxyIPv6With(ctx, settings, ipv4Control, proxyIPv6Targets, probeProxyIPv6Connect)
}

func probeProxyIPv6With(ctx context.Context, settings *connect.ProxySettings, ipv4Control bool, targets []string, dial func(context.Context, *connect.ProxySettings, string) (byte, error)) proxyIPv6Status {
	status, attempts := probeProxyIPv6Attempts(ctx, settings, targets, dial)
	if status == proxyIPv6Yes || !ipv4Control {
		return status
	}
	return classifyProxyIPv6Attempts(attempts, true)
}

func probeProxyIPv6Attempts(ctx context.Context, settings *connect.ProxySettings, targets []string, dial func(context.Context, *connect.ProxySettings, string) (byte, error)) (proxyIPv6Status, []proxyIPv6Attempt) {
	if len(targets) == 0 {
		return proxyIPv6Unknown, nil
	}
	attempts := make([]proxyIPv6Attempt, 0, len(targets))
	for _, target := range targets {
		if ctx.Err() != nil {
			return proxyIPv6Unknown, nil
		}
		code, err := dial(ctx, settings, target)
		attempts = append(attempts, proxyIPv6Attempt{code: code, err: err})
		if err == nil && proxyIPv6Reply(code) == proxyIPv6Yes {
			return proxyIPv6Yes, attempts
		}
	}
	return classifyProxyIPv6Attempts(attempts, false), attempts
}

// proxyIPv6PolicyOnlyFailure is whether a pass failed with a SOCKS5 ruleset
// refusal (0x02) on at least one target and every other attempt was a
// host-unreachable reply (0x04). A ruleset refusal names the proxy's policy,
// which may cover only the probe destinations, so it still needs confirmation
// against unrelated destinations when another target was host-unreachable.
func proxyIPv6PolicyOnlyFailure(attempts []proxyIPv6Attempt) bool {
	if len(attempts) == 0 {
		return false
	}
	rulesetRefusal := false
	for _, attempt := range attempts {
		if attempt.err != nil {
			return false
		}
		switch attempt.code {
		case 0x02:
			rulesetRefusal = true
		case 0x04:
		default:
			return false
		}
	}
	return rulesetRefusal
}

// proxyIPv6AttemptsHaveRulesetRefusal reports whether any attempt in the pass
// got a SOCKS5 ruleset refusal (0x02).
func proxyIPv6AttemptsHaveRulesetRefusal(attempts []proxyIPv6Attempt) bool {
	for _, attempt := range attempts {
		if attempt.err == nil && attempt.code == 0x02 {
			return true
		}
	}
	return false
}

// confirmProxyIPv6PolicyRefusal checks whether a ruleset refusal on the probe
// targets also refuses unrelated IPv6 destinations. Reachability of any one
// unrelated destination proves IPv6 works through the proxy and overrides the
// refusals, refusing every one keeps no, and anything inconclusive stays
// unknown.
func confirmProxyIPv6PolicyRefusal(ctx context.Context, settings *connect.ProxySettings, targets []string, dial func(context.Context, *connect.ProxySettings, string) (byte, error)) proxyIPv6Status {
	if len(targets) == 0 {
		return proxyIPv6Unknown
	}
	inconclusive := false
	for _, target := range targets {
		if ctx.Err() != nil {
			return proxyIPv6Unknown
		}
		code, err := dial(ctx, settings, target)
		if err != nil {
			inconclusive = true
			continue
		}
		switch proxyIPv6Reply(code) {
		case proxyIPv6Yes:
			return proxyIPv6Yes
		case proxyIPv6No:
			continue
		default:
			inconclusive = true
		}
	}
	if inconclusive {
		return proxyIPv6Unknown
	}
	return proxyIPv6No
}

func classifyProxyIPv6Attempts(attempts []proxyIPv6Attempt, ipv4Control bool) proxyIPv6Status {
	if len(attempts) == 0 {
		return proxyIPv6Unknown
	}
	allNo := true
	for _, attempt := range attempts {
		if attempt.err == nil {
			status := proxyIPv6Reply(attempt.code)
			if status == proxyIPv6Yes {
				return proxyIPv6Yes
			}
			if status == proxyIPv6No {
				continue
			}
			if ipv4Control && attempt.code == 1 {
				continue
			}
			allNo = false
		} else {
			var connectTimeout proxyIPv6ConnectTimeout
			var connectHangup proxyIPv6ConnectHangup
			if ipv4Control && (errors.As(attempt.err, &connectTimeout) || errors.As(attempt.err, &connectHangup)) {
				continue
			}
			allNo = false
		}
	}
	if allNo {
		return proxyIPv6No
	}
	return proxyIPv6Unknown
}
