package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

type ipv6StageDials struct {
	dials       proxyIPv6Dials
	connectRuns atomic.Int32
	controlRuns atomic.Int32
	tcpExitRuns atomic.Int32
	udpExitRuns atomic.Int32
}

// newIPv6StageDials builds fake stage dials. connect answers with the given
// reply code or error, control with its error (nil means the IPv4 control
// passed), and the exits with the given addresses or errors.
func newIPv6StageDials(code byte, connectErr error, controlErr error, tcpExit string, tcpErr error, udpExit string, udpErr error) *ipv6StageDials {
	d := &ipv6StageDials{}
	d.dials = proxyIPv6Dials{
		connect: func(context.Context, *connect.ProxySettings, string) (byte, error) {
			d.connectRuns.Add(1)
			return code, connectErr
		},
		control: func(context.Context, *connect.ProxySettings, string) (byte, error) {
			d.controlRuns.Add(1)
			return 0, controlErr
		},
		tcpExit: func(context.Context, *connect.ProxySettings) (string, error) {
			d.tcpExitRuns.Add(1)
			return tcpExit, tcpErr
		},
		udpExit: func(context.Context, *connect.ProxySettings) (string, error) {
			d.udpExitRuns.Add(1)
			return udpExit, udpErr
		},
	}
	return d
}

func TestRunProxyIPv6Stage(t *testing.T) {
	stubIPv6ConfirmWait(t)
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	now := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	timeout := proxyIPv6ConnectTimeout{errors.New("connect reply timeout")}
	other := errors.New("proxy refused")

	tests := []struct {
		name         string
		dials        *ipv6StageDials
		wantStatus   proxyIPv6Status
		wantUDP      string
		wantInterval time.Duration
		wantTCPExit  string
		wantUDPExit  string
		wantControl  bool
		wantStage23  bool
	}{
		{
			name:         "ipv6 reachable and the udp exit matches",
			dials:        newIPv6StageDials(0, nil, nil, "2001:db8::1", nil, "2001:db8::1", nil),
			wantStatus:   proxyIPv6Yes,
			wantUDP:      "yes",
			wantInterval: 12 * time.Hour,
			wantTCPExit:  "2001:db8::1",
			wantUDPExit:  "2001:db8::1",
			wantStage23:  true,
		},
		{
			name:         "connection refused by the target still proves ipv6",
			dials:        newIPv6StageDials(5, nil, nil, "2001:db8::1", nil, "2001:db8::1", nil),
			wantStatus:   proxyIPv6Yes,
			wantUDP:      "yes",
			wantInterval: 12 * time.Hour,
			wantTCPExit:  "2001:db8::1",
			wantUDPExit:  "2001:db8::1",
			wantStage23:  true,
		},
		{
			name:         "udp exit differs from the tcp exit",
			dials:        newIPv6StageDials(0, nil, nil, "2001:db8::1", nil, "2001:db8::2", nil),
			wantStatus:   proxyIPv6Yes,
			wantUDP:      "mismatch",
			wantInterval: 12 * time.Hour,
			wantTCPExit:  "2001:db8::1",
			wantUDPExit:  "2001:db8::2",
			wantStage23:  true,
		},
		{
			name:         "tcp ipv6 works but the tcp exit lookup fails",
			dials:        newIPv6StageDials(0, nil, nil, "", other, "2001:db8::1", nil),
			wantStatus:   proxyIPv6Yes,
			wantUDP:      "unknown",
			wantInterval: time.Hour, // the UDP exit is not known: retry soon
			wantStage23:  true,
		},
		{
			name:         "tcp ipv6 works but the udp stun lookup fails",
			dials:        newIPv6StageDials(0, nil, nil, "2001:db8::1", nil, "", other),
			wantStatus:   proxyIPv6Yes,
			wantUDP:      "unknown",
			wantInterval: time.Hour, // the UDP exit is not known: retry soon
			wantTCPExit:  "2001:db8::1",
			wantStage23:  true,
		},
		{
			name:         "network unreachable reply means no, with no later stages",
			dials:        newIPv6StageDials(3, nil, nil, "2001:db8::1", nil, "2001:db8::1", nil),
			wantStatus:   proxyIPv6No,
			wantUDP:      "unknown",
			wantInterval: 24 * time.Hour,
		},
		{
			name:         "ruleset refusal means no without ipv4 control",
			dials:        newIPv6StageDials(2, nil, nil, "", nil, "", nil),
			wantStatus:   proxyIPv6No,
			wantUDP:      "unknown",
			wantInterval: 24 * time.Hour,
			wantControl:  false,
		},
		{
			name:         "timeout with a working ipv4 control means no",
			dials:        newIPv6StageDials(0, timeout, nil, "", nil, "", nil),
			wantStatus:   proxyIPv6No,
			wantUDP:      "unknown",
			wantInterval: 24 * time.Hour,
			wantControl:  true,
		},
		{
			name:         "timeout with a failing ipv4 control stays unknown",
			dials:        newIPv6StageDials(0, timeout, other, "", nil, "", nil),
			wantStatus:   proxyIPv6Unknown,
			wantUDP:      "unknown",
			wantInterval: time.Hour,
			wantControl:  true,
		},
		{
			name:         "a refused connection to the proxy stays unknown",
			dials:        newIPv6StageDials(0, other, nil, "", nil, "", nil),
			wantStatus:   proxyIPv6Unknown,
			wantUDP:      "unknown",
			wantInterval: time.Hour,
			wantControl:  false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, measured := runProxyIPv6Stage(context.Background(), settings, proxyIPv6Result{}, now, tt.dials.dials)
			if !measured {
				t.Fatal("the stage reported no measurement")
			}
			if result.Status != tt.wantStatus || result.UDP != tt.wantUDP || result.Interval != tt.wantInterval {
				t.Fatalf("result = %+v, want status %v udp %q interval %v", result, tt.wantStatus, tt.wantUDP, tt.wantInterval)
			}
			if result.TCPExit != tt.wantTCPExit || result.UDPExit != tt.wantUDPExit {
				t.Fatalf("exits = %q %q, want %q %q", result.TCPExit, result.UDPExit, tt.wantTCPExit, tt.wantUDPExit)
			}
			if result.Source != "measured" || !result.At.Equal(now) {
				t.Fatalf("source or time wrong: %+v", result)
			}
			if got := tt.dials.controlRuns.Load() > 0; got != tt.wantControl {
				t.Fatalf("control ran = %v, want %v", got, tt.wantControl)
			}
			if got := tt.dials.tcpExitRuns.Load() > 0; got != tt.wantStage23 {
				t.Fatalf("exit lookups ran = %v, want %v", got, tt.wantStage23)
			}
		})
	}
}

