package main

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/extender"
)

func TestExtenderDnsPrivilegedPortRequested(t *testing.T) {
	tests := map[string]bool{
		"":      true,
		"on":    true,
		"1":     true,
		"yes":   true,
		"off":   false,
		"0":     false,
		"false": false,
		"no":    false,
	}
	for value, want := range tests {
		got := extenderDnsPrivilegedPortRequested(func(string) string { return value })
		if got != want {
			t.Errorf("URNETWORK_EXTENDER_DNS53=%q: got %v, want %v", value, got, want)
		}
	}
}

func TestExtenderRoleEligibleOnlyForDirectSlot(t *testing.T) {
	proxied := &connect.ProxySettings{Address: "127.0.0.1:1080"}
	tests := []struct {
		name          string
		proxySettings *connect.ProxySettings
		directEnabled bool
		want          bool
	}{
		{"direct slot", nil, true, true},
		{"direct disabled", nil, false, false},
		{"proxied slot", proxied, true, false},
		{"proxied and direct disabled", proxied, false, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := extenderRoleEligible(test.proxySettings, test.directEnabled); got != test.want {
				t.Fatalf("got %v, want %v", got, test.want)
			}
		})
	}
}

func TestLoadOrCreateExtenderKeySeed(t *testing.T) {
	path := filepath.Join(t.TempDir(), extenderKeyFileName)

	seed, created, err := loadOrCreateExtenderKeySeed(path)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if !created {
		t.Fatal("first use did not create the key")
	}
	if len(seed) != 32 {
		t.Fatalf("seed is %d bytes, want 32", len(seed))
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if mode := info.Mode().Perm(); mode != 0600 {
		t.Fatalf("key mode is %04o, want 0600", mode)
	}

	again, created, err := loadOrCreateExtenderKeySeed(path)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if created {
		t.Fatal("reload regenerated the key")
	}
	if string(again) != string(seed) {
		t.Fatal("reload returned a different seed")
	}
}

func TestLoadOrCreateExtenderKeySeedRefusesCorruptFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), extenderKeyFileName)
	corrupt := []byte("short")
	if err := os.WriteFile(path, corrupt, 0600); err != nil {
		t.Fatal(err)
	}

	_, _, err := loadOrCreateExtenderKeySeed(path)
	if err == nil {
		t.Fatal("a corrupt key file was accepted")
	}
	if !strings.Contains(err.Error(), "refusing to replace") {
		t.Fatalf("unexpected error: %v", err)
	}
	after, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(after) != string(corrupt) {
		t.Fatal("the corrupt key file was silently replaced")
	}
}

func TestDefaultExtenderRoleConfigPorts(t *testing.T) {
	config := defaultExtenderRoleConfig()

	modes := config.ports[connect.ExtenderTcpPort]
	if !containsConnectMode(modes, connect.ExtenderConnectModeTcpTls) {
		t.Fatalf("tcp %d does not carry the tcp carrier: %v", connect.ExtenderTcpPort, modes)
	}
	if !containsConnectMode(modes, connect.ExtenderConnectModeQuic) {
		t.Fatalf("tcp %d does not carry the quic carrier: %v", connect.ExtenderTcpPort, modes)
	}
	dnsModes := config.ports[connect.ExtenderDnsPort]
	if !containsConnectMode(dnsModes, connect.ExtenderConnectModeDns) {
		t.Fatalf("dns %d does not carry the dns carrier: %v", connect.ExtenderDnsPort, dnsModes)
	}
	if config.retryInterval != extenderTcpRetryInterval {
		t.Fatalf("retry interval is %s, want %s", config.retryInterval, extenderTcpRetryInterval)
	}
}

func containsConnectMode(modes []connect.ExtenderConnectMode, want connect.ExtenderConnectMode) bool {
	for _, mode := range modes {
		if mode == want {
			return true
		}
	}
	return false
}

func testExtenderRoleConfig(t *testing.T) extenderRoleConfig {
	t.Helper()
	return extenderRoleConfig{
		keyPath: filepath.Join(t.TempDir(), extenderKeyFileName),
		ports: map[int][]connect.ExtenderConnectMode{
			connect.ExtenderTcpPort: {
				connect.ExtenderConnectModeTcpTls,
				connect.ExtenderConnectModeQuic,
			},
			connect.ExtenderDnsPort: {
				connect.ExtenderConnectModeDns,
			},
		},
		retryInterval: time.Second,
		listen: func(network string, address string) (net.Listener, error) {
			return net.Listen("tcp", "127.0.0.1:0")
		},
		listenPacket: func(network string, address string) (net.PacketConn, error) {
			return net.ListenPacket("udp", "127.0.0.1:0")
		},
		forwardDialer: &net.Dialer{Timeout: time.Second},
	}
}

