package connect

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func newDohFamilyTestClient(settings *DohSettings) *ExtenderNetworkClient {
	clientStrategy := &ClientStrategy{settings: &ClientStrategySettings{}}
	clientStrategy.settings.ConnectSettings.Resolver = &net.Resolver{
		PreferGo: true,
		Dial: func(context.Context, string, string) (net.Conn, error) {
			return nil, net.ErrClosed
		},
	}
	networkClientSettings := DefaultExtenderNetworkClientSettings()
	networkClientSettings.DohSettings = settings
	networkClientSettings.IpVersionSupported = func(int) bool { return true }
	return &ExtenderNetworkClient{
		settings:       networkClientSettings,
		clientStrategy: clientStrategy,
	}
}

func resolveDohFamilyTest(t *testing.T, client *ExtenderNetworkClient) []netip.Addr {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	ips, _ := client.resolveDnsProgress(ctx, "own.example", nil)
	return ips
}

func checkDohFamilyTestBackups(t *testing.T, network *dohTierTestNetwork) {
	t.Helper()
	_, backups := shippedDohTiers(0)
	asked := network.take()
	for _, host := range dohTierTestHosts(t, backups) {
		if slices.Contains(asked, host) {
			t.Errorf("backup %s was asked while the other family's defaults work", host)
		}
	}
}

// While the default servers of one ip family work, a bootstrap name does not
// reach the backups: the working family answers both record types.
func TestBootstrapDohAsksTheOtherFamilyBeforeTheBackups(t *testing.T) {
	for _, test := range []struct {
		name    string
		working int
		dead    int
		silent  bool
	}{
		{"ipv6 silent", 4, 6, true},
		{"ipv6 refused", 4, 6, false},
		{"ipv4 silent", 6, 4, true},
		{"ipv4 refused", 6, 4, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				working, _ := shippedDohTiers(test.working)
				refused, _ := shippedDohTiers(test.dead)
				if test.silent {
					refused = nil
				}
				network := newDohTierTestNetwork(t, working, refused)
				client := newDohFamilyTestClient(network.use(DefaultDohSettings()))
				for range 2 {
					ips := resolveDohFamilyTest(t, client)
					for _, want := range []string{"192.0.2.55", "2001:db8::55"} {
						if !slices.Contains(ips, netip.MustParseAddr(want)) {
							t.Errorf("%s is missing from %v", want, ips)
						}
					}
					checkDohFamilyTestBackups(t, network)
				}
				time.Sleep(time.Minute)
			})
		})
	}
}

// Silent default servers of one family do not take time from the slow but
// working ones of the other.
func TestBootstrapDohDeadFamilyDoesNotHurryTheOther(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		working, _ := shippedDohTiers(4)
		network := newDohTierTestNetwork(t, working, nil)
		network.handler = func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(12 * time.Second)
			answerDohTierTest(w, r)
		}
		client := newDohFamilyTestClient(network.use(DefaultDohSettings()))
		for range 2 {
			ips := resolveDohFamilyTest(t, client)
			if !slices.Contains(ips, netip.MustParseAddr("192.0.2.55")) {
				t.Errorf("the slow servers' address is missing from %v", ips)
			}
			checkDohFamilyTestBackups(t, network)
		}
		time.Sleep(time.Minute)
	})
}

// Refused default servers of one family do not hold its backups behind the
// other family's silent defaults, in either direction.
func TestBootstrapDohRefusedFamilyAsksItsBackupsWhileTheOtherIsSilent(t *testing.T) {
	for _, test := range []struct {
		name     string
		refused  int
		wantAddr string
	}{
		{"ipv6 silent", 4, "192.0.2.55"},
		{"ipv4 silent", 6, "2001:db8::55"},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				refusedPrimaries, backups := shippedDohTiers(test.refused)
				// the refusing family's backups answer; the other family's
				// default servers are silent
				network := newDohTierTestNetwork(t, backups, refusedPrimaries)
				client := newDohFamilyTestClient(network.use(DefaultDohSettings()))
				for range 2 {
					ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
					start := time.Now()
					var answeredAt time.Duration
					ips, err := client.resolveDnsProgress(ctx, "own.example", func([]netip.Addr) {
						if answeredAt == 0 {
							answeredAt = time.Since(start)
						}
					})
					cancel()
					if err != nil {
						t.Fatalf("lookup returned %v", err)
					}
					if !slices.Contains(ips, netip.MustParseAddr(test.wantAddr)) {
						t.Errorf("%s is missing from %v", test.wantAddr, ips)
					}
					if answeredAt == 0 || 8*time.Second <= answeredAt {
						t.Errorf("the backup answer arrived at %s, want before 8s", answeredAt)
					}
				}
				time.Sleep(time.Minute)
			})
		})
	}
}

// With the default servers of both families silent, the first bootstrap still
// reaches the backups.
func TestBootstrapDohReachesTheBackupsWhenBothFamiliesAreSilent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, backups := shippedDohTiers(0)
		network := newDohTierTestNetwork(t, backups, nil)
		client := newDohFamilyTestClient(network.use(DefaultDohSettings()))
		ips := resolveDohFamilyTest(t, client)
		for _, want := range []string{"192.0.2.55", "2001:db8::55"} {
			if !slices.Contains(ips, netip.MustParseAddr(want)) {
				t.Errorf("%s is missing from %v", want, ips)
			}
		}
		time.Sleep(time.Minute)
	})
}
