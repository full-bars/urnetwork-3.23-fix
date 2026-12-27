package connect

import (
	"context"
	"net/netip"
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
	if count := len(strategy.dialerWeights()); count < len(dialers) {
		t.Fatalf("a fresh dialer was dropped, %d left", count)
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