func waitExtenderRoleReady(t *testing.T, role *extenderRole) {
	t.Helper()
	select {
	case <-role.Ready():
	case <-time.After(15 * time.Second):
		t.Fatal("extender role did not finish its first bind attempt")
	}
}

func closeExtenderRole(t *testing.T, role *extenderRole) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		role.CloseAndWait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("extender role did not stop")
	}
}

func TestExtenderRoleBindsAllCarriersAndStopsCleanly(t *testing.T) {
	config := testExtenderRoleConfig(t)
	role, err := startExtenderRole(context.Background(), config)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	waitExtenderRoleReady(t, role)

	snapshot := role.snapshot()
	if snapshot.State != extenderStateServing {
		t.Fatalf("state is %q, want %q (listen errors: %v)", snapshot.State, extenderStateServing, snapshot.ListenErrors)
	}
	for _, carrier := range []string{
		connect.ExtenderCarrierTcp,
		connect.ExtenderCarrierQuic,
		connect.ExtenderCarrierDns,
	} {
		if !containsString(snapshot.Carriers, carrier) {
			t.Fatalf("carrier %q is not listening; carriers=%v errors=%v", carrier, snapshot.Carriers, snapshot.ListenErrors)
		}
	}
	if len(snapshot.DnsPorts) != 1 || snapshot.DnsPorts[0] != connect.ExtenderDnsPort {
		t.Fatalf("dns ports are %v, want [%d]", snapshot.DnsPorts, connect.ExtenderDnsPort)
	}
	metrics := renderExtenderRoleMetrics(snapshot)
	for _, want := range []string{
		"urnet_extender_enabled 1",
		`urnet_extender_state{state="serving"} 1`,
		`urnet_extender_carrier_listening{carrier="tcp"} 1`,
		`urnet_extender_carrier_listening{carrier="quic"} 1`,
		`urnet_extender_carrier_listening{carrier="dns"} 1`,
	} {
		if !strings.Contains(metrics, want) {
			t.Fatalf("metrics are missing %q:\n%s", want, metrics)
		}
	}

	closeExtenderRole(t, role)
	if state := role.snapshot().State; state != extenderStateClosed {
		t.Fatalf("state after close is %q, want %q", state, extenderStateClosed)
	}
}

func TestExtenderRoleOpensNothingElseWhenTcpIsTaken(t *testing.T) {
	config := testExtenderRoleConfig(t)
	config.listen = func(network string, address string) (net.Listener, error) {
		return nil, errors.New("bind: address already in use")
	}
	role, err := startExtenderRole(context.Background(), config)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	waitExtenderRoleReady(t, role)
	t.Cleanup(func() { globalExtenderRole.Store(nil) })

	snapshot := role.snapshot()
	if snapshot.State != extenderStateTcpUnavailable {
		t.Fatalf("state is %q, want %q", snapshot.State, extenderStateTcpUnavailable)
	}
	if containsString(snapshot.Carriers, connect.ExtenderCarrierTcp) {
		t.Fatalf("tcp is claimed listening: %v", snapshot.Carriers)
	}
	// tcp 443 gates the role (as upstream): while it fails, no other port opens
	if len(snapshot.Carriers) != 0 || len(snapshot.DnsPorts) != 0 {
		t.Fatalf("carriers are open without tcp 443: %v dns=%v", snapshot.Carriers, snapshot.DnsPorts)
	}
	if !strings.Contains(snapshot.ListenErrors[connect.ExtenderCarrierTcp], "address already in use") {
		t.Fatalf("tcp listen error is not recorded: %v", snapshot.ListenErrors)
	}
	metrics := renderExtenderRoleMetrics(snapshot)
	for _, want := range []string{
		`urnet_extender_state{state="tcp_unavailable"} 1`,
		`urnet_extender_carrier_listening{carrier="tcp"} 0`,
		`urnet_extender_carrier_listen_error{carrier="tcp"} 1`,
		`urnet_extender_carrier_listening{carrier="quic"} 0`,
	} {
		if !strings.Contains(metrics, want) {
			t.Fatalf("metrics are missing %q:\n%s", want, metrics)
		}
	}

	closeExtenderRole(t, role)
}

