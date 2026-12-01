package main

import (
	"net/netip"
	"testing"
)

// Feed subtraction must never retain reserved IPv4 or IPv6 ranges.
func TestFeedExclusionsAndProviderDestinations(t *testing.T) {
	reserved4 := mergeRanges(parseReserved())
	for _, cidr := range []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "198.18.0.0/15", "240.0.0.0/4", "192.0.0.9/32", "192.0.0.10/32"} {
		r := cidrRange(cidr)
		if len(subtractAll([]iprange{r}, reserved4)) != 0 {
			t.Errorf("feed retained %s", cidr)
		}
	}

	reserved6 := mergeRanges6(parseReserved6())
	for _, cidr := range []string{"100:0:0:1::/64", "2001::/32", "2001:2::/48", "2001:10::/28", "2001:db8::/32", "2002::/16", "3ffe::/16", "3fff::/20", "5f00::/16", "fec0::/10"} {
		lo, hi := prefixBounds6(netip.MustParsePrefix(cidr))
		if len(subtractAll6([]ip6range{{lo: lo, hi: hi}}, reserved6)) != 0 {
			t.Errorf("feed retained %s", cidr)
		}
	}

	for _, cidr := range []string{"2001:4860:4860::/48", "2003::/16", "2606:4700:4700::/48"} {
		lo, hi := prefixBounds6(netip.MustParsePrefix(cidr))
		got := subtractAll6([]ip6range{{lo: lo, hi: hi}}, reserved6)
		if len(got) != 1 || got[0].lo != lo || got[0].hi != hi {
			t.Errorf("public range %s was altered by reserved subtraction: %v", cidr, got)
		}
	}
}
