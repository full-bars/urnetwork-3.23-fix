package main

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/urnetwork/connect/extender"
)

func bytesReading(inV4, inV6, outV4, outV6 uint64) map[string]extender.ExtenderCarrierByteStats {
	return map[string]extender.ExtenderCarrierByteStats{
		"tcp-443": {
			Carrier:        "tcp-443",
			IngressBytes:   inV4 + inV6,
			EgressBytes:    outV4 + outV6,
			IngressBytesV4: inV4, IngressBytesV6: inV6,
			EgressBytesV4: outV4, EgressBytesV6: outV6,
		},
	}
}

func TestExtenderBytesTallyAddsOnlyWhatIsNew(t *testing.T) {
	tally := newExtenderBytesTally("")
	tally.now = func() time.Time { return time.Unix(1000, 0) }

	// the first reading is the baseline and counts in full
	tally.Observe(bytesReading(100, 40, 300, 60))
	tally.Observe(bytesReading(150, 40, 350, 90))
	tally.Observe(bytesReading(150, 40, 350, 90)) // no change

	since, got := tally.Lifetime()
	if since.Unix() != 1000 {
		t.Fatalf("since = %v, want unix 1000", since)
	}
	want := extenderBytesLifetime{
		IngressBytes: 190, EgressBytes: 440,
		IngressBytesV4: 150, IngressBytesV6: 40,
		EgressBytesV4: 350, EgressBytesV6: 90,
	}
	if got["tcp-443"] != want {
		t.Fatalf("lifetime = %+v, want %+v", got["tcp-443"], want)
	}
}

// Counters that go down mean the process restarted, so the new reading is a new
// baseline and counts in full instead of being lost or underflowing.
func TestExtenderBytesTallyCountsAfterCountersRestart(t *testing.T) {
	tally := newExtenderBytesTally("")
	tally.Observe(bytesReading(1000, 0, 2000, 0))
	tally.Observe(bytesReading(10, 5, 20, 5)) // lower than the last reading
	tally.Observe(bytesReading(30, 5, 50, 5))

	_, got := tally.Lifetime()
	if got["tcp-443"].IngressBytesV4 != 1000+10+20 || got["tcp-443"].IngressBytesV6 != 5 {
		t.Fatalf("ingress after a restart = %+v", got["tcp-443"])
	}
	if got["tcp-443"].EgressBytesV4 != 2000+20+30 || got["tcp-443"].EgressBytesV6 != 5 {
		t.Fatalf("egress after a restart = %+v", got["tcp-443"])
	}
}

// A replaced role starts from zero. Rebase makes the next reading a baseline even
// when it is higher than the last one from the old role.
func TestExtenderBytesTallyRebase(t *testing.T) {
	tally := newExtenderBytesTally("")
	tally.Observe(bytesReading(100, 0, 0, 0))
	tally.Rebase()
	tally.Observe(bytesReading(250, 0, 0, 0))

	_, got := tally.Lifetime()
	if got["tcp-443"].IngressBytesV4 != 350 {
		t.Fatalf("ingress = %d, want 350 (100 from the old role, 250 from the new)", got["tcp-443"].IngressBytesV4)
	}
}

func TestExtenderBytesTallyKeepsFamiliesApart(t *testing.T) {
	tally := newExtenderBytesTally("")
	tally.Observe(bytesReading(0, 900, 0, 800))
	_, got := tally.Lifetime()
	c := got["tcp-443"]
	if c.IngressBytesV4 != 0 || c.EgressBytesV4 != 0 || c.IngressBytesV6 != 900 || c.EgressBytesV6 != 800 {
		t.Fatalf("family split = %+v", c)
	}
}

func TestExtenderBytesTallySurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), extenderBytesTallyFileName)
	first := newExtenderBytesTally(path)
	first.now = func() time.Time { return time.Unix(5000, 0) }
	first.Observe(bytesReading(100, 20, 300, 40))
	if err := first.Save(); err != nil {
		t.Fatal(err)
	}

	// a new provider process: the totals load, then new readings add to them
	second := newExtenderBytesTally(path)
	second.now = func() time.Time { return time.Unix(9000, 0) }
	if err := second.Load(); err != nil {
		t.Fatal(err)
	}
	second.Observe(bytesReading(7, 0, 9, 0))

	since, got := second.Lifetime()
	if since.Unix() != 5000 {
		t.Fatalf("since = %v, want the first start, unix 5000", since)
	}
	c := got["tcp-443"]
	if c.IngressBytesV4 != 107 || c.IngressBytesV6 != 20 || c.EgressBytesV4 != 309 || c.EgressBytesV6 != 40 {
		t.Fatalf("lifetime after a restart = %+v", c)
	}
}

func TestExtenderBytesTallyMissingFileIsEmpty(t *testing.T) {
	tally := newExtenderBytesTally(filepath.Join(t.TempDir(), "absent.json"))
	if err := tally.Load(); err != nil {
		t.Fatalf("a missing file must load as empty: %v", err)
	}
	since, got := tally.Lifetime()
	if !since.IsZero() || len(got) != 0 {
		t.Fatalf("empty tally = %v %v", since, got)
	}
}

// Bytes counted while a save is writing stay marked as unsaved, so the next
// save writes them and a restart does not lose them.
func TestExtenderBytesTallyKeepsBytesCountedDuringASave(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tally.json")
	tally := newExtenderBytesTally(path)
	tally.Observe(bytesReading(100, 0, 100, 0))
	tally.afterSnapshot = func() {
		tally.afterSnapshot = nil
		tally.Observe(bytesReading(300, 0, 300, 0)) // 200 more in and out
	}
	if err := tally.Save(); err != nil {
		t.Fatal(err)
	}
	tally.mu.Lock()
	dirty := tally.dirty
	tally.mu.Unlock()
	if !dirty {
		t.Fatal("the save cleared the dirty flag over bytes it had not written")
	}
	if err := tally.Save(); err != nil {
		t.Fatal(err)
	}
	loaded := newExtenderBytesTally(path)
	if err := loaded.Load(); err != nil {
		t.Fatal(err)
	}
	_, got := loaded.Lifetime()
	if c := got["tcp-443"]; c.IngressBytes != 300 || c.EgressBytes != 300 {
		t.Fatalf("saved totals = %+v, want 300 in and 300 out", c)
	}
}

func TestExtenderBytesTallyIndependentReset(t *testing.T) {
	tally := newExtenderBytesTally("")
	tally.Observe(map[string]extender.ExtenderCarrierByteStats{"x": {IngressBytes: 100, EgressBytes: 200, IngressBytesV4: 30, IngressBytesV6: 40, EgressBytesV4: 50, EgressBytesV6: 60}})
	tally.Observe(map[string]extender.ExtenderCarrierByteStats{"x": {IngressBytes: 5, EgressBytes: 220, IngressBytesV4: 33, IngressBytesV6: 44, EgressBytesV4: 55, EgressBytesV6: 66}})
	_, got := tally.Lifetime()
	want := (extenderBytesLifetime{IngressBytes: 105, EgressBytes: 220, IngressBytesV4: 33, IngressBytesV6: 44, EgressBytesV4: 55, EgressBytesV6: 66})
	if got["x"] != want {
		t.Fatalf("got %+v, want %+v", got["x"], want)
	}
}