func TestRunProxyIPv6StageKeepsThePreviousResultWhenCancelled(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	now := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	previous := proxyIPv6Result{Status: proxyIPv6Yes, Source: "measured", At: now.Add(-13 * time.Hour), Interval: 12 * time.Hour}
	d := newIPv6StageDials(3, nil, nil, "", nil, "", nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result, measured := runProxyIPv6Stage(ctx, settings, previous, now, d.dials)
	if measured || result != previous {
		t.Fatalf("a cancelled stage returned %+v, %v", result, measured)
	}
	if d.connectRuns.Load() != 0 {
		t.Fatal("a cancelled stage still dialed")
	}
}

func TestRunProxyIPv6StageDoublesAStableInterval(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	now := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	d := newIPv6StageDials(3, nil, nil, "", nil, "", nil)
	first, _ := runProxyIPv6Stage(context.Background(), settings, proxyIPv6Result{}, now, d.dials)
	second, _ := runProxyIPv6Stage(context.Background(), settings, first, now.Add(first.Interval), d.dials)
	if second.Interval != 48*time.Hour {
		t.Fatalf("second no answer interval = %v, want 48h", second.Interval)
	}
	third, _ := runProxyIPv6Stage(context.Background(), settings, second, now.Add(72*time.Hour), d.dials)
	if third.Interval != 96*time.Hour {
		t.Fatalf("third no answer interval = %v, want 96h", third.Interval)
	}
	// a changed answer starts again from the base interval
	changed := newIPv6StageDials(0, nil, nil, "2001:db8::1", nil, "2001:db8::1", nil)
	back, _ := runProxyIPv6Stage(context.Background(), settings, third, now.Add(200*time.Hour), changed.dials)
	if back.Status != proxyIPv6Yes || back.Interval != 12*time.Hour {
		t.Fatalf("a changed answer gave %+v", back)
	}
}

// Only a reply that proves forwarding counts as the IPv4 control.
func TestIPv4ControlNeedsAReplyThatProvesForwarding(t *testing.T) {
	stubIPv6ConfirmWait(t)
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	now := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	timeout := proxyIPv6ConnectTimeout{errors.New("connect reply timeout")}
	for _, test := range []struct {
		code byte
		want proxyIPv6Status
	}{
		{0, proxyIPv6No},      // forwarded: an IPv6 timeout is a real answer
		{5, proxyIPv6No},      // refused by the target: the proxy still forwarded
		{2, proxyIPv6Unknown}, // not allowed by the ruleset: it forwarded nothing
		{3, proxyIPv6Unknown}, // network unreachable
		{1, proxyIPv6Unknown}, // general failure
	} {
		d := newIPv6StageDials(0, timeout, nil, "", nil, "", nil)
		code := test.code
		d.dials.control = func(context.Context, *connect.ProxySettings, string) (byte, error) { return code, nil }
		result, _ := runProxyIPv6Stage(context.Background(), settings, proxyIPv6Result{}, now, d.dials)
		if result.Status != test.want {
			t.Fatalf("control reply %d gave %v, want %v", code, result.Status, test.want)
		}
	}
}

// A run cut short by its context keeps the previous result.
func TestRunProxyIPv6StageCancelledDuringTheFirstDialKeepsThePreviousResult(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	now := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	previous := proxyIPv6Result{Status: proxyIPv6Yes, Source: "measured", UDP: "yes", At: now.Add(-13 * time.Hour), Interval: 12 * time.Hour}
	ctx, cancel := context.WithCancel(context.Background())
	d := newIPv6StageDials(0, nil, nil, "", nil, "", nil)
	d.dials.connect = func(context.Context, *connect.ProxySettings, string) (byte, error) {
		cancel()
		return 0, errors.New("context canceled")
	}
	result, measured := runProxyIPv6Stage(ctx, settings, previous, now, d.dials)
	if measured || result != previous {
		t.Fatalf("a cancelled run returned %+v, %v", result, measured)
	}
}

func TestResolveProxyIPv6UDPAddr(t *testing.T) {
	ctx := context.Background()
	addr, err := resolveProxyIPv6UDPAddr(ctx, "[2001:db8::1]:3478")
	if err != nil || addr.Port != 3478 || addr.IP.String() != "2001:db8::1" {
		t.Fatalf("literal = %v, %v", addr, err)
	}
	for _, bad := range []string{"192.0.2.1:3478", "[2001:db8::1]", "[2001:db8::1]:0", "[2001:db8::1]:70000", "[2001:db8::1]:x"} {
		if _, err := resolveProxyIPv6UDPAddr(ctx, bad); err == nil {
			t.Fatalf("%q was accepted", bad)
		}
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := resolveProxyIPv6UDPAddr(cancelled, "stun.invalid:3478"); err == nil {
		t.Fatal("a cancelled lookup returned an address")
	}
}

// deadlineCtx is a context whose deadline fires when the test says so, so the
// test does not depend on how long the stage setup takes: a real budget can be
// spent before the stage reaches the exit lookups.
type deadlineCtx struct {
	context.Context
	done chan struct{}
}

func (c *deadlineCtx) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *deadlineCtx) Done() <-chan struct{}       { return c.done }
func (c *deadlineCtx) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

// A stage whose exit lookups both finished before the deadline keeps the udp
// result. Only an answer that was not finished is unknown.
func TestRunProxyIPv6StageKeepsACompletedUdpExitAtTheDeadline(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	now := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	ctx := &deadlineCtx{Context: context.Background(), done: make(chan struct{})}
	d := newIPv6StageDials(0, nil, nil, "2001:db8::1", nil, "2001:db8::1", nil)
	// the udp exit completes with a matching address, and the deadline fires as
	// it returns
	d.dials.udpExit = func(context.Context, *connect.ProxySettings) (string, error) {
		close(ctx.done)
		return "2001:db8::1", nil
	}
	result, ok := runProxyIPv6Stage(ctx, settings, proxyIPv6Result{}, now, d.dials)
	if !ok {
		t.Fatal("the stage reported nothing")
	}
	if result.UDP != "yes" {
		t.Fatalf("udp = %q, want yes: a completed exit pair must survive the stage deadline", result.UDP)
	}
}

func TestProxyIPv6AAAACacheHitAndExpiry(t *testing.T) {
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	var lookups atomic.Int32
	cache := newProxyIPv6AAAACache(10*time.Minute, func() time.Time { return now }, func(_ context.Context, host string) ([]net.IPAddr, error) {
		lookups.Add(1)
		return []net.IPAddr{
			{IP: net.ParseIP("192.0.2.1")},
			{IP: net.ParseIP("2001:db8::10")},
		}, nil
	})

	ips, err := cache.resolve(context.Background(), "api6.ipify.org")
	if err != nil || len(ips) != 1 || ips[0].String() != "2001:db8::10" || lookups.Load() != 1 {
		t.Fatalf("first resolve = %v, %v, lookups=%d", ips, err, lookups.Load())
	}

	// Within TTL: cached hit.
	now = now.Add(9 * time.Minute)
	ips, err = cache.resolve(context.Background(), "api6.ipify.org")
	if err != nil || len(ips) != 1 || lookups.Load() != 1 {
		t.Fatalf("cached resolve = %v, %v, lookups=%d", ips, err, lookups.Load())
	}

	// Past TTL: re-queries.
	now = now.Add(2 * time.Minute)
	ips, err = cache.resolve(context.Background(), "api6.ipify.org")
	if err != nil || len(ips) != 1 || lookups.Load() != 2 {
		t.Fatalf("expired resolve = %v, %v, lookups=%d", ips, err, lookups.Load())
	}
}

func TestProxyIPv6TCPExitFallbackToSecondaryHost(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	hosts := []string{"api6.ipify.org", "ipv6.icanhazip.com"}
	resolve := func(_ context.Context, host string) ([]net.IP, error) {
		if host == "api6.ipify.org" {
			return []net.IP{net.ParseIP("2001:db8::1")}, nil
		}
		return []net.IP{net.ParseIP("2001:db8::2")}, nil
	}
	var dialedHosts []string
	dial := func(_ context.Context, _, _ string) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			var greet [3]byte
			if _, err := io.ReadFull(server, greet[:]); err != nil {
				return
			}
			_, _ = server.Write([]byte{5, 0})
			var req [22]byte
			if _, err := io.ReadFull(server, req[:]); err != nil {
				return
			}
			_, _ = server.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})
			httpReq, err := http.ReadRequest(bufio.NewReader(server))
			if err != nil {
				return
			}
			dialedHosts = append(dialedHosts, httpReq.Host)
			if httpReq.Host == "api6.ipify.org" {
				_, _ = fmt.Fprint(server, "HTTP/1.0 503 Service Unavailable\r\nContent-Length: 0\r\n\r\n")
				return
			}
			body := "2001:db8::77\n"
			_, _ = fmt.Fprintf(server, "HTTP/1.0 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
		}()
		return client, nil
	}

	exit, err := proxyIPv6TCPExitWith(context.Background(), settings, hosts, resolve, dial)
	if err != nil || exit != "2001:db8::77" {
		t.Fatalf("got %q, %v; want 2001:db8::77, nil", exit, err)
	}
	if len(dialedHosts) != 2 || dialedHosts[0] != "api6.ipify.org" || dialedHosts[1] != "ipv6.icanhazip.com" {
		t.Fatalf("dialed hosts = %v, want [api6.ipify.org ipv6.icanhazip.com]", dialedHosts)
	}
}

