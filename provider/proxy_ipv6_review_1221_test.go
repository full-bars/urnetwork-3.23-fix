package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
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
		{syscall.Errno(10053), false}, {errors.New("other"), false},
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
				ctx = withIPv4UDPEvidence(ctx, ipv4UDPEvidence{status: proxyUDPNoRelay, relayUnavailable: true})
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
			name:        "expired while waiting for a slot is dropped",
			at:          now.Add(-proxyUDPTTL(proxyUDPNoRelay) + time.Second),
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
