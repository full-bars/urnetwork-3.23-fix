package connect

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

type testWarnLogger struct {
	noopLogger
	mu       sync.Mutex
	warnings []string
}

func (self *testWarnLogger) Warningf(format string, args ...any) {
	self.mu.Lock()
	defer self.mu.Unlock()
	self.warnings = append(self.warnings, fmt.Sprintf(format, args...))
}

func TestDohPlainDnsFallbackWarnsAndCounts(t *testing.T) {
	resetDohPlainFallback()
	defer resetDohPlainFallback()
	primary := newTestDohServer(t, testDohUnavailable)
	log := &testWarnLogger{}
	settings := testBackupSettings(primary, primary)
	settings.Log = log
	settings.DnsResolverSettings.BackupDohServersIpv4 = nil
	settings.BootstrapPlainDnsDomains = []string{"example.test"}
	cache := NewDohCache(settings)
	defer cache.Close()
	cache.bootstrapLookupIP = func(context.Context, string, string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("192.0.2.2")}, nil
	}

	before := GetDohPlainDnsFallbackTotal()
	for i := range 2 {
		testBackupQuery(t, cache, fmt.Sprintf("a%d.example.test", i), 10*time.Second)
	}
	if len(log.warnings) != 0 {
		t.Fatalf("warned before DoH kept failing: %v", log.warnings)
	}
	for i := range 4 {
		testBackupQuery(t, cache, fmt.Sprintf("b%d.example.test", i), 10*time.Second)
	}
	if got := GetDohPlainDnsFallbackTotal() - before; got != 6 {
		t.Errorf("counted %d, want 6", got)
	}
	if len(log.warnings) != 1 || !strings.Contains(log.warnings[0], "plain DNS") {
		t.Fatalf("warnings: %v, want one rate limited line", log.warnings)
	}

	// an answer over DoH ends the streak
	primary.mode.Store(testDohAnswer)
	testBackupQuery(t, cache, "c.example.test", 10*time.Second)
	if streak := dohPlainFallbackStreak.Load(); streak != 0 {
		t.Errorf("streak %d after a DoH answer", streak)
	}
}

func resetDohPlainFallback() {
	dohPlainFallbackStreak.Store(0)
	dohPlainFallbackWarn = newLogThrottle(10 * time.Minute)
}
