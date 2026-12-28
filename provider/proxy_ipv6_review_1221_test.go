package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

func TestIPv6ReviewHangupErrors(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{io.EOF, true}, {syscall.ECONNRESET, true},
		{fmt.Errorf("wrapped: %w", syscall.Errno(10054)), true},
		{syscall.Errno(10053), true},
		{fmt.Errorf("wrapped: %w", syscall.Errno(10053)), true},
		{errors.New("other"), false},
	} {
		if got := isProxyIPv6ConnectHangupErr(tc.err); got != tc.want {
			t.Errorf("%v: got %v, want %v", tc.err, got, tc.want)
		}
	}
}

func TestIPv6ReviewTCPExitObservationTime(t *testing.T) {
	now := time.Now()
	r := proxyIPv6Result{TCPExit: "2001:db8::1", At: now.Add(-time.Hour)}
	if _, _, ok := r.freshTCPExit(now); ok {
		t.Fatal("restored exit without observation time was reused")
	}
	r.tcpExitAt = now.Add(-proxyTCPExitMaxAge)
	if _, _, ok := r.freshTCPExit(now); ok {
		t.Fatal("expired observation was reused")
	}
	r.tcpExitAt = now.Add(-time.Hour)
	if _, at, ok := r.freshTCPExit(now); !ok || !at.Equal(r.tcpExitAt) {
		t.Fatal("fresh observation was not reused")
	}
}

func TestIPv6ReviewUDPWithoutTCPExit(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	for _, tc := range []struct {
		name   string
		v4     bool
		udpErr error
		want   string
		calls  int32
	}{
		{"relay unavailable", true, nil, "no", 0},
		{"associate refusal without tcp exit", false, proxyIPv6UDPNoError{error: errors.New("refused"), refused: true}, "no", 1},
		{"stun silence without tcp exit", false, proxyIPv6UDPNoError{error: errors.New("timeout")}, "unknown", 1},
		{"inconclusive", false, errors.New("timeout"), "unknown", 1},
		{"udp exit alone", false, nil, "unknown", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newIPv6StageDials(0, nil, nil, "", errors.New("TCP exit failed"), "2001:db8::1", tc.udpErr)
			ctx := context.Background()
			if tc.v4 {
				ctx = withIPv4UDPEvidence(ctx, ipv4UDPEvidence{status: proxyUDPNoRelay, relayUnavailable: true, expires: proxyIPv6StageNow().Add(proxyIPv4UDPProofMaxAge)})
			}
			got, ok := runProxyIPv6Stage(ctx, settings, proxyIPv6Result{}, time.Now(), d.dials)
			if !ok || got.UDP != tc.want || got.TCPExit != "" || got.UDPExit != "" || d.udpExitRuns.Load() != tc.calls {
				t.Fatalf("got %+v measured=%v calls=%d", got, ok, d.udpExitRuns.Load())
			}
		})
	}
}

// Stage 3 STUN silence only means udp no when Stage 2 proved the IPv6 TCP exit.
// Without that TCP exit the answer stays unknown even if the relay looked good.
func TestIPv6ReviewStage3SilentStunWithoutTcpExitStaysUnknown(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	d := newIPv6StageDials(0, nil, nil, "", errors.New("TCP exit failed"), "", proxyIPv6UDPNoError{error: errors.New("stun timeout")})
	res, ok := runProxyIPv6Stage(context.Background(), settings, proxyIPv6Result{}, now, d.dials)
	if !ok || res.Status != proxyIPv6Yes || res.UDP != "unknown" || res.TCPExit != "" || res.UDPExit != "" {
		t.Fatalf("got %+v, %v; want yes with udp unknown", res, ok)
	}
	if d.udpExitRuns.Load() != 1 {
		t.Fatalf("udp exit runs = %d, want 1", d.udpExitRuns.Load())
	}
}

func TestIPv6ReviewIPv4ResolverContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	called := false
	_, err := resolveProxyIPv4UDPAddrWith(ctx, "stun.example:3478", func(got context.Context, network, host string) ([]net.IP, error) {
		called = true
		if got != ctx || network != "ip4" || host != "stun.example" {
			t.Fatal("wrong lookup arguments")
		}
		cancel()
		return nil, got.Err()
	})
	if !called || !errors.Is(err, context.Canceled) {
		t.Fatalf("called=%v err=%v", called, err)
	}
}

func TestIPv6ReviewIPv4StatusExpiresWaitingForSlot(t *testing.T) {
	oldState := globalControlState
	globalControlState = newControlState()
	t.Cleanup(func() { globalControlState = oldState })
	if err := globalControlState.set("proxy_ipv6_probe", "on"); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	for _, tc := range []struct {
		name        string
		at          time.Time
		wantPresent bool
		wantStatus  proxyUDPStatus
	}{
		{
			// Starts at 4m59s and the dispatch clock advances two seconds, so
			// the five minute proof limit (not the 24 hour status TTL) is what
			// drops it while waiting for a slot.
			name:        "proof past five minutes while waiting for a slot is dropped",
			at:          now.Add(-proxyIPv4UDPProofMaxAge + time.Second),
			wantPresent: false,
		},
		{
			name:        "fresh status attaches to the probe context",
			at:          now.Add(-time.Minute),
			wantPresent: true,
			wantStatus:  proxyUDPOK,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newProxyUDPCheckStore(nil)
			store.entries[settings.Key()] = &proxyUDPCheckEntry{result: proxyUDPResult{Status: proxyUDPOK}, at: tc.at}
			var ticks atomic.Int32
			started := make(chan struct{})
			oldClock := ipv6DispatchNow
			ipv6DispatchNow = func() time.Time {
				if ticks.Add(1) == 1 {
					close(started)
					return now
				}
				return now.Add(2 * time.Second)
			}
			t.Cleanup(func() { ipv6DispatchNow = oldClock })
			seen := make(chan proxyUDPStatus, 1)
			present := make(chan bool, 1)
			store.ipv6Probe = func(ctx context.Context, _ *connect.ProxySettings, _ proxyIPv6Result, at time.Time, _ proxyIPv6Dials) (proxyIPv6Result, bool) {
				status, ok := ipv4UDPStatusFromContext(ctx)
				seen <- status
				present <- ok
				return proxyIPv6Result{}.measured(at, proxyIPv6Yes, "unknown", "", ""), true
			}
			slots := make(chan struct{}, 1)
			slots <- struct{}{}
			ctx := withScanSlots(withIPv6Sweep(withForceCheck(withScanStages(context.Background(), proxyScanStages{IPv6: true}))), slots)
			done := make(chan bool, 1)
			go func() { done <- store.refreshIPv6(ctx, settings, settings.Key(), now) }()
			<-started
			<-slots
			<-done
			gotStatus, gotPresent := <-seen, <-present
			if gotPresent != tc.wantPresent {
				t.Fatalf("status present = %v, want %v", gotPresent, tc.wantPresent)
			}
			if tc.wantPresent && gotStatus != tc.wantStatus {
				t.Fatalf("status = %v, want %v", gotStatus, tc.wantStatus)
			}
		})
	}
}

// A cached IPv4 OK older than a few minutes is not live proof for the IPv6
// stage: it must be dropped so Stage 3 runs its own live IPv4 STUN check.
func TestIPv6ReviewStaleIPv4OKIsNotLiveProof(t *testing.T) {
	oldState := globalControlState
	globalControlState = newControlState()
	t.Cleanup(func() { globalControlState = oldState })
	if err := globalControlState.set("proxy_ipv6_probe", "on"); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	store := newProxyUDPCheckStore(nil)
	store.entries[settings.Key()] = &proxyUDPCheckEntry{result: proxyUDPResult{Status: proxyUDPOK}, at: now.Add(-(proxyIPv4UDPProofMaxAge + time.Minute))}
	seen := make(chan bool, 1)
	store.ipv6Probe = func(ctx context.Context, _ *connect.ProxySettings, _ proxyIPv6Result, at time.Time, _ proxyIPv6Dials) (proxyIPv6Result, bool) {
		_, ok := ipv4UDPStatusFromContext(ctx)
		seen <- ok
		return proxyIPv6Result{}.measured(at, proxyIPv6Yes, "unknown", "", ""), true
	}
	slots := make(chan struct{}, 1)
	slots <- struct{}{}
	ctx := withScanSlots(withIPv6Sweep(withForceCheck(withScanStages(context.Background(), proxyScanStages{IPv6: true}))), slots)
	done := make(chan bool, 1)
	go func() { done <- store.refreshIPv6(ctx, settings, settings.Key(), now) }()
	<-slots
	if !<-done {
		t.Fatal("refreshIPv6 reported no completion")
	}
	if <-seen {
		t.Fatal("a stale IPv4 OK reached the IPv6 probe as live proof")
	}
}

