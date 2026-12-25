// The source every per-source bound counts (EXTENDER.md A5, A6, A9): an IPv4
// address, and the /64 of an IPv6 one.

package extender

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"testing"
)

// One host is usually given a whole /64, so its addresses are one source: they
// cannot take every connection slot and leave none for the clients of either
// family.
func TestExtenderIpv6SubnetSharesOneConnectionBudget(t *testing.T) {
	settings := DefaultExtenderSettings()
	server := NewExtenderServer(context.Background(), nil, nil, nil, &net.Dialer{}, settings)
	defer server.Close()

	remoteAddrs := []net.Addr{}
	for i := range 100 {
		for port := range settings.MaxConnectionCountPerSource {
			remoteAddr := &net.TCPAddr{IP: net.ParseIP(fmt.Sprintf("2001:db8::%x", i+1)), Port: port + 1}
			if server.beginConnection(remoteAddr) {
				remoteAddrs = append(remoteAddrs, remoteAddr)
			}
		}
	}
	if count := len(remoteAddrs); count != settings.MaxConnectionCountPerSource {
		t.Fatalf("one /64 took %d connections, expected the %d of one source", count, settings.MaxConnectionCountPerSource)
	}
	for _, other := range []string{"2001:db8:0:1::1", "203.0.113.9"} {
		remoteAddr := &net.TCPAddr{IP: net.ParseIP(other), Port: 1}
		if !server.beginConnection(remoteAddr) {
			t.Fatalf("%s was refused for the connections of another source", other)
		}
		remoteAddrs = append(remoteAddrs, remoteAddr)
	}

	// every slot is released under the key it was taken with
	for _, remoteAddr := range remoteAddrs {
		server.endConnection(remoteAddr)
	}
	if server.connectionCount != 0 || len(server.sourceConnectionCounts) != 0 {
		t.Fatalf("after release: %d connections, %d sources, expected none", server.connectionCount, len(server.sourceConnectionCounts))
	}
}

// The admission limits group a source by their own prefix, and exempt the
// prefixes an operator names, which can be a single address. Both judge the
// whole address and not the /64 the connection bounds count.
func TestExtenderAdmissionJudgesTheWholeIpv6Address(t *testing.T) {
	settings := DefaultExtenderSettings()
	settings.AdmissionIpv6PrefixBitCount = 128
	settings.AdmissionUnlimitedSources = []netip.Prefix{netip.MustParsePrefix("2001:db8::1/128")}
	admission := newExtenderAdmission(settings)

	if !admission.unlimitedSource("[2001:db8::1]:443") {
		t.Fatal("the named address is not exempt")
	}
	if admission.unlimitedSource("[2001:db8::2]:443") {
		t.Fatal("a neighbor of the named address is exempt")
	}
	one, ok := admission.subnetHashOf("[2001:db8::1]:443")
	if !ok {
		t.Fatal("an ipv6 source has no subnet hash")
	}
	two, _ := admission.subnetHashOf("[2001:db8::2]:443")
	if one == two {
		t.Fatal("two addresses share a subnet at a /128 width")
	}
}
