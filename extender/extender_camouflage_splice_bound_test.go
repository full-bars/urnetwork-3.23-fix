package extender

import (
	"context"
	"fmt"
	"net"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect"
)

// On a network that drops all DoH, a splice reaches the host resolver inside the
// bound of one forward dial, on the first lookup and on later ones. The later
// ones also ask the carried backups.
func TestCamouflageSpliceDialIsBoundedWhenDohIsSilent(t *testing.T) {
	for _, ipVersion := range []int{4, 0} {
		t.Run(fmt.Sprintf("ip version %d", ipVersion), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var stateLock sync.Mutex
				var asked []string
				shipped := carriedDohSettings
				defer func() { carriedDohSettings = shipped }()
				carriedDohSettings = func() *connect.DohSettings {
					settings := shipped()
					settings.IpVersion = ipVersion
					settings.DnsResolverSettings.EnableLocalDns = false
					settings.DialContextSettings = &connect.DialContextSettings{
						DialContext: func(ctx context.Context, _ string, address string) (net.Conn, error) {
							func() {
								stateLock.Lock()
								defer stateLock.Unlock()
								host, _, _ := net.SplitHostPort(address)
								asked = append(asked, host)
							}()
							<-ctx.Done()
							return nil, ctx.Err()
						},
					}
					return settings
				}
				settings := DefaultExtenderSettings()
				settings.DialContext = func(ctx context.Context, _ string, address string) (net.Conn, error) {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					if address != "borrowed.example:443" {
						t.Errorf("dialed %s", address)
					}
					conn, peer := net.Pipe()
					peer.Close()
					return conn, nil
				}
				camouflage, err := newExtenderCamouflage(&ExtenderServer{settings: settings}, settings)
				if err != nil {
					t.Fatal(err)
				}
				defer camouflage.close()
				for range 2 {
					start := time.Now()
					conn, err := camouflage.spliceDial(t.Context(), "tcp4", "borrowed.example")
					if err != nil {
						t.Fatalf("the host resolver was not reached: %v", err)
					}
					conn.Close()
					if elapsed := time.Since(start); 5*time.Second < elapsed {
						t.Errorf("the splice dial took %s", elapsed)
					}
				}
				stateLock.Lock()
				defer stateLock.Unlock()
				for _, backup := range carriedBackupDohHosts4 {
					if !slices.Contains(asked, backup) {
						t.Errorf("carried backup %s was not asked", backup)
					}
				}
			})
		})
	}
}