func stubIPv6ConfirmWait(t *testing.T) *atomic.Int32 {
	t.Helper()
	oldWait := proxyIPv6ConfirmWait
	var calls atomic.Int32
	proxyIPv6ConfirmWait = func(context.Context, time.Duration) error {
		calls.Add(1)
		return nil
	}
	t.Cleanup(func() { proxyIPv6ConfirmWait = oldWait })
	return &calls
}

// A single soft Stage 1 failure under load must not record a hard no: it
// requires a second negative pass after the confirmation pause.
func TestIPv6ReviewStage1SoftFailureNeedsSecondObservation(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

	t.Run("transient soft failure recovers on the confirmation pass", func(t *testing.T) {
		oldWait := proxyIPv6ConfirmWait
		var waits atomic.Int32
		proxyIPv6ConfirmWait = func(_ context.Context, delay time.Duration) error {
			if delay != proxyIPv6ConfirmDelay || delay <= 0 {
				t.Errorf("confirmation delay = %v, want %v", delay, proxyIPv6ConfirmDelay)
			}
			waits.Add(1)
			return nil
		}
		t.Cleanup(func() { proxyIPv6ConfirmWait = oldWait })
		var connectCalls, controlCalls atomic.Int32
		dials := proxyIPv6Dials{
			connect: func(context.Context, *connect.ProxySettings, string) (byte, error) {
				// first pass: both targets answer 0x01; second pass: first target answers 0x00
				if connectCalls.Add(1) <= 2 {
					return 0x01, nil
				}
				return 0x00, nil
			},
			control: func(context.Context, *connect.ProxySettings, string) (byte, error) {
				controlCalls.Add(1)
				return 0x00, nil
			},
			tcpExit: func(context.Context, *connect.ProxySettings) (string, error) {
				return "2001:db8::1", nil
			},
			udpExit: func(context.Context, *connect.ProxySettings) (string, error) {
				return "2001:db8::1", nil
			},
		}
		res, ok := runProxyIPv6Stage(context.Background(), settings, proxyIPv6Result{}, now, dials)
		if !ok || res.Status != proxyIPv6Yes || res.UDP != "yes" {
			t.Fatalf("got %+v, %v; want yes/yes", res, ok)
		}
		if connectCalls.Load() != 3 || controlCalls.Load() != 1 || waits.Load() != 1 {
			t.Fatalf("connect=%d control=%d waits=%d, want 3,1,1", connectCalls.Load(), controlCalls.Load(), waits.Load())
		}
	})

	t.Run("two soft passes record no after the pause", func(t *testing.T) {
		waits := stubIPv6ConfirmWait(t)
		var connectCalls, controlCalls, exitCalls atomic.Int32
		dials := proxyIPv6Dials{
			connect: func(context.Context, *connect.ProxySettings, string) (byte, error) {
				connectCalls.Add(1)
				return 0x01, nil
			},
			control: func(context.Context, *connect.ProxySettings, string) (byte, error) {
				controlCalls.Add(1)
				return 0x00, nil
			},
			tcpExit: func(context.Context, *connect.ProxySettings) (string, error) {
				exitCalls.Add(1)
				return "2001:db8::1", nil
			},
			udpExit: func(context.Context, *connect.ProxySettings) (string, error) {
				exitCalls.Add(1)
				return "2001:db8::1", nil
			},
		}
		res, ok := runProxyIPv6Stage(context.Background(), settings, proxyIPv6Result{}, now, dials)
		if !ok || res.Status != proxyIPv6No || res.UDP != "unknown" {
			t.Fatalf("got %+v, %v; want no/unknown", res, ok)
		}
		if connectCalls.Load() != 4 || controlCalls.Load() != 1 || waits.Load() != 1 {
			t.Fatalf("connect=%d control=%d waits=%d, want 4,1,1", connectCalls.Load(), controlCalls.Load(), waits.Load())
		}
		if exitCalls.Load() != 0 {
			t.Fatalf("stage 2/3 ran %d times after a no, want 0", exitCalls.Load())
		}
	})

	t.Run("deterministic ruleset refusal confirms and stays immediate", func(t *testing.T) {
		waits := stubIPv6ConfirmWait(t)
		var connectCalls, controlCalls atomic.Int32
		dials := proxyIPv6Dials{
			connect: func(context.Context, *connect.ProxySettings, string) (byte, error) {
				connectCalls.Add(1)
				return 0x02, nil
			},
			control: func(context.Context, *connect.ProxySettings, string) (byte, error) {
				controlCalls.Add(1)
				return 0x00, nil
			},
		}
		res, ok := runProxyIPv6Stage(context.Background(), settings, proxyIPv6Result{}, now, dials)
		if !ok || res.Status != proxyIPv6No {
			t.Fatalf("got %+v, %v; want no", res, ok)
		}
		if connectCalls.Load() != 4 || controlCalls.Load() != 0 || waits.Load() != 0 {
			t.Fatalf("connect=%d control=%d waits=%d, want 4,0,0 (two targets plus two confirmations)", connectCalls.Load(), controlCalls.Load(), waits.Load())
		}
	})
}

// Stage 2 bounds each address attempt and interleaves the hosts, so a slow
// first service cannot exhaust the stage budget before the fallback is tried.
func TestIPv6ReviewStage2BoundsEachAddressAndInterleavesHosts(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	hosts := []string{"api6.example", "ipv6.example"}
	type attempt struct {
		hasDeadline bool
		remaining   time.Duration
	}
	var mu sync.Mutex
	var resolveAttempts []attempt
	resolve := func(ctx context.Context, host string) ([]net.IP, error) {
		deadline, hasDeadline := ctx.Deadline()
		remaining := time.Duration(0)
		if hasDeadline {
			remaining = time.Until(deadline)
		}
		mu.Lock()
		resolveAttempts = append(resolveAttempts, attempt{hasDeadline: hasDeadline, remaining: remaining})
		mu.Unlock()
		if host == "api6.example" {
			return []net.IP{
				net.ParseIP("2001:db8:1::1"),
				net.ParseIP("2001:db8:1::2"),
				net.ParseIP("2001:db8:1::3"),
			}, nil
		}
		return []net.IP{net.ParseIP("2001:db8:2::1")}, nil
	}
	var dialed []string
	var attempts []attempt
	var wg sync.WaitGroup
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		deadline, hasDeadline := ctx.Deadline()
		remaining := time.Duration(0)
		if hasDeadline {
			remaining = time.Until(deadline)
		}
		mu.Lock()
		attempts = append(attempts, attempt{hasDeadline: hasDeadline, remaining: remaining})
		mu.Unlock()
		client, server := net.Pipe()
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer server.Close()
			var greet [3]byte
			if _, err := io.ReadFull(server, greet[:]); err != nil {
				return
			}
			if _, err := server.Write([]byte{5, 0}); err != nil {
				return
			}
			var req [22]byte
			if _, err := io.ReadFull(server, req[:]); err != nil {
				return
			}
			mu.Lock()
			dialed = append(dialed, net.IP(req[4:20]).String())
			mu.Unlock()
			_, _ = server.Write([]byte{5, 1, 0, 1, 0, 0, 0, 0, 0, 0})
		}()
		return client, nil
	}
	if _, err := proxyIPv6TCPExitWith(context.Background(), settings, hosts, resolve, dial); err == nil {
		t.Fatal("expected every CONNECT to fail")
	}
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	wantOrder := []string{"2001:db8:1::1", "2001:db8:2::1", "2001:db8:1::2", "2001:db8:1::3"}
	if len(dialed) != len(wantOrder) {
		t.Fatalf("dialed = %v, want %v", dialed, wantOrder)
	}
	for i := range wantOrder {
		if dialed[i] != wantOrder[i] {
			t.Fatalf("dialed order = %v, want %v", dialed, wantOrder)
		}
	}
	if len(resolveAttempts) != len(hosts) {
		t.Fatalf("resolve deadline records = %d, want %d (one per lazily resolved host)", len(resolveAttempts), len(hosts))
	}
	if len(attempts) != len(wantOrder) {
		t.Fatalf("attempt deadline records = %d, want %d", len(attempts), len(wantOrder))
	}
	for name, records := range map[string][]attempt{"resolve": resolveAttempts, "dial": attempts} {
		for i, a := range records {
			if !a.hasDeadline {
				t.Fatalf("%s %d context had no deadline, want a bounded per-address deadline", name, i)
			}
			if a.remaining <= proxyIPv6TCPExitAttemptLimit-time.Second || a.remaining > proxyIPv6TCPExitAttemptLimit {
				t.Fatalf("%s %d remaining = %v, want the %v per-address bound", name, i, a.remaining, proxyIPv6TCPExitAttemptLimit)
			}
		}
	}
}