// Once tcp 443 can be bound, the whole role comes up on the next attempt.
func TestExtenderRoleOpensEverythingOnceTcpIsFree(t *testing.T) {
	config := testExtenderRoleConfig(t)
	config.retryInterval = 100 * time.Millisecond
	var free atomic.Bool
	config.listen = func(network string, address string) (net.Listener, error) {
		if !free.Load() {
			return nil, errors.New("bind: address already in use")
		}
		return net.Listen("tcp", "127.0.0.1:0")
	}
	role, err := startExtenderRole(context.Background(), config)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	waitExtenderRoleReady(t, role)
	t.Cleanup(func() { globalExtenderRole.Store(nil) })
	if len(role.snapshot().Carriers) != 0 {
		t.Fatalf("carriers open while tcp is taken: %v", role.snapshot().Carriers)
	}
	free.Store(true)
	deadline := time.Now().Add(10 * time.Second)
	for role.snapshot().State != extenderStateServing {
		if time.Now().After(deadline) {
			t.Fatalf("role never came up after tcp was freed: %+v", role.snapshot())
		}
		time.Sleep(50 * time.Millisecond)
	}
	for _, carrier := range []string{connect.ExtenderCarrierTcp, connect.ExtenderCarrierQuic, connect.ExtenderCarrierDns} {
		if !containsString(role.snapshot().Carriers, carrier) {
			t.Fatalf("carrier %q missing after recovery: %v", carrier, role.snapshot().Carriers)
		}
	}
	closeExtenderRole(t, role)
}

func TestExtenderRoleProductionPortsLiveBind(t *testing.T) {
	// Opt-in: 443 is privileged on most hosts, and this binds the real
	// production ports rather than the loopback ephemeral ones. Run it as
	// root with URNETWORK_EXTENDER_LIVE_BIND=1 when verifying a release.
	if os.Getenv("URNETWORK_EXTENDER_LIVE_BIND") != "1" {
		t.Skip("set URNETWORK_EXTENDER_LIVE_BIND=1 (and run privileged) to bind the production ports")
	}
	config := defaultExtenderRoleConfig()
	config.keyPath = filepath.Join(t.TempDir(), extenderKeyFileName)
	config.retryInterval = 500 * time.Millisecond
	role, err := startExtenderRole(context.Background(), config)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	waitExtenderRoleReady(t, role)
	t.Cleanup(func() { globalExtenderRole.Store(nil) })

	snapshot := role.snapshot()
	if snapshot.State != extenderStateServing {
		t.Fatalf("state is %q, want %q (listen errors: %v)", snapshot.State, extenderStateServing, snapshot.ListenErrors)
	}
	for _, carrier := range []string{
		connect.ExtenderCarrierTcp,
		connect.ExtenderCarrierQuic,
		connect.ExtenderCarrierDns,
	} {
		if !containsString(snapshot.Carriers, carrier) {
			t.Fatalf("carrier %q is not listening; carriers=%v errors=%v", carrier, snapshot.Carriers, snapshot.ListenErrors)
		}
	}
	if !slices.Contains(snapshot.DnsPorts, connect.ExtenderDnsPort) {
		t.Fatalf("dns ports are %v, want %d", snapshot.DnsPorts, connect.ExtenderDnsPort)
	}
	closeExtenderRole(t, role)
}

func TestExtenderRoleDns53FailureKeepsServing(t *testing.T) {
	config := testExtenderRoleConfig(t)
	config.dnsPrivilegedPort = true
	config.listenPacket = func(network string, address string) (net.PacketConn, error) {
		if address == ":53" {
			return nil, errors.New("bind: address already in use")
		}
		return net.ListenPacket("udp", "127.0.0.1:0")
	}
	role, err := startExtenderRole(context.Background(), config)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	waitExtenderRoleReady(t, role)
	t.Cleanup(func() { globalExtenderRole.Store(nil) })

	snapshot := role.snapshot()
	if snapshot.State != extenderStateServing {
		t.Fatalf("state is %q, want %q", snapshot.State, extenderStateServing)
	}
	if !slices.Equal(snapshot.DnsPorts, []int{connect.ExtenderDnsPort}) {
		t.Fatalf("dns ports are %v, want [%d]", snapshot.DnsPorts, connect.ExtenderDnsPort)
	}
	if 0 < len(snapshot.ListenErrors[connect.ExtenderCarrierDns]) {
		t.Fatalf("dns carrier is marked failed though 4053 serves: %v", snapshot.ListenErrors)
	}

	closeExtenderRole(t, role)
}

// A lost dns port names itself, not the whole dns carrier.
func TestCarrierListenLostPortsNamesLostDnsPort(t *testing.T) {
	lost := errors.New("socket failed")
	where, ports := carrierListenLostPorts(connect.ExtenderCarrierDns, map[int]error{connect.DefaultDnsPort: lost, connect.ExtenderDnsPort: nil}, []int{connect.ExtenderDnsPort})
	if where != " on port 53" || ports != "port 53" {
		t.Fatalf("one lost port = (%q, %q)", where, ports)
	}
	where, ports = carrierListenLostPorts(connect.ExtenderCarrierDns, map[int]error{connect.DefaultDnsPort: lost, connect.ExtenderDnsPort: lost}, nil)
	if where != " on port 53 and port 4053" || ports != "port 53 and port 4053" {
		t.Fatalf("both ports lost = (%q, %q)", where, ports)
	}
	if where, ports := carrierListenLostPorts(connect.ExtenderCarrierTcp, map[int]error{53: lost}, nil); where != "" || ports != "" {
		t.Fatalf("tcp carrier got a dns port label: (%q, %q)", where, ports)
	}
}