func TestProxyIPv6STUNExitClassification(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	servers := []string{"[2001:db8::1]:19302", "[2001:db8::2]:3478"}
	openOK := func(context.Context, *connect.ProxySettings) (net.PacketConn, error) {
		return &ipv6STUNPacketConn{}, nil
	}
	resolveOK := func(_ context.Context, server string) (*net.UDPAddr, error) {
		return resolveProxyIPv6UDPAddr(context.Background(), server)
	}
	stunFail := func(context.Context, net.PacketConn, *net.UDPAddr) (string, error) {
		return "", errors.New("timeout")
	}

	t.Run("fresh IPv4 ok plus both IPv6 STUN silent returns udp no", func(t *testing.T) {
		ctx := withIPv4UDPStatus(context.Background(), proxyUDPOK)
		_, err := proxyIPv6STUNExitWith(ctx, settings, servers, openOK, resolveOK, stunFail, func(context.Context, net.PacketConn) bool {
			t.Fatal("stunV4Alive should not run when IPv4 UDP is freshly ok")
			return false
		})
		var udpNo proxyIPv6UDPNoError
		if !errors.As(err, &udpNo) {
			t.Fatalf("got err %v, want proxyIPv6UDPNoError", err)
		}
	})

	t.Run("unknown IPv4 plus live IPv4 STUN alive plus both IPv6 STUN silent returns udp no", func(t *testing.T) {
		var v4Called atomic.Int32
		_, err := proxyIPv6STUNExitWith(context.Background(), settings, servers, openOK, resolveOK, stunFail, func(context.Context, net.PacketConn) bool {
			v4Called.Add(1)
			return true
		})
		var udpNo proxyIPv6UDPNoError
		if !errors.As(err, &udpNo) || v4Called.Load() != 1 {
			t.Fatalf("got err %v, v4Called=%d; want proxyIPv6UDPNoError and v4Called=1", err, v4Called.Load())
		}
	})

	t.Run("unproven relay plus both IPv6 STUN silent stays unknown", func(t *testing.T) {
		_, err := proxyIPv6STUNExitWith(context.Background(), settings, servers, openOK, resolveOK, stunFail, func(context.Context, net.PacketConn) bool {
			return false
		})
		var udpNo proxyIPv6UDPNoError
		if err == nil || errors.As(err, &udpNo) {
			t.Fatalf("got err %v, want plain error (unknown)", err)
		}
	})

	t.Run("DNS failure on one STUN server stays unknown", func(t *testing.T) {
		ctx := withIPv4UDPStatus(context.Background(), proxyUDPOK)
		resolveOneFail := func(_ context.Context, server string) (*net.UDPAddr, error) {
			if server == servers[0] {
				return nil, errors.New("dns failure")
			}
			return resolveProxyIPv6UDPAddr(context.Background(), server)
		}
		_, err := proxyIPv6STUNExitWith(ctx, settings, servers, openOK, resolveOneFail, stunFail, nil)
		var udpNo proxyIPv6UDPNoError
		if err == nil || errors.As(err, &udpNo) {
			t.Fatalf("got err %v, want plain error (unknown)", err)
		}
	})

	t.Run("deadline exceeded during STUN stays unknown", func(t *testing.T) {
		ctx := &deadlineCtx{Context: withIPv4UDPStatus(context.Background(), proxyUDPOK), done: make(chan struct{})}
		stunDeadline := func(context.Context, net.PacketConn, *net.UDPAddr) (string, error) {
			close(ctx.done)
			return "", context.DeadlineExceeded
		}
		_, err := proxyIPv6STUNExitWith(ctx, settings, servers, openOK, resolveOK, stunDeadline, nil)
		var udpNo proxyIPv6UDPNoError
		if !errors.Is(err, context.DeadlineExceeded) || errors.As(err, &udpNo) {
			t.Fatalf("got err %v, want context.DeadlineExceeded", err)
		}
	})
}