// startUDPAssociateFailProxy serves SOCKS5 UDP ASSOCIATE on loopback and fails
// the association with replyCode, or closes the control connection when
// replyCode is zero.
func startUDPAssociateFailProxy(t *testing.T, replyCode byte) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				var greet [3]byte
				if _, err := io.ReadFull(conn, greet[:]); err != nil {
					return
				}
				if greet != [3]byte{5, 1, 0} {
					return
				}
				if _, err := conn.Write([]byte{5, 0}); err != nil {
					return
				}
				var req [10]byte
				if _, err := io.ReadFull(conn, req[:]); err != nil {
					return
				}
				if replyCode == 0 {
					return
				}
				_, _ = conn.Write([]byte{5, replyCode, 0, 1, 0, 0, 0, 0, 0, 0})
			}()
		}
	}()
	return ln.Addr().String()
}

// An IPv4 relay-open error that is not an ASSOCIATE refusal must keep the
// IPv4 verdict and still run Stage 3, where a working IPv6 relay records yes.
func TestIPv6ReviewTransientIPv4OpenFailureStillRunsStage3(t *testing.T) {
	oldState := globalControlState
	globalControlState = newControlState()
	t.Cleanup(func() { globalControlState = oldState })
	if err := globalControlState.set("proxy_ipv6_probe", "on"); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		reply byte
	}{
		{"associate general failure 0x01", 0x01},
		{"control closed before the associate reply", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings := &connect.ProxySettings{Network: "tcp", Address: startUDPAssociateFailProxy(t, tc.reply)}
			var udpExitCalls atomic.Int32
			store := newProxyUDPCheckStore(checkProxyUDP)
			store.ipv6Probe = func(ctx context.Context, s *connect.ProxySettings, prev proxyIPv6Result, at time.Time, _ proxyIPv6Dials) (proxyIPv6Result, bool) {
				dials := proxyIPv6Dials{
					connect: func(context.Context, *connect.ProxySettings, string) (byte, error) {
						return 0x00, nil
					},
					tcpExit: func(context.Context, *connect.ProxySettings) (string, error) {
						return "2001:db8::1", nil
					},
					udpExit: func(context.Context, *connect.ProxySettings) (string, error) {
						udpExitCalls.Add(1)
						return "2001:db8::1", nil
					},
				}
				return runProxyIPv6Stage(ctx, s, prev, at, dials)
			}
			res := store.Check(withIPv6Sweep(context.Background()), settings, now)
			if res.Status != proxyUDPNoRelay {
				t.Fatalf("IPv4 status = %v, want no_relay", res.Status)
			}
			if udpExitCalls.Load() != 1 {
				t.Fatalf("Stage 3 ran %d times, want 1: a non-refusal IPv4 open error must not skip Stage 3", udpExitCalls.Load())
			}
			cov := store.ipv6Coverage([]string{settings.Key()}, now)
			if cov.Yes != 1 || cov.UDPYes != 1 {
				t.Fatalf("ipv6Coverage = %+v, want Yes=1 UDPYes=1", cov)
			}
		})
	}
}

// newIPv6EvidenceTestStore enables the IPv6 probe and installs one entry.
func newIPv6EvidenceTestStore(t *testing.T, settings *connect.ProxySettings, entry *proxyUDPCheckEntry) *proxyUDPCheckStore {
	t.Helper()
	oldState := globalControlState
	globalControlState = newControlState()
	t.Cleanup(func() { globalControlState = oldState })
	if err := globalControlState.set("proxy_ipv6_probe", "on"); err != nil {
		t.Fatal(err)
	}
	store := newProxyUDPCheckStore(nil)
	store.entries[settings.Key()] = entry
	return store
}

// runRefreshIPv6 runs one forced IPv6 refresh with a free worker slot and the
// supplied dispatch clock.
func runRefreshIPv6(t *testing.T, store *proxyUDPCheckStore, settings *connect.ProxySettings, now time.Time, dispatchNow func() time.Time) bool {
	t.Helper()
	oldClock := ipv6DispatchNow
	ipv6DispatchNow = dispatchNow
	t.Cleanup(func() { ipv6DispatchNow = oldClock })
	slots := make(chan struct{}, 1)
	slots <- struct{}{}
	ctx := withScanSlots(withIPv6Sweep(withForceCheck(withScanStages(context.Background(), proxyScanStages{IPv6: true}))), slots)
	done := make(chan bool, 1)
	go func() { done <- store.refreshIPv6(ctx, settings, settings.Key(), now) }()
	<-slots
	return <-done
}

func storedIPv6(store *proxyUDPCheckStore, key string) proxyIPv6Result {
	store.mu.Lock()
	defer store.mu.Unlock()
	return store.entries[key].ipv6
}

// A reused TCP exit must be checked against the time the probe actually starts
// after waiting for a worker slot, not the sweep's earlier timestamp.
func TestIPv6ReviewTCPExitReuseChecksQueueTime(t *testing.T) {
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	previous := proxyIPv6Result{
		Status: proxyIPv6Yes, Source: "measured", UDP: "yes",
		TCPExit: "2001:db8::1", UDPExit: "2001:db8::1",
		At: now.Add(-time.Hour), Interval: 12 * time.Hour,
		tcpExitAt: now.Add(-(proxyTCPExitMaxAge - time.Second)),
	}
	store := newIPv6EvidenceTestStore(t, settings, &proxyUDPCheckEntry{
		result: proxyUDPResult{Status: proxyUDPOK, TCPExit: "2001:db8::1"},
		at:     now,
		ipv6:   previous,
	})
	var tcpExitCalls atomic.Int32
	store.ipv6Probe = func(ctx context.Context, s *connect.ProxySettings, prev proxyIPv6Result, at time.Time, _ proxyIPv6Dials) (proxyIPv6Result, bool) {
		dials := proxyIPv6Dials{
			connect: func(context.Context, *connect.ProxySettings, string) (byte, error) { return 0x00, nil },
			tcpExit: func(context.Context, *connect.ProxySettings) (string, error) {
				tcpExitCalls.Add(1)
				return "2001:db8::2", nil
			},
			udpExit: func(context.Context, *connect.ProxySettings) (string, error) {
				// Match whichever TCP exit the stage used, so only the lookup
				// count shows whether the cached exit was reused.
				if tcpExitCalls.Load() == 0 {
					return "2001:db8::1", nil
				}
				return "2001:db8::2", nil
			},
		}
		return runProxyIPv6Stage(ctx, s, prev, at, dials)
	}
	var ticks atomic.Int32
	dispatchNow := func() time.Time {
		if ticks.Add(1) == 1 {
			return now
		}
		return now.Add(2 * time.Second)
	}
	if !runRefreshIPv6(t, store, settings, now, dispatchNow) {
		t.Fatal("refreshIPv6 reported no completion")
	}
	if tcpExitCalls.Load() != 1 {
		t.Fatalf("TCP exit lookups = %d, want 1: the reused exit expired while the refresh waited for a slot", tcpExitCalls.Load())
	}
	if got := storedIPv6(store, settings.Key()); got.TCPExit != "2001:db8::2" || got.UDP != "yes" {
		t.Fatalf("stored ipv6 = %+v, want fresh TCP exit 2001:db8::2 with udp yes", got)
	}
}

