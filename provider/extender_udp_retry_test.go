package main

import (
	"context"
	"fmt"
	"io/fs"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/extender"
)

func TestExtenderRoleRetriesUdp443AndRecoversWithoutRestartingPrimary(t *testing.T) {
	router := newPortMapTestRouter()
	config := testExtenderRoleConfig(t)
	router.configure(&config)
	config.retryInterval = 40 * time.Millisecond

	var tcpBinds atomic.Int32
	config.listen = func(network string, address string) (net.Listener, error) {
		tcpBinds.Add(1)
		return net.Listen("tcp", "127.0.0.1:0")
	}

	var udp443Free atomic.Bool
	config.listenPacket = func(network string, address string) (net.PacketConn, error) {
		if strings.HasSuffix(address, ":443") && !udp443Free.Load() {
			return nil, fmt.Errorf("listen udp %s: bind: %w", address, syscall.EADDRINUSE)
		}
		return net.ListenPacket("udp", "127.0.0.1:0")
	}

	var carrierChanges atomic.Int32
	config.onCarriersChanged = func() {
		carrierChanges.Add(1)
	}

	role := startPortMapTestRole(t, config)
	waitPortMapperAnswered(t, role)

	snap := role.snapshot()
	if !containsString(snap.Carriers, connect.ExtenderCarrierTcp) {
		t.Fatalf("tcp not listening at start: %v", snap.Carriers)
	}
	if !containsString(snap.Carriers, connect.ExtenderCarrierDns) {
		t.Fatalf("dns not listening at start: %v", snap.Carriers)
	}
	if containsString(snap.Carriers, connect.ExtenderCarrierQuic) {
		t.Fatalf("quic unexpectedly listening while udp 443 is held: %v", snap.Carriers)
	}
	if got := snap.UdpPortReasons[connect.ExtenderTcpPort]; got != extender.BindFailureAddressInUse {
		t.Fatalf("udp 443 failure reason = %q, want %q", got, extender.BindFailureAddressInUse)
	}
	wantBefore := []string{"tcp/443", "udp/4053"}
	if keys := router.heldKeys(); !slices.Equal(keys, wantBefore) {
		t.Fatalf("port mapping before recovery = %v, want %v", keys, wantBefore)
	}

	role.mu.Lock()
	primary := role.servers[0]
	role.mu.Unlock()
	changesBefore := carrierChanges.Load()

	udp443Free.Store(true)

	deadline := time.Now().Add(5 * time.Second)
	for !containsString(role.snapshot().Carriers, connect.ExtenderCarrierQuic) {
		if time.Now().After(deadline) {
			t.Fatalf("udp 443 (quic) never recovered on retry: %+v", role.snapshot())
		}
		time.Sleep(20 * time.Millisecond)
	}

	wantAfter := []string{"tcp/443", "udp/4053", "udp/443"}
	slices.Sort(wantAfter)
	waitPortMapRebind(t, "udp 443 to be mapped after retry", func() bool {
		return slices.Equal(router.heldKeys(), wantAfter)
	})

	role.mu.Lock()
	samePrimary := len(role.servers) > 0 && role.servers[0] == primary
	role.mu.Unlock()
	if !samePrimary {
		t.Fatal("primary server was replaced instead of keeping existing carriers running")
	}
	if got := tcpBinds.Load(); got != 1 {
		t.Fatalf("tcp 443 was bound %d times, want 1", got)
	}
	if carrierChanges.Load() <= changesBefore {
		t.Fatalf("activator was not notified of carrier change on udp 443 recovery (before=%d after=%d)",
			changesBefore, carrierChanges.Load())
	}
	after := role.snapshot()
	if reason := after.UdpPortReasons[connect.ExtenderTcpPort]; reason != "" {
		t.Fatalf("udp 443 still has failure reason %q after recovery", reason)
	}
	if errMsg := after.ListenErrors[connect.ExtenderCarrierQuic]; errMsg != "" {
		t.Fatalf("quic still has listen error %q after recovery", errMsg)
	}
}

