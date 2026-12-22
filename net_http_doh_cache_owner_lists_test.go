package connect

import (
	"context"
	"net"
	"runtime"
	"slices"
	"testing"
	"weak"
)

func TestDohCacheClosedLetsGoOfItsOwner(t *testing.T) {
	type ownerMarker struct {
		id  int
		pad [24]byte // keep >16 bytes so Go's tiny allocator does not share this block
	}

	var clientRef any
	var settingsWeak weak.Pointer[DohSettings]
	var heldDial *dohHeldDial
	var ownerWeak weak.Pointer[ownerMarker]

	func() {
		settings := DefaultDohSettings()
		settingsWeak = weak.Make(settings)
		cache := NewDohCache(settings)
		// Keep a reference to httpClient (simulating net/http's health check timer
		// holding the transport and its DialTLSContext after Close).
		clientRef = cache.httpClient
		cache.Close()

		owner := &ownerMarker{id: 42}
		ownerWeak = weak.Make(owner)
		var dial DialContextFunction
		heldDial, dial = newDohHeldDial(func(ctx context.Context, network string, address string) (net.Conn, error) {
			_ = owner.id
			return nil, context.Canceled
		})
		_ = dial
		heldDial.release()
	}()

	for range 5 {
		runtime.GC()
	}
	runtime.KeepAlive(clientRef)
	runtime.KeepAlive(heldDial)

	if settingsWeak.Value() != nil {
		t.Fatal("closed DoH cache retained its DohSettings through httpClient")
	}
	if ownerWeak.Value() != nil {
		t.Fatal("released dohHeldDial retained its DialContext owner")
	}
}

func TestDohServerListsMatchSettings(t *testing.T) {
	settings := DefaultDohSettings()
	for _, ipVersion := range []int{0, 4, 6} {
		settings.IpVersion = ipVersion
		lists := newDohServerLists(settings)
		if !slices.Equal(lists.remoteDoh, remoteDohServers(settings, ipVersion)) {
			t.Fatalf("ipVersion=%d remoteDoh mismatch", ipVersion)
		}
		if !slices.Equal(lists.localDoh, localDohServers(settings, ipVersion)) {
			t.Fatalf("ipVersion=%d localDoh mismatch", ipVersion)
		}
		for _, network := range []string{"", "udp", "tcp", "udp4", "udp6", "tcp4", "tcp6"} {
			if got, want := lists.dnsResolverAddrs(settings, true, network), dnsResolverAddrs(settings, true, network); !slices.Equal(got, want) {
				t.Fatalf("ipVersion=%d network=%q remote plain mismatch: got %v, want %v", ipVersion, network, got, want)
			}
			if got, want := lists.dnsResolverAddrs(settings, false, network), dnsResolverAddrs(settings, false, network); !slices.Equal(got, want) {
				t.Fatalf("ipVersion=%d network=%q local plain mismatch: got %v, want %v", ipVersion, network, got, want)
			}
			if got, want := lists.bootstrapPlainDnsServers(settings, network), bootstrapPlainDnsServers(settings, network); !slices.Equal(got, want) {
				t.Fatalf("ipVersion=%d network=%q bootstrap plain mismatch: got %v, want %v", ipVersion, network, got, want)
			}
		}
	}
}
