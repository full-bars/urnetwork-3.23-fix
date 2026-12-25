package connect

import (
	"net/http"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"
)

// An answer of a backup server is asked again after a minute, whatever its ttl
// says, and is not served stale after that. An answer of a default server keeps
// its ttl.
func TestDohBackupAnswerIsHeldBriefly(t *testing.T) {
	for _, test := range []struct {
		name       string
		fromBackup bool
		nxdomain   bool
	}{
		{"default server", false, false},
		{"backup address", true, false},
		{"backup nxdomain", true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				primaries, backups := shippedDohTiers(4)
				served, refused := primaries, []string{}
				if test.fromBackup {
					served, refused = backups, primaries
				}
				network := newDohTierTestNetwork(t, served, refused)
				unavailable := false
				network.handler = func(w http.ResponseWriter, r *http.Request) {
					if unavailable {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					writeDohWire(w, r, []netip.Addr{netip.MustParseAddr("192.0.2.55")}, 7*24*60*60, test.nxdomain)
				}
				settings := network.use(DefaultDohSettings())
				settings.IpVersion = 4
				cache := NewDohCache(settings)
				defer cache.Close()

				wantCount := 1
				if test.nxdomain {
					wantCount = 0
				}
				if count := len(cache.Query(t.Context(), "A", "own.example")); count != wantCount {
					t.Fatalf("%d addresses, want %d", count, wantCount)
				}
				synctest.Wait()

				time.Sleep(61 * time.Second)
				unavailable = true
				asked := network.queryCount.Load()
				count := len(cache.Query(t.Context(), "A", "own.example"))
				askedAgain := asked < network.queryCount.Load()
				if askedAgain != test.fromBackup {
					t.Errorf("asked again after a minute: %t, want %t", askedAgain, test.fromBackup)
				}
				if test.fromBackup && count != 0 {
					t.Error("a backup's answer was served stale")
				}
				if !test.fromBackup && count != 1 {
					t.Error("a default server's answer was dropped before its ttl")
				}
			})
		})
	}
}