func TestExtenderRoleRetriesUdp4053AndUdp53(t *testing.T) {
	config := testExtenderRoleConfig(t)
	config.dnsPrivilegedPort = true
	config.retryInterval = 40 * time.Millisecond

	var mu sync.Mutex
	allow4053 := false
	allow53 := false
	config.listenPacket = func(network string, address string) (net.PacketConn, error) {
		mu.Lock()
		ok4053 := allow4053
		ok53 := allow53
		mu.Unlock()
		switch {
		case strings.HasSuffix(address, ":4053") && !ok4053:
			return nil, fmt.Errorf("listen udp %s: bind: %w", address, syscall.EADDRINUSE)
		case strings.HasSuffix(address, ":53") && !ok53:
			return nil, fmt.Errorf("listen udp %s: bind: %w", address, syscall.EADDRINUSE)
		}
		return net.ListenPacket("udp", "127.0.0.1:0")
	}

	var carrierChanges atomic.Int32
	config.onCarriersChanged = func() {
		carrierChanges.Add(1)
	}

	role, err := startExtenderRole(context.Background(), config)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() {
		closeExtenderRole(t, role)
		globalExtenderRole.Store(nil)
	})
	waitExtenderRoleReady(t, role)

	snap := role.snapshot()
	if containsString(snap.Carriers, connect.ExtenderCarrierDns) || len(snap.DnsPorts) != 0 {
		t.Fatalf("dns unexpectedly bound at start: carriers=%v dnsPorts=%v", snap.Carriers, snap.DnsPorts)
	}
	role.mu.Lock()
	primary := role.servers[0]
	role.mu.Unlock()
	changesBefore4053 := carrierChanges.Load()

	mu.Lock()
	allow4053 = true
	mu.Unlock()

	deadline := time.Now().Add(5 * time.Second)
	for !slices.Equal(role.snapshot().DnsPorts, []int{connect.ExtenderDnsPort}) {
		if time.Now().After(deadline) {
			t.Fatalf("udp 4053 never recovered on retry: %+v", role.snapshot())
		}
		time.Sleep(20 * time.Millisecond)
	}
	changesAfter4053 := carrierChanges.Load()
	if changesAfter4053 <= changesBefore4053 {
		t.Fatalf("activator not notified after udp 4053 recovery (before=%d after=%d)",
			changesBefore4053, changesAfter4053)
	}

	mu.Lock()
	allow53 = true
	mu.Unlock()

	deadline = time.Now().Add(5 * time.Second)
	wantBoth := []int{connect.DefaultDnsPort, connect.ExtenderDnsPort}
	for !slices.Equal(role.snapshot().DnsPorts, wantBoth) {
		if time.Now().After(deadline) {
			t.Fatalf("udp 53 never recovered on retry: %+v", role.snapshot())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if carrierChanges.Load() <= changesAfter4053 {
		t.Fatalf("activator not notified after udp 53 recovery alongside 4053 (before=%d after=%d)",
			changesAfter4053, carrierChanges.Load())
	}
	role.mu.Lock()
	samePrimary := len(role.servers) > 0 && role.servers[0] == primary
	role.mu.Unlock()
	if !samePrimary {
		t.Fatal("primary server was replaced during dns udp recovery")
	}
	after := role.snapshot()
	if len(after.UdpPortReasons) != 0 {
		t.Fatalf("udp port failure reasons not cleared after full recovery: %v", after.UdpPortReasons)
	}
}

func TestExtenderRoleDoesNotRetryDisabledUdpCarriers(t *testing.T) {
	config := testExtenderRoleConfig(t)
	config.ports = map[int][]connect.ExtenderConnectMode{
		connect.ExtenderTcpPort: {connect.ExtenderConnectModeTcpTls},
		connect.ExtenderDnsPort: {connect.ExtenderConnectModeDns},
	}
	config.disabledCarriers = map[string]bool{
		"udp 443": true,
		"dns 53":  true,
	}
	config.dnsPrivilegedPort = false
	config.retryInterval = 25 * time.Millisecond

	var udp443Tries, udp53Tries atomic.Int32
	config.listenPacket = func(network string, address string) (net.PacketConn, error) {
		if strings.HasSuffix(address, ":443") {
			udp443Tries.Add(1)
		}
		if strings.HasSuffix(address, ":53") {
			udp53Tries.Add(1)
		}
		return net.ListenPacket("udp", "127.0.0.1:0")
	}

	role, err := startExtenderRole(context.Background(), config)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() {
		closeExtenderRole(t, role)
		globalExtenderRole.Store(nil)
	})
	waitExtenderRoleReady(t, role)

	time.Sleep(150 * time.Millisecond)

	if got := udp443Tries.Load(); got != 0 {
		t.Fatalf("disabled udp 443 was attempted %d times, want 0", got)
	}
	if got := udp53Tries.Load(); got != 0 {
		t.Fatalf("disabled udp 53 was attempted %d times, want 0", got)
	}
}