// The cached IPv4 proof can expire while Stage 2 runs; the Stage 3 shortcut
// must then be skipped and Stage 3 decides on its own evidence.
func TestIPv6ReviewIPv4ProofExpiryDuringStage2SkipsShortcut(t *testing.T) {
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	store := newIPv6EvidenceTestStore(t, settings, &proxyUDPCheckEntry{
		result: proxyUDPResult{Status: proxyUDPNoRelay, relayUnavailable: true},
		at:     now.Add(-(proxyIPv4UDPProofMaxAge - time.Second)),
	})
	oldStageNow := proxyIPv6StageNow
	clock := time.Now()
	proxyIPv6StageNow = func() time.Time { return clock }
	t.Cleanup(func() { proxyIPv6StageNow = oldStageNow })
	var udpExitCalls atomic.Int32
	store.ipv6Probe = func(ctx context.Context, s *connect.ProxySettings, prev proxyIPv6Result, at time.Time, _ proxyIPv6Dials) (proxyIPv6Result, bool) {
		dials := proxyIPv6Dials{
			connect: func(context.Context, *connect.ProxySettings, string) (byte, error) { return 0x00, nil },
			tcpExit: func(context.Context, *connect.ProxySettings) (string, error) {
				clock = clock.Add(2 * time.Second)
				return "2001:db8::1", nil
			},
			udpExit: func(context.Context, *connect.ProxySettings) (string, error) {
				udpExitCalls.Add(1)
				return "2001:db8::1", nil
			},
		}
		return runProxyIPv6Stage(ctx, s, prev, at, dials)
	}
	if !runRefreshIPv6(t, store, settings, now, func() time.Time { return now }) {
		t.Fatal("refreshIPv6 reported no completion")
	}
	if udpExitCalls.Load() != 1 {
		t.Fatalf("Stage 3 ran %d times, want 1 after the IPv4 proof expired during Stage 2", udpExitCalls.Load())
	}
	if got := storedIPv6(store, settings.Key()); got.Status != proxyIPv6Yes || got.UDP != "yes" {
		t.Fatalf("stored ipv6 = %+v, want yes/yes", got)
	}
}

// The cached IPv4 proof can expire while the STUN exchange runs; the decision
// must recheck it and fall back to the live IPv4 STUN check or unknown.
func TestIPv6ReviewIPv4ProofExpiryDuringSTUNFallsBackToLiveCheck(t *testing.T) {
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	store := newIPv6EvidenceTestStore(t, settings, &proxyUDPCheckEntry{
		result: proxyUDPResult{Status: proxyUDPOK, TCPExit: "2001:db8::1", UDPExit: "2001:db8::1"},
		at:     now.Add(-(proxyIPv4UDPProofMaxAge - time.Second)),
	})
	oldStageNow := proxyIPv6StageNow
	clock := time.Now()
	proxyIPv6StageNow = func() time.Time { return clock }
	t.Cleanup(func() { proxyIPv6StageNow = oldStageNow })
	var v4AliveCalls atomic.Int32
	servers := []string{"[2001:db8::1]:19302", "[2001:db8::2]:3478"}
	openOK := func(context.Context, *connect.ProxySettings) (net.PacketConn, error) {
		return &ipv6STUNPacketConn{}, nil
	}
	resolveOK := func(_ context.Context, server string) (*net.UDPAddr, error) {
		return resolveProxyIPv6UDPAddr(context.Background(), server)
	}
	store.ipv6Probe = func(ctx context.Context, s *connect.ProxySettings, prev proxyIPv6Result, at time.Time, _ proxyIPv6Dials) (proxyIPv6Result, bool) {
		dials := proxyIPv6Dials{
			connect: func(context.Context, *connect.ProxySettings, string) (byte, error) { return 0x00, nil },
			tcpExit: func(context.Context, *connect.ProxySettings) (string, error) { return "2001:db8::1", nil },
			udpExit: func(ctx context.Context, s *connect.ProxySettings) (string, error) {
				stunSilent := func(context.Context, net.PacketConn, *net.UDPAddr) (string, error) {
					clock = clock.Add(2 * time.Second)
					return "", errors.New("stun timeout")
				}
				v4Alive := func(context.Context, net.PacketConn) bool {
					v4AliveCalls.Add(1)
					return false
				}
				return proxyIPv6STUNExitWith(ctx, s, servers, openOK, resolveOK, stunSilent, v4Alive)
			},
		}
		return runProxyIPv6Stage(ctx, s, prev, at, dials)
	}
	if !runRefreshIPv6(t, store, settings, now, func() time.Time { return now }) {
		t.Fatal("refreshIPv6 reported no completion")
	}
	if v4AliveCalls.Load() != 1 {
		t.Fatalf("live IPv4 STUN check ran %d times, want 1 after the cached proof expired during STUN", v4AliveCalls.Load())
	}
	if got := storedIPv6(store, settings.Key()); got.Status != proxyIPv6Yes || got.UDP != "unknown" {
		t.Fatalf("stored ipv6 = %+v, want yes/unknown", got)
	}
}

// A reused TCP exit that expires while Stage 3 runs must not turn STUN silence
// into a udp no negative.
func TestIPv6ReviewReusedTCPExitExpiryDuringStage3BlocksNegative(t *testing.T) {
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	previous := proxyIPv6Result{
		Status: proxyIPv6Yes, Source: "measured", UDP: "unknown",
		TCPExit: "2001:db8::1", At: now.Add(-time.Hour), Interval: time.Hour,
		tcpExitAt: now.Add(-(proxyTCPExitMaxAge - time.Second)),
	}
	store := newIPv6EvidenceTestStore(t, settings, &proxyUDPCheckEntry{
		result: proxyUDPResult{Status: proxyUDPOK, TCPExit: "2001:db8::1", UDPExit: "2001:db8::1"},
		at:     now,
		ipv6:   previous,
	})
	oldStageNow := proxyIPv6StageNow
	clock := time.Now()
	proxyIPv6StageNow = func() time.Time { return clock }
	t.Cleanup(func() { proxyIPv6StageNow = oldStageNow })
	var tcpExitCalls atomic.Int32
	store.ipv6Probe = func(ctx context.Context, s *connect.ProxySettings, prev proxyIPv6Result, at time.Time, _ proxyIPv6Dials) (proxyIPv6Result, bool) {
		dials := proxyIPv6Dials{
			connect: func(context.Context, *connect.ProxySettings, string) (byte, error) { return 0x00, nil },
			tcpExit: func(context.Context, *connect.ProxySettings) (string, error) {
				tcpExitCalls.Add(1)
				return "2001:db8::2", nil
			},
			udpExit: func(context.Context, *connect.ProxySettings) (string, error) {
				clock = clock.Add(2 * time.Second)
				return "", proxyIPv6UDPNoError{error: errors.New("stun timeout")}
			},
		}
		return runProxyIPv6Stage(ctx, s, prev, at, dials)
	}
	if !runRefreshIPv6(t, store, settings, now, func() time.Time { return now }) {
		t.Fatal("refreshIPv6 reported no completion")
	}
	if tcpExitCalls.Load() != 0 {
		t.Fatalf("TCP exit lookups = %d, want 0: the reused exit was still fresh when Stage 2 began", tcpExitCalls.Load())
	}
	if got := storedIPv6(store, settings.Key()); got.Status != proxyIPv6Yes || got.UDP != "unknown" {
		t.Fatalf("stored ipv6 = %+v, want yes/unknown: an expired reused TCP exit must not support udp no", got)
	}
}

