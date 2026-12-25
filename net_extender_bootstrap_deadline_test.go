package connect

import (
	"context"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// On a network that drops all DoH, the default bootstrap resolution still asks
// the backups and then leaves the system resolver time to answer.
func TestBootstrapDohLeavesTimeForTheSystemResolver(t *testing.T) {
	var stateLock sync.Mutex
	var start time.Time
	var dohDialed []string
	fallbackAsked := false
	var fallbackAfter time.Duration
	resolver := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network string, address string) (net.Conn, error) {
			stateLock.Lock()
			defer stateLock.Unlock()
			if !fallbackAsked && ctx.Err() == nil {
				fallbackAsked = true
				fallbackAfter = time.Since(start)
			}
			return nil, net.ErrClosed
		},
	}
	// the resolver package makes its shared channels at its first lookup, which
	// must not happen inside a bubble
	resolver.LookupTXT(t.Context(), "warm.example")
	resolver.LookupNetIP(t.Context(), "ip", "warm.example")

	settings := DefaultDohSettings()
	settings.Log = NewNoopLogger()
	settings.DialContextSettings = &DialContextSettings{
		DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			func() {
				stateLock.Lock()
				defer stateLock.Unlock()
				dohDialed = append(dohDialed, address)
			}()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Minute):
				return nil, net.ErrClosed
			}
		},
	}
	clientStrategy := &ClientStrategy{settings: &ClientStrategySettings{}}
	clientStrategy.settings.ConnectSettings.Resolver = resolver
	networkClientSettings := DefaultExtenderNetworkClientSettings()
	networkClientSettings.DohSettings = settings
	networkClientSettings.IpVersionSupported = func(ipVersion int) bool {
		return ipVersion == 4
	}
	networkClient := &ExtenderNetworkClient{
		settings:       networkClientSettings,
		clientStrategy: clientStrategy,
	}

	for name, resolve := range map[string]func(ctx context.Context){
		"TXT": func(ctx context.Context) {
			networkClient.resolveDnsTxt(ctx, "own.example")
		},
		"addresses": func(ctx context.Context) {
			networkClient.resolveDnsProgress(ctx, "own.example", func([]netip.Addr) {})
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				func() {
					stateLock.Lock()
					defer stateLock.Unlock()
					start = time.Now()
					dohDialed = nil
					fallbackAsked = false
				}()
				ctx, cancel := context.WithTimeout(t.Context(), networkClientSettings.HelloTimeout)
				defer cancel()
				resolve(ctx)
				func() {
					stateLock.Lock()
					defer stateLock.Unlock()
					if !fallbackAsked {
						t.Error("the system resolver had no time left")
					} else if networkClientSettings.HelloTimeout-fallbackAfter < 5*time.Second {
						t.Errorf("the system resolver was left %s", networkClientSettings.HelloTimeout-fallbackAfter)
					}
					if !slices.Contains(dohDialed, "223.5.5.5:443") {
						t.Errorf("the backups were not asked: %v", dohDialed)
					}
				}()
				// dials that outlive their request end inside the bubble
				time.Sleep(2 * time.Minute)
			})
		})
	}
}

// The TXT and address steps of one bootstrap share one budget. What the TXT step
// learns about silent default servers lets the address step still ask the
// backups.
func TestBootstrapDohAsksTheBackupsForAddressesAfterATxtStep(t *testing.T) {
	var stateLock sync.Mutex
	var dohDialed []string
	fallbackAsked := false
	resolver := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network string, address string) (net.Conn, error) {
			stateLock.Lock()
			defer stateLock.Unlock()
			if ctx.Err() == nil {
				fallbackAsked = true
			}
			return nil, net.ErrClosed
		},
	}
	// the resolver package makes its shared channels at its first lookup, which
	// must not happen inside a bubble
	resolver.LookupTXT(t.Context(), "warm.example")
	resolver.LookupNetIP(t.Context(), "ip", "warm.example")

	settings := DefaultDohSettings()
	settings.Log = NewNoopLogger()
	// the default servers are silent, the backups are reachable and fail at once
	silent := map[string]bool{}
	for _, server := range settings.DnsResolverSettings.RemoteDohServersIpv4 {
		serverUrl, err := url.Parse(server.Url)
		if err != nil {
			t.Fatal(err)
		}
		silent[net.JoinHostPort(serverUrl.Hostname(), "443")] = true
	}
	settings.DialContextSettings = &DialContextSettings{
		DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			func() {
				stateLock.Lock()
				defer stateLock.Unlock()
				dohDialed = append(dohDialed, address)
			}()
			if !silent[address] {
				return nil, net.ErrClosed
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Minute):
				return nil, net.ErrClosed
			}
		},
	}
	clientStrategy := &ClientStrategy{settings: &ClientStrategySettings{}}
	clientStrategy.settings.ConnectSettings.Resolver = resolver
	networkClientSettings := DefaultExtenderNetworkClientSettings()
	networkClientSettings.DohSettings = settings
	networkClientSettings.IpVersionSupported = func(ipVersion int) bool {
		return ipVersion == 4
	}
	networkClient := &ExtenderNetworkClient{
		settings:       networkClientSettings,
		clientStrategy: clientStrategy,
	}

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), networkClientSettings.HelloTimeout)
		defer cancel()
		networkClient.resolveDnsTxt(ctx, "own.example")
		var txtDialCount int
		func() {
			stateLock.Lock()
			defer stateLock.Unlock()
			txtDialCount = len(dohDialed)
			fallbackAsked = false
		}()
		networkClient.resolveDnsProgress(ctx, "own.example", func([]netip.Addr) {})
		func() {
			stateLock.Lock()
			defer stateLock.Unlock()
			if !slices.Contains(dohDialed[txtDialCount:], "223.5.5.5:443") {
				t.Errorf("the backups were not asked for addresses: %v", dohDialed[txtDialCount:])
			}
			if !fallbackAsked {
				t.Error("the system resolver had no time left for addresses")
			}
		}()
		// dials that outlive their request end inside the bubble
		time.Sleep(2 * time.Minute)
	})
}
