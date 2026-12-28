package connect

import (
	"context"
	"net/netip"
	"sync"
	"testing"
	"time"
)

func newTestFallbackDirectory(t *testing.T) *ExtenderDirectory {
	t.Helper()
	directory := NewExtenderDirectory(t.Context(), DefaultExtenderDirectorySettings())
	t.Cleanup(directory.Close)
	// manual is the one unsigned address the directory offers
	directory.AddManual(netip.MustParseAddr("192.0.2.10"))
	return directory
}

func testFallbackSettings(directory *ExtenderDirectory) *ClientStrategySettings {
	settings := DefaultClientStrategySettings()
	settings.DisableIpv6 = true
	settings.SetExtenderDirectoryFallback(directory)
	return settings
}

// A proxied strategy and the direct-only strategies get no directory dialers.
func TestExtenderDirectoryFallbackKeepsProxyAndDirectPaths(t *testing.T) {
	directory := newTestFallbackDirectory(t)

	proxied := DefaultClientStrategySettings()
	proxied.ProxySettings = &ProxySettings{Address: "127.0.0.1:1", Network: "tcp"}
	proxied.SetExtenderDirectoryFallback(directory)
	if proxied.ExtenderDirectory != nil || proxied.ExtenderDirectoryFallback ||
		proxied.RequestTimeout != DefaultClientStrategySettings().RequestTimeout {
		t.Fatal("proxied settings changed")
	}

	nilDirectory := DefaultClientStrategySettings()
	nilDirectory.SetExtenderDirectoryFallback(nil)
	if nilDirectory.ExtenderDirectoryFallback || nilDirectory.RequestTimeout != DefaultClientStrategySettings().RequestTimeout {
		t.Fatal("settings changed with no directory")
	}

	direct := NewDirectClientStrategy(t.Context(), testFallbackSettings(directory), 0)
	defer direct.Close()
	if dialers, _ := direct.expandExtenderDialers(); len(dialers) != 0 {
		t.Fatalf("a direct strategy drew %d extender dialers", len(dialers))
	}
}

// Directory dialers are added once per address and carrier, and dropped after
// ExtenderDropTimeout even when they work, so direct is tried again.
func TestExtenderDirectoryDialersExpandAndExpire(t *testing.T) {
	directory := newTestFallbackDirectory(t)
	strategy := NewClientStrategy(context.Background(), testFallbackSettings(directory))
	defer strategy.Close()

	dialers, _ := strategy.expandExtenderDialers()
	if len(dialers) == 0 {
		t.Fatal("no extender dialers")
	}
	for _, dialer := range dialers {
		if !dialer.IsExtender() || !dialer.fromDirectory {
			t.Fatal("not a directory extender dialer")
		}
	}
	if again, _ := strategy.expandExtenderDialers(); len(again) != 0 {
		t.Fatalf("expanded %d dialers again", len(again))
	}

	// a working dialer survives a collapse before its time
	dialers[0].Update(context.Background(), nil, time.Millisecond)
	strategy.collapseExtenderDialers()
	kept := strategy.dialerWeights()
	for _, dialer := range dialers {
		if _, ok := kept[dialer]; !ok {
			t.Fatal("a fresh dialer was dropped")
		}
	}
	strategy.collapseDirectoryExtenderDialers(time.Now().Add(strategy.settings.ExtenderDropTimeout))
	for dialer := range strategy.dialerWeights() {
		if dialer.IsExtender() {
			t.Fatal("an expired extender dialer was kept")
		}
	}
}

// A manual extender replaces the directory.
func TestExtenderDirectoryFallbackYieldsToManualExtenders(t *testing.T) {
	strategy := NewClientStrategy(context.Background(), testFallbackSettings(newTestFallbackDirectory(t)))
	defer strategy.Close()
	strategy.SetCustomExtenders(map[netip.Addr]string{netip.MustParseAddr("192.0.2.20"): "secret"})
	if strategy.usesExtenderDirectory() {
		t.Fatal("the directory is used beside a manual extender")
	}
}

// A carrier cut by the count of one expansion is added by the next, and the
// total stays under the cap when expansions overlap.
func TestExtenderDirectoryExpansionFillsCarriersUnderTheCap(t *testing.T) {
	settings := testFallbackSettings(newTestFallbackDirectory(t))
	settings.ExpandExtenderProfileCount = 1
	settings.MaxExtenderCount = 2
	strategy := NewClientStrategy(t.Context(), settings)
	defer strategy.Close()

	first, _ := strategy.expandExtenderDialers()
	second, _ := strategy.expandExtenderDialers()
	if len(first) != 1 || len(second) != 1 {
		t.Fatalf("expanded %d then %d", len(first), len(second))
	}
	if first[0].extenderConfig.Profile.ConnectMode == second[0].extenderConfig.Profile.ConnectMode {
		t.Fatal("the same carrier twice")
	}

	concurrent := NewClientStrategy(t.Context(), settings)
	defer concurrent.Close()
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			concurrent.expandExtenderDialers()
		}()
	}
	wg.Wait()
	count := 0
	for dialer := range concurrent.dialerWeights() {
		if dialer.IsExtender() {
			count += 1
		}
	}
	if count > settings.MaxExtenderCount {
		t.Fatalf("%d extender dialers, cap %d", count, settings.MaxExtenderCount)
	}
}