// A reused TCP exit that expires while Stage 3 runs must be refreshed before a
// matching UDP exit is accepted. A failed refresh leaves UDP unknown, while an
// unexpired matching observation keeps the fast path.
func TestIPv6ReviewReusedTCPExitExpiryDuringStage3Refreshes(t *testing.T) {
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	for _, tc := range []struct {
		name         string
		tcpExitAt    time.Time
		advance      time.Duration
		refreshExit  string
		refreshErr   error
		wantUDP      string
		wantTCPExit  string
		wantUDPExit  string
		wantTCPCalls int32
	}{
		{
			name:         "expired matching exit refreshes to a mismatch",
			tcpExitAt:    now.Add(-(proxyTCPExitMaxAge - time.Second)),
			advance:      2 * time.Second,
			refreshExit:  "2001:db8::2",
			wantUDP:      "mismatch",
			wantTCPExit:  "2001:db8::2",
			wantUDPExit:  "2001:db8::1",
			wantTCPCalls: 1,
		},
		{
			name:         "expired matching exit refresh failure stays unknown",
			tcpExitAt:    now.Add(-(proxyTCPExitMaxAge - time.Second)),
			advance:      2 * time.Second,
			refreshErr:   errors.New("TCP exit failed"),
			wantUDP:      "unknown",
			wantTCPExit:  "2001:db8::1",
			wantUDPExit:  "",
			wantTCPCalls: 1,
		},
		{
			name:         "unexpired matching exit keeps the fast path",
			tcpExitAt:    now.Add(-(proxyTCPExitMaxAge - 10*time.Second)),
			advance:      2 * time.Second,
			refreshExit:  "2001:db8::9",
			wantUDP:      "yes",
			wantTCPExit:  "2001:db8::1",
			wantUDPExit:  "2001:db8::1",
			wantTCPCalls: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			previous := proxyIPv6Result{
				Status: proxyIPv6Yes, Source: "measured", UDP: "unknown",
				TCPExit: "2001:db8::1", At: now.Add(-time.Hour), Interval: time.Hour,
				tcpExitAt: tc.tcpExitAt,
			}
			store := newIPv6EvidenceTestStore(t, settings, &proxyUDPCheckEntry{
				result: proxyUDPResult{Status: proxyUDPOK, TCPExit: "2001:db8::1", UDPExit: "2001:db8::1"},
				at:     now,
				ipv6:   previous,
			})
			oldStageNow := proxyIPv6StageNow
			clock := time.Now()
			proxyIPv6StageNow = func() time.Time { return clock }
			t.Cleanup(func() { proxyIPv6StageNow = oldStageNow })
			var tcpExitCalls atomic.Int32
			store.ipv6Probe = func(ctx context.Context, s *connect.ProxySettings, prev proxyIPv6Result, at time.Time, _ proxyIPv6Dials) (proxyIPv6Result, bool) {
				dials := proxyIPv6Dials{
					connect: func(context.Context, *connect.ProxySettings, string) (byte, error) { return 0x00, nil },
					tcpExit: func(context.Context, *connect.ProxySettings) (string, error) {
						tcpExitCalls.Add(1)
						return tc.refreshExit, tc.refreshErr
					},
					udpExit: func(context.Context, *connect.ProxySettings) (string, error) {
						clock = clock.Add(tc.advance)
						return "2001:db8::1", nil
					},
				}
				return runProxyIPv6Stage(ctx, s, prev, at, dials)
			}
			if !runRefreshIPv6(t, store, settings, now, func() time.Time { return now }) {
				t.Fatal("refreshIPv6 reported no completion")
			}
			if tcpExitCalls.Load() != tc.wantTCPCalls {
				t.Fatalf("TCP exit lookups = %d, want %d", tcpExitCalls.Load(), tc.wantTCPCalls)
			}
			got := storedIPv6(store, settings.Key())
			if got.Status != proxyIPv6Yes || got.UDP != tc.wantUDP || got.TCPExit != tc.wantTCPExit || got.UDPExit != tc.wantUDPExit {
				t.Fatalf("stored ipv6 = %+v, want yes/%s tcp %q udp %q", got, tc.wantUDP, tc.wantTCPExit, tc.wantUDPExit)
			}
		})
	}
}

// A fresh Stage 2 TCP exit lookup is recorded at the decision clock, not the
// earlier sweep stamp: a long Stage 2 lookup must not age the exit early and
// turn STUN silence into unknown.
func TestIPv6ReviewFreshTCPExitRecordsLookupTime(t *testing.T) {
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	store := newIPv6EvidenceTestStore(t, settings, &proxyUDPCheckEntry{
		result: proxyUDPResult{Status: proxyUDPOK, TCPExit: "2001:db8::1"},
		at:     now,
	})
	oldStageNow := proxyIPv6StageNow
	clock := time.Now()
	proxyIPv6StageNow = func() time.Time { return clock }
	t.Cleanup(func() { proxyIPv6StageNow = oldStageNow })
	store.ipv6Probe = func(ctx context.Context, s *connect.ProxySettings, prev proxyIPv6Result, at time.Time, _ proxyIPv6Dials) (proxyIPv6Result, bool) {
		dials := proxyIPv6Dials{
			connect: func(context.Context, *connect.ProxySettings, string) (byte, error) { return 0x00, nil },
			tcpExit: func(context.Context, *connect.ProxySettings) (string, error) {
				clock = clock.Add(4 * time.Second)
				return "2001:db8::1", nil
			},
			udpExit: func(context.Context, *connect.ProxySettings) (string, error) {
				clock = clock.Add(proxyTCPExitMaxAge - 2*time.Second)
				return "", proxyIPv6UDPNoError{error: errors.New("stun timeout")}
			},
		}
		return runProxyIPv6Stage(ctx, s, prev, at, dials)
	}
	if !runRefreshIPv6(t, store, settings, now, func() time.Time { return now }) {
		t.Fatal("refreshIPv6 reported no completion")
	}
	if got := storedIPv6(store, settings.Key()); got.Status != proxyIPv6Yes || got.UDP != "no" {
		t.Fatalf("stored ipv6 = %+v, want yes/no: the fresh TCP exit was still under six hours old at the decision", got)
	}
}

// A forced refresh that waits for an in-flight refresh counts that wait in its
// dispatch time, so an IPv4 proof that expires while it waits is not live.
func TestIPv6ReviewForcedRefreshCountsInflightWait(t *testing.T) {
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	store := newIPv6EvidenceTestStore(t, settings, &proxyUDPCheckEntry{
		result: proxyUDPResult{Status: proxyUDPOK, TCPExit: "2001:db8::1"},
		at:     now.Add(-(proxyIPv4UDPProofMaxAge - time.Second)),
	})
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var calls atomic.Int32
	seen := make(chan bool, 1)
	store.ipv6Probe = func(ctx context.Context, _ *connect.ProxySettings, _ proxyIPv6Result, at time.Time, _ proxyIPv6Dials) (proxyIPv6Result, bool) {
		if calls.Add(1) == 1 {
			close(firstStarted)
			<-releaseFirst
			return proxyIPv6Result{}.measured(at, proxyIPv6Yes, "unknown", "", ""), true
		}
		_, ok := ipv4UDPStatusFromContext(ctx)
		seen <- ok
		return proxyIPv6Result{}.measured(at, proxyIPv6Yes, "unknown", "", ""), true
	}
	slots := make(chan struct{}, 2)
	slots <- struct{}{}
	slots <- struct{}{}
	ctx := withScanSlots(withIPv6Sweep(withForceCheck(withScanStages(context.Background(), proxyScanStages{IPv6: true}))), slots)
	done1 := make(chan bool, 1)
	go func() { done1 <- store.refreshIPv6(ctx, settings, settings.Key(), now) }()
	<-slots
	<-firstStarted
	// Install the dispatch clock after the first refresh read its own start.
	// The second refresh's first clock read (its wait start) happens before it
	// parks on the in-flight refresh and returns now; every later read returns
	// now plus three seconds, which is the time that passed while it waited.
	clockFirst := make(chan struct{})
	var clockCalls atomic.Int32
	oldClock := ipv6DispatchNow
	ipv6DispatchNow = func() time.Time {
		if clockCalls.Add(1) == 1 {
			close(clockFirst)
			return now
		}
		return now.Add(3 * time.Second)
	}
	t.Cleanup(func() { ipv6DispatchNow = oldClock })
	done2 := make(chan bool, 1)
	go func() { done2 <- store.refreshIPv6(ctx, settings, settings.Key(), now) }()
	select {
	case <-clockFirst:
	case <-time.After(5 * time.Second):
		close(releaseFirst)
		<-done1
		t.Fatal("second refresh did not read its wait start before waiting on the in-flight refresh")
	}
	close(releaseFirst)
	if !<-done1 {
		t.Fatal("first refreshIPv6 reported no completion")
	}
	if !<-done2 {
		t.Fatal("second refreshIPv6 reported no completion")
	}
	if <-seen {
		t.Fatal("IPv4 proof expired while the forced refresh waited for the in-flight refresh, but it still reached the probe as live proof")
	}
}

// stunTimeoutErr is a net.Error timeout for ReadFrom in the reply-window test.
type stunTimeoutErr struct{}

func (stunTimeoutErr) Error() string   { return "stun timeout" }
func (stunTimeoutErr) Timeout() bool   { return true }
func (stunTimeoutErr) Temporary() bool { return true }

// blockedSendSTUNConn advances the injected clock during WriteTo so a test can
// see whether the reply window starts before or after the send.
type blockedSendSTUNConn struct {
	now        time.Time
	advance    time.Duration
	writeDeads []time.Time
	readDeads  []time.Time
}

func (c *blockedSendSTUNConn) ReadFrom([]byte) (int, net.Addr, error) {
	return 0, nil, stunTimeoutErr{}
}
func (c *blockedSendSTUNConn) WriteTo(p []byte, _ net.Addr) (int, error) {
	c.now = c.now.Add(c.advance)
	return len(p), nil
}
func (*blockedSendSTUNConn) Close() error                { return nil }
func (*blockedSendSTUNConn) LocalAddr() net.Addr         { return &net.UDPAddr{} }
func (*blockedSendSTUNConn) SetDeadline(time.Time) error { return nil }
func (c *blockedSendSTUNConn) SetReadDeadline(t time.Time) error {
	c.readDeads = append(c.readDeads, t)
	return nil
}
func (c *blockedSendSTUNConn) SetWriteDeadline(t time.Time) error {
	c.writeDeads = append(c.writeDeads, t)
	return nil
}

