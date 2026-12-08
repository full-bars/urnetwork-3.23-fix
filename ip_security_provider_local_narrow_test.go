package connect

// The provider-local rule (owner decisions, 2026-12-03 and 2026-12-08): an
// interface IPv4 address is local as itself and its prefix only when it is /28
// or narrower, an interface IPv6 address with the /56 around it (a wider
// interface prefix only down to /48), and before the first interface read the
// rule allows what the anycast and observed addresses do not cover. A
// provider-local refusal is a drop that reports no abuse.

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// providerLocalNarrowNetworks is a snapshot over a fixed address read, with no
// refresh loop interval and no real wait.
func providerLocalNarrowNetworks(t *testing.T, cidrs ...string) *providerLocalNetworks {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	addresses := make([]net.Addr, 0, len(cidrs))
	for _, value := range cidrs {
		ip, subnet, err := net.ParseCIDR(value)
		if err != nil {
			t.Fatal(err)
		}
		subnet.IP = ip
		addresses = append(addresses, subnet)
	}
	settings := defaultProviderLocalNetworksSettings()
	settings.RefreshInterval = 0
	return newProviderLocalNetworks(ctx, settings, func() ([]net.Addr, error) {
		return addresses, nil
	}, time.After)
}

// providerLocalNarrowGuard is the guard over the default settings unless a
// width is given.
func providerLocalNarrowGuard(t *testing.T, networks *providerLocalNetworks, ipv6PrefixBits int) *providerLocalGuard {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return newProviderLocalGuard(ctx, &ProviderLocalSecurityPolicySettings{Ipv6PrefixBits: ipv6PrefixBits}, networks)
}

func assertProviderLocalNarrow(t *testing.T, guard *providerLocalGuard, literal string, want providerLocalVerdict) {
	t.Helper()
	got := guard.inspect(net.ParseIP(literal))
	if got != want {
		t.Errorf("local(%s) = %s, want %s", literal, providerLocalNarrowVerdictName(got), providerLocalNarrowVerdictName(want))
	}
}

func providerLocalNarrowVerdictName(verdict providerLocalVerdict) string {
	if verdict == providerLocalYes {
		return "yes"
	}
	return "no"
}

