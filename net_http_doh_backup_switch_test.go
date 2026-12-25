package connect

import (
	"context"
	"net"
	"slices"
	"testing"
	"testing/synctest"

	"golang.org/x/net/dns/dnsmessage"
)

// Turning the backups off stops a lookup that is already asking the default
// servers from going on to the backups.
func TestDohBackupOffStopsARunningLookup(t *testing.T) {
	lookups := map[string]func(ctx context.Context, settings *DohSettings) bool{
		"query": func(ctx context.Context, settings *DohSettings) bool {
			cache := NewDohCache(settings)
			defer cache.Close()
			return 0 < len(cache.Query(ctx, "A", "own.example"))
		},
		"forward": func(ctx context.Context, settings *DohSettings) bool {
			cache := NewDohCache(settings)
			defer cache.Close()
			_, ok := cache.Forward(ctx, dnsmessage.TypeA, "own.example")
			return ok
		},
		"one-shot": func(ctx context.Context, settings *DohSettings) bool {
			return 0 < len(DohQuery(ctx, 4, "A", settings, "own.example"))
		},
	}
	for name, lookup := range lookups {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				defer SetDohBackupEnabled(SetDohBackupEnabled(true))
				primaries, backups := shippedDohTiers(4)
				network := newDohTierTestNetwork(t, backups, primaries)
				settings := network.use(DefaultDohSettings())
				settings.IpVersion = 4
				settings.DialContextSettings = &DialContextSettings{
					DialContext: func(ctx context.Context, netType string, address string) (net.Conn, error) {
						SetDohBackupEnabled(false)
						return network.dialContext(ctx, netType, address)
					},
				}
				if lookup(t.Context(), settings) {
					t.Error("a backup answered after the backups were turned off")
				}
				asked := network.take()
				if len(asked) == 0 {
					t.Error("no default server was asked")
				}
				for _, host := range dohTierTestHosts(t, backups) {
					if slices.Contains(asked, host) {
						t.Errorf("backup %s was asked after the backups were turned off", host)
					}
				}
			})
		})
	}
}