// A blocked local STUN send must not shorten the reply window: the read
// deadline is set after WriteTo returns, still capped by the context deadline.
func TestIPv6ReviewBlockedSTUNSendKeepsReplyWindow(t *testing.T) {
	base := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	oldNow := proxyIPv6UDPNow
	conn := &blockedSendSTUNConn{now: base, advance: 3 * time.Second}
	proxyIPv6UDPNow = func() time.Time { return conn.now }
	t.Cleanup(func() { proxyIPv6UDPNow = oldNow })
	dst := &net.UDPAddr{IP: net.ParseIP("2001:db8::1"), Port: 3478}
	if _, err := proxyIPv6UDPExit(context.Background(), conn, dst); err == nil {
		t.Fatal("want timeout error, got nil")
	}
	if len(conn.readDeads) == 0 || len(conn.writeDeads) == 0 {
		t.Fatal("no deadlines recorded")
	}
	if got := conn.readDeads[0].Sub(conn.writeDeads[0]); got != conn.advance {
		t.Fatalf("reply window starts %s after the write deadline, want %s: the read deadline was computed before the send", got, conn.advance)
	}
}

// failSTUNPacketConn is a packet conn whose send or receive side fails with a
// chosen error, so a test can model a closed socket at each step.
type failSTUNPacketConn struct {
	setWriteErr error
	writeErr    error
	readErr     error
}

func (c *failSTUNPacketConn) ReadFrom([]byte) (int, net.Addr, error) {
	return 0, nil, c.readErr
}
func (c *failSTUNPacketConn) WriteTo(p []byte, _ net.Addr) (int, error) {
	if c.writeErr != nil {
		return 0, c.writeErr
	}
	return len(p), nil
}
func (*failSTUNPacketConn) Close() error                      { return nil }
func (*failSTUNPacketConn) LocalAddr() net.Addr               { return &net.UDPAddr{} }
func (*failSTUNPacketConn) SetDeadline(time.Time) error       { return nil }
func (c *failSTUNPacketConn) SetReadDeadline(time.Time) error { return nil }
func (c *failSTUNPacketConn) SetWriteDeadline(time.Time) error {
	return c.setWriteErr
}

// A local socket failure at send or receive is not evidence that the STUN
// servers stayed silent, even when a cached IPv4 verdict says the relay works.
// A completed send with full timeout windows still counts.
func TestIPv6ReviewSTUNLocalIOFailureIsNotServerEvidence(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	servers := []string{"[2001:db8::1]:19302", "[2001:db8::2]:3478"}
	resolveOK := func(_ context.Context, server string) (*net.UDPAddr, error) {
		return resolveProxyIPv6UDPAddr(context.Background(), server)
	}
	stunV6 := func(ctx context.Context, pc net.PacketConn, dst *net.UDPAddr) (string, error) {
		return proxyIPv6UDPExit(ctx, pc, dst)
	}
	for _, tc := range []struct {
		name   string
		pc     *failSTUNPacketConn
		wantNo bool
	}{
		{"deadline setter fails before send", &failSTUNPacketConn{setWriteErr: net.ErrClosed}, false},
		{"write fails before send", &failSTUNPacketConn{writeErr: net.ErrClosed}, false},
		{"read fails after send", &failSTUNPacketConn{readErr: net.ErrClosed}, false},
		{"silent servers still count", &failSTUNPacketConn{readErr: ipv6TestTimeout{}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := withIPv4UDPStatus(context.Background(), proxyUDPOK)
			open := func(context.Context, *connect.ProxySettings) (net.PacketConn, error) {
				return tc.pc, nil
			}
			_, err := proxyIPv6STUNExitWith(ctx, settings, servers, open, resolveOK, stunV6, nil)
			var udpNo proxyIPv6UDPNoError
			if got := errors.As(err, &udpNo); got != tc.wantNo {
				t.Fatalf("got err %v (udp no = %v), want udp no = %v", err, got, tc.wantNo)
			}
		})
	}
}

// One stalled STUN host lookup must not consume Stage 3: the lookup is bounded
// so the fallback host is still resolved and tried within the stage budget.
func TestIPv6ReviewSTUNLookupStallLeavesTimeForFallback(t *testing.T) {
	oldTimeout := udpCheckReplyTimeout
	udpCheckReplyTimeout = 50 * time.Millisecond
	t.Cleanup(func() { udpCheckReplyTimeout = oldTimeout })

	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	servers := []string{"stall.example:19302", "good.example:3478"}
	stageCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var calls atomic.Int32
	resolve := func(ctx context.Context, server string) (*net.UDPAddr, error) {
		if calls.Add(1) == 1 {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return &net.UDPAddr{IP: net.ParseIP("2001:db8::1"), Port: 3478}, nil
	}
	openOK := func(context.Context, *connect.ProxySettings) (net.PacketConn, error) {
		return &ipv6STUNPacketConn{}, nil
	}
	stunV6 := func(_ context.Context, _ net.PacketConn, dst *net.UDPAddr) (string, error) {
		if dst.IP.String() != "2001:db8::1" {
			return "", errors.New("unexpected destination")
		}
		return "2001:db8::42", nil
	}
	if exit, err := proxyIPv6STUNExitWith(stageCtx, settings, servers, openOK, resolve, stunV6, nil); err != nil || exit != "2001:db8::42" {
		t.Fatalf("got %q, %v; want 2001:db8::42, nil", exit, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("resolve calls = %d, want 2", calls.Load())
	}
}

// The live IPv4 STUN control in Stage 3 bounds each lookup the same way, so a
// stalled first host does not hide a working fallback.
func TestIPv6ReviewIPv4STUNLookupStallLeavesTimeForFallback(t *testing.T) {
	oldTimeout := udpCheckReplyTimeout
	udpCheckReplyTimeout = 50 * time.Millisecond
	t.Cleanup(func() { udpCheckReplyTimeout = oldTimeout })

	servers := []string{"stall.example:19302", "good.example:3478"}
	stageCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var calls atomic.Int32
	resolve := func(ctx context.Context, server string) (*net.UDPAddr, error) {
		if calls.Add(1) == 1 {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 3478}, nil
	}
	pc := &ipv6STUNPacketConn{mapped: net.ParseIP("2001:db8::42")}
	if !proxyIPv4STUNAliveWith(stageCtx, pc, servers, resolve, func(string) {}) {
		t.Fatal("live IPv4 STUN check returned false after a stalled first lookup left time for the fallback")
	}
	if calls.Load() != 2 {
		t.Fatalf("resolve calls = %d, want 2", calls.Load())
	}
}

// A Stage 1 pass that fails only with ruleset refusals (0x02) on the two
// probe targets must be confirmed against an unrelated IPv6 destination before
// recording no, because the proxy's rules may block only those targets.
func TestIPv6ReviewPolicyRefusalNeedsUnrelatedDestinations(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name        string
		confirmCode byte
		confirmErr  error
		wantStatus  proxyIPv6Status
		wantConnect int32
		wantControl int32
		wantExits   int32
	}{
		{
			name:        "unrelated destination reachable yields yes",
			confirmCode: 0x05,
			wantStatus:  proxyIPv6Yes,
			wantConnect: 3,
			wantExits:   2,
		},
		{
			name:        "unrelated destinations refused yields no",
			confirmCode: 0x02,
			wantStatus:  proxyIPv6No,
			wantConnect: 4,
		},
		{
			name:        "unrelated confirmation timeout stays unknown",
			confirmErr:  errors.New("confirm timeout"),
			wantStatus:  proxyIPv6Unknown,
			wantConnect: 4,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var connectCalls, controlCalls, exitCalls atomic.Int32
			probeTargets := map[string]bool{}
			for _, target := range proxyIPv6Targets {
				probeTargets[target] = true
			}
			dials := proxyIPv6Dials{
				connect: func(_ context.Context, _ *connect.ProxySettings, target string) (byte, error) {
					connectCalls.Add(1)
					if probeTargets[target] {
						return 0x02, nil
					}
					return tc.confirmCode, tc.confirmErr
				},
				control: func(context.Context, *connect.ProxySettings, string) (byte, error) {
					controlCalls.Add(1)
					return 0x00, nil
				},
				tcpExit: func(context.Context, *connect.ProxySettings) (string, error) {
					exitCalls.Add(1)
					return "2001:db8::1", nil
				},
				udpExit: func(context.Context, *connect.ProxySettings) (string, error) {
					exitCalls.Add(1)
					return "2001:db8::1", nil
				},
			}
			res, ok := runProxyIPv6Stage(context.Background(), settings, proxyIPv6Result{}, now, dials)
			if !ok {
				t.Fatal("stage reported no measurement")
			}
			if res.Status != tc.wantStatus {
				t.Fatalf("status = %s, want %s", res.Status, tc.wantStatus)
			}
			if connectCalls.Load() != tc.wantConnect || controlCalls.Load() != tc.wantControl || exitCalls.Load() != tc.wantExits {
				t.Fatalf("calls connect=%d control=%d exits=%d, want %d,%d,%d", connectCalls.Load(), controlCalls.Load(), exitCalls.Load(), tc.wantConnect, tc.wantControl, tc.wantExits)
			}
		})
	}
}