func TestRunProxyIPv6StageStages23GetOwnBudget(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

	var stage1Deadline, stage2Deadline, stage3Deadline time.Time
	clock := time.Now()
	oldClock := proxyIPv6StageNow
	proxyIPv6StageNow = func() time.Time { return clock }
	t.Cleanup(func() { proxyIPv6StageNow = oldClock })
	dials := proxyIPv6Dials{
		connect: func(ctx context.Context, _ *connect.ProxySettings, _ string) (byte, error) {
			stage1Deadline, _ = ctx.Deadline()
			clock = clock.Add(time.Second)
			return 0x00, nil
		},
		tcpExit: func(ctx context.Context, _ *connect.ProxySettings) (string, error) {
			stage2Deadline, _ = ctx.Deadline()
			clock = clock.Add(time.Second)
			return "2001:db8::1", nil
		},
		udpExit: func(ctx context.Context, _ *connect.ProxySettings) (string, error) {
			stage3Deadline, _ = ctx.Deadline()
			return "2001:db8::1", nil
		},
	}

	res, ok := runProxyIPv6Stage(context.Background(), settings, proxyIPv6Result{}, now, dials)
	if !ok || res.Status != proxyIPv6Yes || res.UDP != "yes" {
		t.Fatalf("got %+v, %v; want yes/yes", res, ok)
	}
	if stage1Deadline.IsZero() || stage2Deadline.IsZero() {
		t.Fatalf("expected non-zero deadlines: stage1=%v stage2=%v", stage1Deadline, stage2Deadline)
	}
	if !stage2Deadline.After(stage1Deadline) || !stage3Deadline.After(stage2Deadline) {
		t.Fatalf("stage deadlines are not independent: %v, %v, %v", stage1Deadline, stage2Deadline, stage3Deadline)
	}
}
