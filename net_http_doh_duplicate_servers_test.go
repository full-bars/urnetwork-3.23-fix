package connect

import (
	"fmt"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func TestParseDnsServersDropsDuplicates(t *testing.T) {
	servers, err := ParseDnsServers("https://192.0.2.1/dns-query,192.0.2.53,https://192.0.2.1/dns-query,192.0.2.53,2001:db8::53,2001:db8:0::53")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(servers.DohUrls, []string{"https://192.0.2.1/dns-query"}) ||
		!slices.Equal(servers.PlainIpv4, []string{"192.0.2.53"}) ||
		!slices.Equal(servers.PlainIpv6, []string{"2001:db8::53"}) {
		t.Errorf("duplicates kept: %v", servers)
	}
}

// A server named twice is asked once, so a lookup over one ip family ends when
// every server failed and goes on to the backups.
func TestDohServerNamedTwiceStillReachesTheBackups(t *testing.T) {
	for _, ipVersion := range []int{4, 6} {
		t.Run(fmt.Sprintf("ip version %d", ipVersion), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				defer SetUserDnsServers(UserDnsServers())
				named := "https://192.0.2.53/dns-query"
				SetUserDnsServers(DnsServers{DohUrls: []string{named, named}})
				primaries, backups := shippedDohTiers(ipVersion)
				network := newDohTierTestNetwork(t, backups, append([]string{named}, primaries...))
				settings := network.use(DefaultDohSettings())
				recordType := map[int]string{4: "A", 6: "AAAA"}[ipVersion]
				start := time.Now()
				if count := len(DohQuery(t.Context(), ipVersion, recordType, settings, "own.example")); count != 1 {
					t.Errorf("%d answers, want the backups' one", count)
				}
				if elapsed := time.Since(start); settings.RequestTimeout <= elapsed {
					t.Errorf("servers that failed at once took %s", elapsed)
				}
				asked := 0
				for _, host := range network.take() {
					if host == "192.0.2.53" {
						asked++
					}
				}
				if asked != 1 {
					t.Errorf("the named server was asked %d times", asked)
				}
			})
		})
	}
}