// The width an interface address adds. An IPv4 address is local as itself,
// and its interface prefix is local whole only when it is /28 or narrower. An
// IPv6 address is local with the /56 around it, never narrower than its /64
// even for a /128. An IPv6 interface prefix wider than /56 is kept as reported
// down to /48, and a wider one (a /40, a /0) adds only the /56.
func TestProviderLocalInterfaceWidths(t *testing.T) {
	networks := providerLocalNarrowNetworks(t,
		"198.51.100.20/29",
		"93.184.216.34/28",
		"93.184.220.34/27",
		"203.0.113.10/16",
		"2a01:4f8:c17:1234::10/64",
		"2a02:8070:aa00:1::7/128",
		"2a03:2000::5/40",
		"2a04:2000::5/0",
		"2a05:2000:aa00::1/48",
		"2a06:2000:aa00::1/47",
		"2a07:2000:aa00:1::1/52",
	)
	guard := providerLocalNarrowGuard(t, networks, DefaultProviderLocalSecurityPolicySettings().Ipv6PrefixBits)

	for _, c := range []struct {
		literal string
		want    providerLocalVerdict
	}{
		// a /29 is local whole
		{"198.51.100.20", providerLocalYes},
		{"198.51.100.16", providerLocalYes},
		{"198.51.100.23", providerLocalYes},
		{"198.51.100.15", providerLocalNo},
		{"198.51.100.24", providerLocalNo},
		// a /28 is the widest whole prefix
		{"93.184.216.32", providerLocalYes},
		{"93.184.216.47", providerLocalYes},
		{"93.184.216.31", providerLocalNo},
		{"93.184.216.48", providerLocalNo},
		// a /27 and a /16 add the address only
		{"93.184.220.34", providerLocalYes},
		{"93.184.220.33", providerLocalNo},
		{"93.184.220.35", providerLocalNo},
		{"203.0.113.10", providerLocalYes},
		{"203.0.113.11", providerLocalNo},
		{"203.0.112.255", providerLocalNo},
		{"::ffff:203.0.113.10", providerLocalYes},
		// a /64 interface address covers the /56 around it
		{"2a01:4f8:c17:1234::10", providerLocalYes},
		{"2a01:4f8:c17:12ab::5", providerLocalYes},
		{"2a01:4f8:c17:12ff:ffff:ffff:ffff:ffff", providerLocalYes},
		{"2a01:4f8:c17:1300::1", providerLocalNo},
		{"2a01:4f8:c17:11ff::1", providerLocalNo},
		// a /128 covers the /56 as well
		{"2a02:8070:aa00:1::7", providerLocalYes},
		{"2a02:8070:aa00:ff::1", providerLocalYes},
		{"2a02:8070:aa00:100::1", providerLocalNo},
		// a /40 interface prefix is wider than /48 and adds only the /56
		{"2a03:2000::5", providerLocalYes},
		{"2a03:2000:0:ff::1", providerLocalYes},
		{"2a03:2000:0:100::1", providerLocalNo},
		{"2a03:2000:ff:ffff::1", providerLocalNo},
		// a /0 interface prefix adds only the /56, not the world
		{"2a04:2000::5", providerLocalYes},
		{"2a04:2000:0:ff::1", providerLocalYes},
		{"2a04:2000:0:100::1", providerLocalNo},
		{"2a04:9999::1", providerLocalNo},
		{"2001:4860:4860::8888", providerLocalNo},
		{"8.8.8.8", providerLocalNo},
		// a /48 interface prefix is kept as reported
		{"2a05:2000:aa00:ffff::1", providerLocalYes},
		{"2a05:2000:aa01::1", providerLocalNo},
		// a /47 is wider than the cap and adds only the /56
		{"2a06:2000:aa00:ff::1", providerLocalYes},
		{"2a06:2000:aa00:100::1", providerLocalNo},
		{"2a06:2000:aa01::1", providerLocalNo},
		// a /52 is within the cap and local as reported
		{"2a07:2000:aa00:fff::1", providerLocalYes},
		{"2a07:2000:aa00:1000::1", providerLocalNo},
	} {
		assertProviderLocalNarrow(t, guard, c.literal, c.want)
	}
	// a configured width of 64 narrows the /56 around an address to its /64
	narrowGuard := providerLocalNarrowGuard(t, networks, 64)
	assertProviderLocalNarrow(t, narrowGuard, "2a01:4f8:c17:1234::99", providerLocalYes)
	assertProviderLocalNarrow(t, narrowGuard, "2a01:4f8:c17:12ab::5", providerLocalNo)
	assertProviderLocalNarrow(t, narrowGuard, "2a03:2000:0:1::1", providerLocalNo)
}

// The width setting: the default is /56, values outside 1 to 64 mean 64, and
// the width applies to an observed IPv6 address.
func TestProviderLocalIpv6PrefixBitsNarrowed(t *testing.T) {
	if bits := DefaultProviderLocalSecurityPolicySettings().Ipv6PrefixBits; bits != 56 {
		t.Fatalf("default Ipv6PrefixBits = %d, want 56", bits)
	}
	for _, c := range []struct{ setting, want int }{
		{64, 64}, {56, 56}, {1, 1}, {0, 64}, {-8, 64}, {65, 64}, {128, 64},
	} {
		settings := &ProviderLocalSecurityPolicySettings{Ipv6PrefixBits: c.setting}
		if got := settings.effectiveIpv6PrefixBits(); got != c.want {
			t.Errorf("effectiveIpv6PrefixBits(%d) = %d, want %d", c.setting, got, c.want)
		}
	}

	networks := providerLocalNarrowNetworks(t, "192.168.1.20/24")
	guard := providerLocalNarrowGuard(t, networks, 64)
	networks.setObservedAddresses([]netip.Addr{
		netip.MustParseAddr("203.0.113.77"),
		netip.MustParseAddr("2a01:4f8:c17:5678::99"),
	})
	assertProviderLocalNarrow(t, guard, "203.0.113.77", providerLocalYes)
	assertProviderLocalNarrow(t, guard, "203.0.113.78", providerLocalNo)
	assertProviderLocalNarrow(t, guard, "2a01:4f8:c17:5678::1", providerLocalYes)
	assertProviderLocalNarrow(t, guard, "2a01:4f8:c17:5678:ffff:ffff:ffff:ffff", providerLocalYes)
	assertProviderLocalNarrow(t, guard, "2a01:4f8:c17:5679::1", providerLocalNo)
	wideGuard := providerLocalNarrowGuard(t, networks, 56)
	assertProviderLocalNarrow(t, wideGuard, "2a01:4f8:c17:56ff::1", providerLocalYes)
	assertProviderLocalNarrow(t, wideGuard, "2a01:4f8:c17:5700::1", providerLocalNo)
}