func TestExtenderRoleMetricsOffAndRelayedBytes(t *testing.T) {
	off := renderExtenderRoleMetrics(extenderRoleSnapshot{})
	for _, want := range []string{
		"urnet_extender_enabled 0",
		`urnet_extender_state{state="off"} 1`,
		`urnet_extender_carrier_listening{carrier="tcp"} 0`,
		`urnet_extender_carrier_listening{carrier="webrtc"} 0`,
		`urnet_extender_relay_bytes_total{dir="ingress"} 0`,
	} {
		if !strings.Contains(off, want) {
			t.Fatalf("off metrics are missing %q:\n%s", want, off)
		}
	}

	serving := renderExtenderRoleMetrics(extenderRoleSnapshot{
		Enabled:     true,
		State:       extenderStateServing,
		Carriers:    []string{connect.ExtenderCarrierTcp, connect.ExtenderCarrierWebRtc},
		Connections: 2,
		Stats: extender.ExtenderStats{
			IngressByteCount: 1234,
			EgressByteCount:  5678,
		},
		TcpRetries: 3,
	})
	for _, want := range []string{
		"urnet_extender_enabled 1",
		`urnet_extender_carrier_listening{carrier="webrtc"} 1`,
		`urnet_extender_connections_active 2`,
		`urnet_extender_relay_bytes_total{dir="ingress"} 1234`,
		`urnet_extender_relay_bytes_total{dir="egress"} 5678`,
		"urnet_extender_tcp_retry_total 3",
	} {
		if !strings.Contains(serving, want) {
			t.Fatalf("serving metrics are missing %q:\n%s", want, serving)
		}
	}
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

// Counts folded in from a retired server must stay in the cumulative metrics:
// snapshot starts from the base maps the retire path accumulates.
func TestExtenderRoleSnapshotKeepsRetiredServerCounts(t *testing.T) {
	role := &extenderRole{
		baseServiceCounts: map[string]uint64{"feed": 3},
		baseRefusalCounts: map[string]uint64{"country": 2},
		baseCarrierServedCounts: map[string]uint64{
			extender.ExtenderCarrierTcp443:  10,
			extender.ExtenderCarrierUdp4053: 4,
		},
		baseCarrierRefusalCounts: map[string]map[string]uint64{
			extender.ExtenderCarrierTcp443: {"service": 2},
			extender.ExtenderCarrierUdp53:  {"admission source": 1},
		},
	}
	snapshot := role.snapshot()
	if snapshot.ServiceCounts["feed"] != 3 {
		t.Fatalf("service counts = %v, expected the retired feed count", snapshot.ServiceCounts)
	}
	if snapshot.RefusalCounts["country"] != 2 {
		t.Fatalf("refusal counts = %v, expected the retired country refusal", snapshot.RefusalCounts)
	}
	if snapshot.CarrierServedCounts[extender.ExtenderCarrierTcp443] != 10 || snapshot.CarrierServedCounts[extender.ExtenderCarrierUdp4053] != 4 {
		t.Fatalf("carrier served counts = %v", snapshot.CarrierServedCounts)
	}
	if snapshot.CarrierRefusalCounts[extender.ExtenderCarrierTcp443]["service"] != 2 || snapshot.CarrierRefusalCounts[extender.ExtenderCarrierUdp53]["admission source"] != 1 {
		t.Fatalf("carrier refusal counts = %v", snapshot.CarrierRefusalCounts)
	}
	metrics := renderExtenderRoleMetrics(snapshot)
	for _, want := range []string{
		`urnet_extender_carrier_requests_total{carrier="tcp-443",outcome="served"} 10`,
		`urnet_extender_carrier_requests_total{carrier="tcp-443",outcome="refused"} 2`,
		`urnet_extender_carrier_requests_total{carrier="udp-443",outcome="served"} 0`,
		`urnet_extender_carrier_requests_total{carrier="udp-4053",outcome="served"} 4`,
		`urnet_extender_carrier_requests_total{carrier="udp-53",outcome="refused"} 1`,
		`urnet_extender_carrier_refused_total{carrier="tcp-443",stage="service"} 2`,
		`urnet_extender_carrier_refused_total{carrier="udp-53",stage="admission source"} 1`,
	} {
		if !strings.Contains(metrics, want) {
			t.Fatalf("metrics missing %q:\n%s", want, metrics)
		}
	}
}