// Stage 2 resolves each host when that host's first address attempt is needed.
// A cached primary that answers must return without resolving the fallback,
// and a fallback lookup that stalls to the stage deadline must not consume
// the primary's turn.
func TestIPv6ReviewStage2ResolvesHostsLazily(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	hosts := []string{"api6.example", "ipv6.example"}
	ctx := &deadlineCtx{Context: context.Background(), done: make(chan struct{})}
	var mu sync.Mutex
	var resolvedHosts []string
	resolve := func(_ context.Context, host string) ([]net.IP, error) {
		mu.Lock()
		resolvedHosts = append(resolvedHosts, host)
		mu.Unlock()
		if host == hosts[0] {
			return []net.IP{net.ParseIP("2001:db8::1")}, nil
		}
		// The fallback lookup stalls until the stage deadline.
		close(ctx.done)
		return nil, context.DeadlineExceeded
	}
	var dialedIP string
	dial := func(_ context.Context, _, _ string) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			var greet [3]byte
			if _, err := io.ReadFull(server, greet[:]); err != nil {
				return
			}
			if _, err := server.Write([]byte{5, 0}); err != nil {
				return
			}
			var req [22]byte
			if _, err := io.ReadFull(server, req[:]); err != nil {
				return
			}
			mu.Lock()
			dialedIP = net.IP(req[4:20]).String()
			mu.Unlock()
			if _, err := server.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0}); err != nil {
				return
			}
			if _, err := http.ReadRequest(bufio.NewReader(server)); err != nil {
				return
			}
			body := "2001:db8::77\n"
			_, _ = fmt.Fprintf(server, "HTTP/1.0 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
		}()
		return client, nil
	}
	exit, err := proxyIPv6TCPExitWith(ctx, settings, hosts, resolve, dial)
	if err != nil || exit != "2001:db8::77" {
		t.Fatalf("got %q, %v; want 2001:db8::77, nil", exit, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(resolvedHosts) != 1 || resolvedHosts[0] != "api6.example" {
		t.Fatalf("resolved hosts = %v, want only api6.example: a successful primary must not wait on fallback DNS", resolvedHosts)
	}
	if dialedIP != "2001:db8::1" {
		t.Fatalf("dialed IP = %q, want 2001:db8::1", dialedIP)
	}
}

// A Stage 1 pass that mixes a ruleset refusal (0x02) with a host-unreachable
// reply (0x04) still needs confirmation on unrelated IPv6 destinations before
// recording a hard no.
func TestIPv6ReviewMixedPolicyRefusalNeedsConfirmation(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name        string
		confirmCode byte
		wantStatus  proxyIPv6Status
		wantConnect int32
		wantExits   int32
	}{
		{"unrelated destination reachable yields yes", 0x05, proxyIPv6Yes, 3, 2},
		{"unrelated destinations refused yields no", 0x02, proxyIPv6No, 4, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probeTargets := map[string]bool{}
			for _, target := range proxyIPv6Targets {
				probeTargets[target] = true
			}
			probeIndex := map[string]int{}
			for i, target := range proxyIPv6Targets {
				probeIndex[target] = i
			}
			var connectCalls, controlCalls, exitCalls atomic.Int32
			dials := proxyIPv6Dials{
				connect: func(_ context.Context, _ *connect.ProxySettings, target string) (byte, error) {
					connectCalls.Add(1)
					if probeTargets[target] {
						if probeIndex[target] == 0 {
							return 0x02, nil
						}
						return 0x04, nil
					}
					return tc.confirmCode, nil
				},
				control: func(context.Context, *connect.ProxySettings, string) (byte, error) {
					controlCalls.Add(1)
					return 0x00, nil
				},
				tcpExit: func(context.Context, *connect.ProxySettings) (string, error) {
					exitCalls.Add(1)
					return "2001:db8::1", nil
				},
				udpExit: func(context.Context, *connect.ProxySettings) (string, error) {
					exitCalls.Add(1)
					return "2001:db8::1", nil
				},
			}
			res, ok := runProxyIPv6Stage(context.Background(), settings, proxyIPv6Result{}, now, dials)
			if !ok {
				t.Fatal("stage reported no measurement")
			}
			if res.Status != tc.wantStatus {
				t.Fatalf("status = %s, want %s", res.Status, tc.wantStatus)
			}
			if connectCalls.Load() != tc.wantConnect || controlCalls.Load() != 0 || exitCalls.Load() != tc.wantExits {
				t.Fatalf("calls connect=%d control=%d exits=%d, want %d,0,%d", connectCalls.Load(), controlCalls.Load(), exitCalls.Load(), tc.wantConnect, tc.wantExits)
			}
		})
	}

	if proxyIPv6PolicyOnlyFailure([]proxyIPv6Attempt{{code: 0x04}, {code: 0x04}}) {
		t.Fatal("host-unreachable replies without a ruleset refusal must not trigger policy confirmation")
	}
	if !proxyIPv6PolicyOnlyFailure([]proxyIPv6Attempt{{code: 0x02}, {code: 0x04}}) {
		t.Fatal("a mixed ruleset refusal and host-unreachable pass must trigger policy confirmation")
	}
}

// The IPv6 stage clock counts the time from dispatch through the store lock
// wait and up to the stage start, so a cached IPv4 proof that expires in that
// gap cannot skip Stage 3. A fresh proof with no delay still takes the shortcut.
func TestIPv6ReviewStageClockIncludesDispatchDelay(t *testing.T) {
	now := time.Now()
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	for _, tc := range []struct {
		name        string
		delayCall   int32
		proofAt     time.Time
		wantUDPExit int32
		wantUDP     string
	}{
		{
			name:        "lock wait expires proof",
			delayCall:   2,
			proofAt:     now.Add(-(proxyIPv4UDPProofMaxAge - time.Second)),
			wantUDPExit: 1,
			wantUDP:     "yes",
		},
		{
			name:        "stage start delay expires proof",
			delayCall:   3,
			proofAt:     now.Add(-(proxyIPv4UDPProofMaxAge - time.Second)),
			wantUDPExit: 1,
			wantUDP:     "yes",
		},
		{
			name:        "fresh proof with no delay shortcuts",
			proofAt:     now,
			wantUDPExit: 0,
			wantUDP:     "no",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newIPv6EvidenceTestStore(t, settings, &proxyUDPCheckEntry{
				result: proxyUDPResult{Status: proxyUDPNoRelay, relayUnavailable: true},
				at:     tc.proofAt,
			})
			oldStageNow := proxyIPv6StageNow
			var stageCalls atomic.Int32
			proxyIPv6StageNow = func() time.Time {
				calls := stageCalls.Add(1)
				if tc.delayCall > 0 && calls >= tc.delayCall {
					return now.Add(2 * time.Second)
				}
				return now
			}
			t.Cleanup(func() { proxyIPv6StageNow = oldStageNow })
			var udpExitCalls atomic.Int32
			store.ipv6Probe = func(ctx context.Context, s *connect.ProxySettings, prev proxyIPv6Result, at time.Time, _ proxyIPv6Dials) (proxyIPv6Result, bool) {
				dials := proxyIPv6Dials{
					connect: func(context.Context, *connect.ProxySettings, string) (byte, error) { return 0x00, nil },
					tcpExit: func(context.Context, *connect.ProxySettings) (string, error) {
						return "2001:db8::1", nil
					},
					udpExit: func(context.Context, *connect.ProxySettings) (string, error) {
						udpExitCalls.Add(1)
						return "2001:db8::1", nil
					},
				}
				return runProxyIPv6Stage(ctx, s, prev, at, dials)
			}
			if !runRefreshIPv6(t, store, settings, now, func() time.Time { return now }) {
				t.Fatal("refreshIPv6 reported no completion")
			}
			if got := udpExitCalls.Load(); got != tc.wantUDPExit {
				t.Fatalf("Stage 3 udpExit calls = %d, want %d", got, tc.wantUDPExit)
			}
			got := storedIPv6(store, settings.Key())
			if got.Status != proxyIPv6Yes || got.UDP != tc.wantUDP {
				t.Fatalf("stored ipv6 = %+v, want yes/%s", got, tc.wantUDP)
			}
		})
	}
}