// providerLocalNarrowLog records the rule's own lines, which it logs through
// the package default logger.
type providerLocalNarrowLog struct {
	Logger
	stateLock sync.Mutex
	lines     []string
}

func (self *providerLocalNarrowLog) record(format string, args ...any) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.lines = append(self.lines, fmt.Sprintf(format, args...))
}

func (self *providerLocalNarrowLog) Warningf(format string, args ...any) {
	self.record(format, args...)
}
func (self *providerLocalNarrowLog) Infof(format string, args ...any) { self.record(format, args...) }

func (self *providerLocalNarrowLog) providerLocalLines() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	var lines []string
	for _, line := range self.lines {
		if strings.Contains(line, "provider local addresses") {
			lines = append(lines, line)
		}
	}
	return lines
}

// Before the first interface read succeeds the rule is open: an otherwise
// public destination is allowed, while the anycast and observed addresses,
// which need no read, stay local. A refused read logs one warning without an
// address; the read that ends the period logs one recovery line.
func TestProviderLocalAllowsBeforeTheFirstReadNarrowed(t *testing.T) {
	testLog := &providerLocalNarrowLog{Logger: DefaultLogger()}
	previousLogger := DefaultLogger()
	SetDefaultLogger(testLog)
	t.Cleanup(func() { SetDefaultLogger(previousLogger) })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	failing := true
	read := func() ([]net.Addr, error) {
		if failing {
			return nil, errors.New("netlink refused")
		}
		return providerLocalNarrowAddress(t, "2a01:4f8:c17:1234::10/64"), nil
	}
	settings := defaultProviderLocalNetworksSettings()
	settings.RefreshInterval = 0
	networks := newProviderLocalNetworks(ctx, settings, read, time.After)
	policy := DefaultEgressSecurityPolicyWithStats(ctx, DefaultSecurityPolicyStatsCollector()).(*egressSecurityPolicy)
	release := networks.acquire()
	t.Cleanup(release)
	policy.providerLocal = newProviderLocalGuard(ctx, nil, networks)

	if networks.snapshot.Load() != nil {
		t.Fatal("a snapshot exists after a failed read")
	}
	lines := testLog.providerLocalLines()
	if len(lines) != 1 || !strings.Contains(lines[0], "allowed until a read succeeds") {
		t.Fatalf("lines after the refused read = %q, want one warning", lines)
	}
	if strings.Contains(lines[0], "198.51.100") || strings.Contains(lines[0], "2a01:") {
		t.Fatalf("the warning names an address: %q", lines[0])
	}

	public := &IpPath{
		Version:         4,
		Protocol:        IpProtocolTcp,
		SourceIp:        net.ParseIP("10.0.0.2").To4(),
		SourcePort:      41000,
		DestinationIp:   net.ParseIP("198.51.100.7").To4(),
		DestinationPort: 8080,
	}
	if r, err := policy.Inspect(protocol.ProvideMode_Public, public, nil); err != nil || r != SecurityPolicyResultAllow {
		t.Fatalf("before the first read: %s (%v), want allow", r, err)
	}
	if r, _ := policy.Inspect(protocol.ProvideMode_Network, public, nil); r != SecurityPolicyResultAllow {
		t.Fatalf("network before the first read: %s, want allow", r)
	}
	private := *public
	private.DestinationIp = net.ParseIP("10.0.0.5").To4()
	if r, _ := policy.Inspect(protocol.ProvideMode_Public, &private, nil); r != SecurityPolicyResultIncident {
		t.Fatalf("a private destination before the first read: %s, want incident", r)
	}
	anycast := *public
	anycast.DestinationIp = net.ParseIP("192.0.0.9").To4()
	anycast.DestinationPort = 5351
	if r, _ := policy.Inspect(protocol.ProvideMode_Public, &anycast, nil); r != SecurityPolicyResultDrop {
		t.Fatalf("service anycast before the first read: %s, want drop", r)
	}
	networks.setObservedAddresses([]netip.Addr{netip.MustParseAddr("203.0.113.10")})
	observed := *public
	observed.DestinationIp = net.ParseIP("203.0.113.10").To4()
	if r, _ := policy.Inspect(protocol.ProvideMode_Public, &observed, nil); r != SecurityPolicyResultDrop {
		t.Fatalf("an observed address before the first read: %s, want drop", r)
	}

	// the first good read ends the open state with one recovery line
	failing = false
	networks.refresh()
	lines = testLog.providerLocalLines()
	if len(lines) != 2 || !strings.Contains(lines[1], "readable again") {
		t.Fatalf("lines after the recovery = %q, want one recovery line", lines)
	}
	local := *public
	local.Version = 6
	local.SourceIp = net.ParseIP("fd00::9")
	local.DestinationIp = net.ParseIP("2a01:4f8:c17:1234::10")
	if r, _ := policy.Inspect(protocol.ProvideMode_Public, &local, nil); r != SecurityPolicyResultDrop {
		t.Fatalf("the interface address after the first good read: %s, want drop", r)
	}
}

