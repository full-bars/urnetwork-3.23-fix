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

	for _, cidr := range []string{
		// Public space adjacent to each added reserved IPv6 range (reserved
		// sides like 100::/64, 3ffe::/16, fe80::/10, and ff00::/8 are skipped
		// in favor of the nearest public neighbors in reservedCIDRs6).
		"100:0:0:2::/64",      // upper /64 neighbor of 100:0:0:1::/64 (lower 100::/64 is reserved)
		"101::/16",            // public space in the rest of 100::/8
		"2000:ffff::/32",      // lower /32 neighbor of 2001::/32
		"2001:1::/32",         // upper /32 neighbor of 2001::/32 (and lower side of 2001:2::/48)
		"2001:2:1::/48",       // upper /48 neighbor of 2001:2::/48
		"2001:3::/32",         // upper /32 neighbor of 2001:2::/48
		"2001:f::/32",         // lower neighbor of 2001:10::/28
		"2001:20::/28",        // upper /28 neighbor of 2001:10::/28
		"2001:4860:4860::/48", // public space on the 2001:4860::/32 side
		"2003::/16",
		"2606:4700:4700::/48",
		"3ffd::/16",      // lower /16 neighbor of 3ffe::/16 (and nearest public below 3fff::/20)
		"3fff:1000::/20", // upper /20 neighbor of 3fff::/20 (and 3fff:... side of 3ffe::/16)
		"5eff::/16",      // lower /16 neighbor of 5f00::/16
		"5f01::/16",      // upper /16 neighbor of 5f00::/16
		"fbff::/16",      // nearest non-reserved neighbor below fc00::/7
		"fe00::/9",       // nearest non-reserved neighbor below fe80::/10 (above fec0::/10 is ff00::/8)
	} {
		lo, hi := prefixBounds6(netip.MustParsePrefix(cidr))
		got := subtractAll6([]ip6range{{lo: lo, hi: hi}}, reserved6)
		if len(got) != 1 || got[0].lo != lo || got[0].hi != hi {
			t.Errorf("public range %s was altered by reserved subtraction: %v", cidr, got)
		}
	}
}