func TestExtenderRoleUdpPermissionDeniedDoesNotSpamLog(t *testing.T) {
	config := testExtenderRoleConfig(t)
	config.dnsPrivilegedPort = true
	config.retryInterval = 20 * time.Millisecond

	var clockMu sync.Mutex
	fakeNow := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	config.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return fakeNow
	}
	advanceClock := func(d time.Duration) {
		clockMu.Lock()
		fakeNow = fakeNow.Add(d)
		clockMu.Unlock()
	}

	var logMu sync.Mutex
	var logs []string
	config.udpRetryLog = func(line string) {
		logMu.Lock()
		logs = append(logs, line)
		logMu.Unlock()
	}
	logCount := func() int {
		logMu.Lock()
		defer logMu.Unlock()
		return len(logs)
	}

	var errMu sync.Mutex
	udp53Err := fmt.Errorf("listen udp :53: bind: %w", fs.ErrPermission)
	var udp53Attempts atomic.Int32
	config.listenPacket = func(network string, address string) (net.PacketConn, error) {
		if strings.HasSuffix(address, ":53") {
			udp53Attempts.Add(1)
			errMu.Lock()
			err := udp53Err
			errMu.Unlock()
			return nil, err
		}
		return net.ListenPacket("udp", "127.0.0.1:0")
	}

	role, err := startExtenderRole(context.Background(), config)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() {
		closeExtenderRole(t, role)
		globalExtenderRole.Store(nil)
	})
	waitExtenderRoleReady(t, role)

	// Wait for several retries within the 30-minute reminder window: no log spam.
	deadline := time.Now().Add(3 * time.Second)
	for udp53Attempts.Load() < 5 {
		if time.Now().After(deadline) {
			t.Fatalf("expected retries on udp 53, got %d attempts", udp53Attempts.Load())
		}
		time.Sleep(15 * time.Millisecond)
	}
	if got := logCount(); got != 0 {
		logMu.Lock()
		t.Fatalf("permission-denied retries logged %d lines within reminder window, want 0: %v", got, logs)
		logMu.Unlock()
	}

	// A missing permission is not repeated, even past the reminder interval.
	advanceClock(extenderTcpReminderInterval + time.Second)
	attemptsAfterInterval := udp53Attempts.Load()
	deadline = time.Now().Add(3 * time.Second)
	for udp53Attempts.Load() < attemptsAfterInterval+3 {
		if time.Now().After(deadline) {
			t.Fatal("expected additional retries after the interval")
		}
		time.Sleep(15 * time.Millisecond)
	}
	if got := logCount(); got != 0 {
		t.Fatalf("permission-denied retries logged %d lines after the interval, want 0", got)
	}

	// Changing the failure state (permission -> in_use) logs the new state once immediately.
	errMu.Lock()
	udp53Err = fmt.Errorf("listen udp :53: bind: %w", syscall.EADDRINUSE)
	errMu.Unlock()
	deadline = time.Now().Add(3 * time.Second)
	for logCount() < 1 {
		if time.Now().After(deadline) {
			t.Fatal("expected one log line when failure state changed from permission to in_use")
		}
		time.Sleep(15 * time.Millisecond)
	}
	attemptsAfterChange := udp53Attempts.Load()
	deadline = time.Now().Add(3 * time.Second)
	for udp53Attempts.Load() < attemptsAfterChange+3 {
		if time.Now().After(deadline) {
			t.Fatal("expected additional retries after state change")
		}
		time.Sleep(15 * time.Millisecond)
	}
	if got := logCount(); got != 1 {
		logMu.Lock()
		t.Fatalf("logged %d lines after state change, want 1: %v", got, logs)
		logMu.Unlock()
	}
}

func TestExtenderRoleUdpRetryServerRetiresOnPrimaryRestart(t *testing.T) {
	config := testExtenderRoleConfig(t)
	config.retryInterval = 30 * time.Millisecond

	var udp443Free atomic.Bool
	config.listenPacket = func(network string, address string) (net.PacketConn, error) {
		if strings.HasSuffix(address, ":443") && !udp443Free.Load() {
			return nil, fmt.Errorf("listen udp %s: bind: %w", address, syscall.EADDRINUSE)
		}
		return net.ListenPacket("udp", "127.0.0.1:0")
	}

	role, err := startExtenderRole(context.Background(), config)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() {
		closeExtenderRole(t, role)
		globalExtenderRole.Store(nil)
	})
	waitExtenderRoleReady(t, role)

	udp443Free.Store(true)
	deadline := time.Now().Add(5 * time.Second)
	for !containsString(role.snapshot().Carriers, connect.ExtenderCarrierQuic) {
		if time.Now().After(deadline) {
			t.Fatalf("udp 443 never recovered: %+v", role.snapshot())
		}
		time.Sleep(15 * time.Millisecond)
	}

	role.mu.Lock()
	if len(role.servers) != 2 {
		n := len(role.servers)
		role.mu.Unlock()
		t.Fatalf("expected 2 servers (primary + udp 443 retry), got %d", n)
	}
	primary := role.servers[0]
	udpSrv := role.servers[1]
	role.mu.Unlock()

	primary.Close()

	deadline = time.Now().Add(5 * time.Second)
	for {
		role.mu.Lock()
		replaced := len(role.servers) == 1 && role.servers[0] != primary && role.servers[0] != udpSrv
		role.mu.Unlock()
		if replaced {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("primary restart did not retire recovered udp server cleanly: %+v", role.snapshot())
		}
		time.Sleep(20 * time.Millisecond)
	}
}