// A first Stage 1 pass that mixes a ruleset refusal (0x02) with a transient
// failure must confirm unrelated IPv6 destinations before any hard no. An
// inconclusive confirmation stays unknown and does not fall through to the
// IPv4-control soft-note path.
func TestIPv6ReviewMixedPolicyRefusalAndTransientFailure(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	probeTargets := map[string]bool{}
	for _, target := range proxyIPv6Targets {
		probeTargets[target] = true
	}
	probeIndex := map[string]int{}
	for i, target := range proxyIPv6Targets {
		probeIndex[target] = i
	}
	for _, tc := range []struct {
		name        string
		confirmCode byte
		confirmErr  error
		wantStatus  proxyIPv6Status
		wantConnect int32
		wantExits   int32
	}{
		{"unrelated destination reachable yields yes", 0x05, nil, proxyIPv6Yes, 3, 2},
		{"unrelated destinations refused yields no", 0x02, nil, proxyIPv6No, 4, 0},
		{"inconclusive confirmation stays unknown", 0, errors.New("confirm timeout"), proxyIPv6Unknown, 4, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			waits := stubIPv6ConfirmWait(t)
			var connectCalls, controlCalls, exitCalls atomic.Int32
			dials := proxyIPv6Dials{
				connect: func(_ context.Context, _ *connect.ProxySettings, target string) (byte, error) {
					connectCalls.Add(1)
					if probeTargets[target] {
						if probeIndex[target] == 0 {
							return 0x02, nil
						}
						return 0, proxyIPv6ConnectTimeout{ipv6TestTimeout{}}
					}
					return tc.confirmCode, tc.confirmErr
				},
				control: func(context.Context, *connect.ProxySettings, string) (byte, error) {
					controlCalls.Add(1)
					return 0x00, nil
				},
				tcpExit: func(context.Context, *connect.ProxySettings) (string, error) {
					exitCalls.Add(1)
					return "2001:db8::1", nil
				},
				udpExit: func(context.Context, *connect.ProxySettings) (string, error) {
					exitCalls.Add(1)
					return "2001:db8::1", nil
				},
			}
			res, ok := runProxyIPv6Stage(context.Background(), settings, proxyIPv6Result{}, now, dials)
			if !ok {
				t.Fatal("stage reported no measurement")
			}
			if res.Status != tc.wantStatus {
				t.Fatalf("status = %s, want %s", res.Status, tc.wantStatus)
			}
			if connectCalls.Load() != tc.wantConnect || controlCalls.Load() != 0 || waits.Load() != 0 || exitCalls.Load() != tc.wantExits {
				t.Fatalf("calls connect=%d control=%d waits=%d exits=%d, want %d,0,0,%d", connectCalls.Load(), controlCalls.Load(), waits.Load(), exitCalls.Load(), tc.wantConnect, tc.wantExits)
			}
		})
	}
}

// A retry pass that mixes a ruleset refusal with a transient failure must also
// confirm before recording a hard no; an inconclusive confirmation stays
// unknown.
func TestIPv6ReviewRetryMixedPolicyRefusalAndTransientFailure(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	probeTargets := map[string]bool{}
	for _, target := range proxyIPv6Targets {
		probeTargets[target] = true
	}
	probeIndex := map[string]int{}
	for i, target := range proxyIPv6Targets {
		probeIndex[target] = i
	}
	for _, tc := range []struct {
		name        string
		confirmCode byte
		confirmErr  error
		wantStatus  proxyIPv6Status
	}{
		{"inconclusive confirmation stays unknown", 0, errors.New("confirm timeout"), proxyIPv6Unknown},
		{"unrelated destinations refused yields no", 0x02, nil, proxyIPv6No},
	} {
		t.Run(tc.name, func(t *testing.T) {
			waits := stubIPv6ConfirmWait(t)
			var connectCalls, controlCalls, exitCalls atomic.Int32
			dials := proxyIPv6Dials{
				connect: func(_ context.Context, _ *connect.ProxySettings, target string) (byte, error) {
					n := connectCalls.Add(1)
					if n <= 2 {
						return 0x01, nil
					}
					if probeTargets[target] {
						if probeIndex[target] == 0 {
							return 0x02, nil
						}
						return 0, proxyIPv6ConnectTimeout{ipv6TestTimeout{}}
					}
					return tc.confirmCode, tc.confirmErr
				},
				control: func(context.Context, *connect.ProxySettings, string) (byte, error) {
					controlCalls.Add(1)
					return 0x00, nil
				},
				tcpExit: func(context.Context, *connect.ProxySettings) (string, error) {
					exitCalls.Add(1)
					return "2001:db8::1", nil
				},
				udpExit: func(context.Context, *connect.ProxySettings) (string, error) {
					exitCalls.Add(1)
					return "2001:db8::1", nil
				},
			}
			res, ok := runProxyIPv6Stage(context.Background(), settings, proxyIPv6Result{}, now, dials)
			if !ok {
				t.Fatal("stage reported no measurement")
			}
			if res.Status != tc.wantStatus {
				t.Fatalf("status = %s, want %s", res.Status, tc.wantStatus)
			}
			if connectCalls.Load() != 6 || controlCalls.Load() != 1 || waits.Load() != 1 || exitCalls.Load() != 0 {
				t.Fatalf("calls connect=%d control=%d waits=%d exits=%d, want 6,1,1,0", connectCalls.Load(), controlCalls.Load(), waits.Load(), exitCalls.Load())
			}
		})
	}
}

// A sweep candidate that waits in the job queue must count that wait from the
// sweep timestamp through to probe start, so an IPv4 proof expiring in the
// queue is not treated as live proof by the IPv6 stage.
func TestIPv6ReviewSweepQueueWaitExpiresIPv4Proof(t *testing.T) {
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	settings1 := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	settings2 := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.2:1080"}
	store := newIPv6EvidenceTestStore(t, settings1, &proxyUDPCheckEntry{
		result: proxyUDPResult{Status: proxyUDPNoRelay, relayUnavailable: true},
		at:     now.Add(-(proxyIPv4UDPProofMaxAge - time.Second)),
	})
	store.entries[settings2.Key()] = &proxyUDPCheckEntry{
		result: proxyUDPResult{Status: proxyUDPNoRelay, relayUnavailable: true},
		at:     now.Add(-(proxyIPv4UDPProofMaxAge - time.Second)),
	}
	store.slots = make(chan struct{}, 1)

	var mu sync.Mutex
	clockNow := now
	oldClock := ipv6DispatchNow
	ipv6DispatchNow = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return clockNow
	}
	t.Cleanup(func() { ipv6DispatchNow = oldClock })

	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var firstOnce sync.Once
	seenSecond := make(chan bool, 1)
	store.ipv6Probe = func(ctx context.Context, s *connect.ProxySettings, prev proxyIPv6Result, at time.Time, _ proxyIPv6Dials) (proxyIPv6Result, bool) {
		if s.Key() == settings1.Key() {
			firstOnce.Do(func() { close(firstStarted) })
			<-releaseFirst
			return prev.measured(at, proxyIPv6Yes, "unknown", "", ""), true
		}
		_, ok := ipv4UDPStatusFromContext(ctx)
		seenSecond <- ok
		return prev.measured(at, proxyIPv6Yes, "unknown", "", ""), true
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		runUDPProbeTick(context.Background(), store, []*connect.ProxySettings{settings1, settings2}, now, time.Hour, time.Hour, 0, true)
	}()
	select {
	case <-firstStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("first sweep probe did not start")
	}
	clockNow = now.Add(2 * time.Second)
	close(releaseFirst)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("sweep tick did not finish")
	}
	if <-seenSecond {
		t.Fatal("IPv4 proof expired while the candidate waited in the sweep queue, but it still reached the probe as live proof")
	}
}