func providerLocalNarrowAddress(t *testing.T, value string) []net.Addr {
	t.Helper()
	ip, subnet, err := net.ParseCIDR(value)
	if err != nil {
		t.Fatal(err)
	}
	subnet.IP = ip
	return []net.Addr{subnet}
}

// providerLocalNarrowRecordingOob records the peer audits a client sends.
type providerLocalNarrowRecordingOob struct {
	stateLock  sync.Mutex
	abuseCount int
}

func (self *providerLocalNarrowRecordingOob) SendControl(frames []*protocol.Frame, callback OobResultFunction) {
	for _, frame := range frames {
		if frame.MessageType == protocol.MessageType_TransferPeerAudit {
			if message, err := FromFrame(frame); err == nil {
				if audit, ok := message.(*protocol.PeerAudit); ok && audit.Abuse {
					self.stateLock.Lock()
					self.abuseCount += 1
					self.stateLock.Unlock()
				}
			}
		}
		MessagePoolReturn(frame.MessageBytes)
	}
	if callback != nil {
		callback(nil, nil)
	}
}

func (self *providerLocalNarrowRecordingOob) abuses() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.abuseCount
}

// A provider-local refusal drops the packet and reports no abuse, on the
// packet path and on the fragment path, while a not-public destination still
// reports as before.
func TestProviderLocalRefusalReportsNoAbuse(t *testing.T) {
	oob := &providerLocalNarrowRecordingOob{}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	clientSettings := DefaultClientSettings()
	clientSettings.Log = NewNoopLogger()
	client := NewClient(ctx, NewId(), oob, clientSettings)
	t.Cleanup(client.Cancel)

	networks := providerLocalNarrowNetworks(t, "2a01:4f8:c17:1234::10/64", "8.8.4.4/32")
	natSettings := DefaultLocalUserNatSettings()
	natSettings.TcpBufferSettings.DialContextSettings = &DialContextSettings{
		DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			return nil, errors.New("test dialer")
		},
	}
	nat := NewLocalUserNat(ctx, "provider-local-narrow", nil, natSettings)
	t.Cleanup(nat.Close)
	provider := NewRemoteUserNatProvider(client, nat, nil, DefaultRemoteUserNatProviderSettings())
	t.Cleanup(provider.Close)
	provider.securityPolicy.(*egressSecurityPolicy).providerLocal = newProviderLocalGuard(ctx, DefaultProviderLocalSecurityPolicySettings(), networks)

	source := TransferPath{SourceId: NewId()}
	// 8.8.4.4 is this provider host's public interface address
	packet := blockerTestTcp4Packet(net.ParseIP("8.8.4.4"), 41000, 443, 0x02)
	pooled := MessagePoolCopy(packet)
	frame, err := ToFrame(&protocol.IpPacketToProvider{
		IpPacket: &protocol.IpPacket{PacketBytes: pooled},
	}, DefaultProtocolVersion)
	if err != nil {
		t.Fatal(err)
	}
	provider.ClientReceive(source, []*protocol.Frame{frame}, Peer{ProvideMode: protocol.ProvideMode_Public})
	if got := oob.abuses(); got != 0 {
		t.Fatalf("%d abuse reports for a provider-local refusal, want none", got)
	}

	notPublic := blockerTestTcp4Packet(net.ParseIP("10.0.0.5"), 41001, 443, 0x02)
	pooled = MessagePoolCopy(notPublic)
	frame, err = ToFrame(&protocol.IpPacketToProvider{
		IpPacket: &protocol.IpPacket{PacketBytes: pooled},
	}, DefaultProtocolVersion)
	if err != nil {
		t.Fatal(err)
	}
	provider.ClientReceive(source, []*protocol.Frame{frame}, Peer{ProvideMode: protocol.ProvideMode_Public})
	if got := oob.abuses(); got != 1 {
		t.Fatalf("%d abuse reports for a not-public destination, want 1", got)
	}
}
