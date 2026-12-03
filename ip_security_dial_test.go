package connect

// The provider dial control (ip_security_dial.go): the address of each socket
// a remote client named, judged before the socket connects, by itself and
// as the control of the dialers the device-hosted extender forwards through.

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// testProviderDialControl is ProviderDialControl over injected networks.
func testProviderDialControl(networks *providerLocalNetworks) func(network string, address string, c syscall.RawConn) error {
	return func(network string, address string, c syscall.RawConn) error {
		return networks.inspectDial(address, DefaultProviderLocalSecurityPolicySettings())
	}
}

// assertProviderDialRefused checks that err is the control's refusal of
// address with reason, however the dialer wrapped it.
func assertProviderDialRefused(t *testing.T, err error, address string, reason SecurityPolicyReason) {
	t.Helper()
	var refused *ProviderDialRefusedError
	if !errors.As(err, &refused) {
		t.Errorf("%s: err = %v, want a provider dial refusal (%s)", address, err, reason)
		return
	}
	if refused.Address != address || refused.Reason != reason {
		t.Errorf("%s: refused %s for %s, want %s", address, refused.Address, refused.Reason, reason)
	}
}

// Every address the control receives: not public, provider-local (the host,
// its links, the /56 around its IPv6 address, an observed address in both
// forms, service anycast) and public.
func TestProviderDialControlRefusesNonPublicAndLocalAddresses(t *testing.T) {
	networks, _ := dialTestNetworks(t, false)
	networks.setObservedAddresses([]netip.Addr{netip.MustParseAddr("203.0.113.77")})
	control := testProviderDialControl(networks)

	for _, c := range []struct {
		address string
		reason  SecurityPolicyReason
		allowed bool
	}{
		{address: "10.0.0.1:443", reason: SecurityPolicyReasonNotPublic},
		{address: "192.168.1.1:80", reason: SecurityPolicyReasonNotPublic},
		{address: "127.0.0.1:6379", reason: SecurityPolicyReasonNotPublic},
		{address: "[::1]:443", reason: SecurityPolicyReasonNotPublic},
		{address: "169.254.169.254:80", reason: SecurityPolicyReasonNotPublic},
		{address: "100.100.100.100:53", reason: SecurityPolicyReasonNotPublic},
		{address: "[fd00::1]:443", reason: SecurityPolicyReasonNotPublic},
		{address: "[fe80::1%en0]:22", reason: SecurityPolicyReasonNotPublic},
		{address: "[::ffff:10.0.0.1]:443", reason: SecurityPolicyReasonNotPublic},
		// the synthetic speed server is served in memory, never dialed
		{address: "not an address", reason: SecurityPolicyReasonNotPublic},
		{address: "[2a01:4f8:c17:1234::10]:22", reason: SecurityPolicyReasonProviderLocal},
		{address: "[2a01:4f8:c17:1234::1]:80", reason: SecurityPolicyReasonProviderLocal},
		{address: "[2a01:4f8:c17:12ab::5]:443", reason: SecurityPolicyReasonProviderLocal},
		{address: "198.51.100.20:8080", reason: SecurityPolicyReasonProviderLocal},
		{address: "203.0.113.77:443", reason: SecurityPolicyReasonProviderLocal},
		{address: "[::ffff:203.0.113.77]:443", reason: SecurityPolicyReasonProviderLocal},
		{address: "192.0.0.9:5351", reason: SecurityPolicyReasonProviderLocal},
		{address: "[2001:1::1]:5351", reason: SecurityPolicyReasonProviderLocal},
		{address: "192.0.0.10:3478", reason: SecurityPolicyReasonProviderLocal},
		{address: "[::ffff:192.0.0.10]:3478", reason: SecurityPolicyReasonProviderLocal},
		{address: "[2001:1::2]:3478", reason: SecurityPolicyReasonProviderLocal},
		{address: "[2001:1::3]:53", reason: SecurityPolicyReasonProviderLocal},
		{address: "198.51.100.7:443", allowed: true},
		{address: "[2001:4860:4860::8888]:443", allowed: true},
		// global anycast no network in front of a provider answers: as112
		{address: "192.31.196.1:53", allowed: true},
	} {
		err := control("tcp", c.address, nil)
		if c.allowed {
			if err != nil {
				t.Errorf("%s: refused: %v", c.address, err)
			}
			continue
		}
		assertProviderDialRefused(t, err, c.address, c.reason)
	}
}

// With no successful read of this host's addresses, every otherwise public
// address is refused as provider-local-unknown; the rules that need no read
// still give their own reasons.
func TestProviderDialControlFailsClosedBeforeTheFirstRead(t *testing.T) {
	networks, fail := dialTestNetworks(t, true)
	control := testProviderDialControl(networks)

	assertProviderDialRefused(t, control("tcp4", "198.51.100.7:443", nil), "198.51.100.7:443", SecurityPolicyReasonProviderLocalUnknown)
	assertProviderDialRefused(t, control("udp4", "192.0.0.9:5351", nil), "192.0.0.9:5351", SecurityPolicyReasonProviderLocal)
	assertProviderDialRefused(t, control("tcp4", "10.0.0.1:443", nil), "10.0.0.1:443", SecurityPolicyReasonNotPublic)

	fail.Store(false)
	// the check is a guard: with no other guard live it reads before judging
	if err := control("tcp4", "198.51.100.7:443", nil); err != nil {
		t.Fatalf("a public address after a good read: %v", err)
	}
	if networks.guarded() {
		t.Fatal("the check kept its guard")
	}
}

func dialTestNetworks(t *testing.T, failed bool) (*providerLocalNetworks, *atomic.Bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	fail := &atomic.Bool{}
	fail.Store(failed)
	read := func() ([]net.Addr, error) {
		if fail.Load() {
			return nil, errors.New("netlink refused")
		}
		var addresses []net.Addr
		for _, value := range []string{"2a01:4f8:c17:1234::10/64", "198.51.100.20/32"} {
			ip, subnet, err := net.ParseCIDR(value)
			if err != nil {
				t.Fatal(err)
			}
			subnet.IP = ip
			addresses = append(addresses, subnet)
		}
		return addresses, nil
	}
	settings := defaultProviderLocalNetworksSettings()
	settings.RefreshInterval = 0
	return newProviderLocalNetworks(ctx, settings, read, time.After), fail
}
