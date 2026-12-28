package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/urnetwork/connect"
)

// The TLS only count survives a restart and a traffic reset, and a record
// written without it does not roll it back.
func TestLifetimeTLSOnlyPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lifetime.json")
	first := loadLifetimeMetrics(path)
	first.AddTLSOnly(3)
	if err := first.writeMergedLocked(lifetimeResetNone); err != nil {
		t.Fatal(err)
	}
	second := loadLifetimeMetrics(path)
	if got := second.TLSOnlyTotal(); got != 3 {
		t.Fatal("after a restart", got)
	}
	second.AddTLSOnly(2)
	if err := second.writeMergedLocked(lifetimeResetTraffic); err != nil {
		t.Fatal(err)
	}
	if got := loadLifetimeMetrics(path).TLSOnlyTotal(); got != 5 {
		t.Fatal("after a traffic reset", got)
	}
	// a second writer with an older view adds only its own delta
	first.AddTLSOnly(1)
	if err := first.writeMergedLocked(lifetimeResetNone); err != nil {
		t.Fatal(err)
	}
	if got := loadLifetimeMetrics(path).TLSOnlyTotal(); got != 6 {
		t.Fatal("after an overlapping writer", got)
	}
}

func TestTLSOnlyInMetricsAndRetirement(t *testing.T) {
	var b strings.Builder
	writePQESessionMetrics(&b, connect.PQECounts{TLSOnlyLifetime: 7})
	if !strings.Contains(b.String(), "\nurnet_peers_tls_only_total 7\n") {
		t.Fatal(b.String())
	}
	before := pqeTotalCounts().TLSOnlyLifetime
	encryptionManagers.mu.Lock()
	retirePQE(connect.PQECounts{TLSOnlyLifetime: 4})
	encryptionManagers.mu.Unlock()
	if got := pqeTotalCounts().TLSOnlyLifetime; got != before+4 {
		t.Fatal("retired count lost", got)
	}
}
