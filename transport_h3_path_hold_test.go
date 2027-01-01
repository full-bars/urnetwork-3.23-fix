// The hold of a QUIC carrier mode on a network that ends its connections right
// after their handshake (transport_h3_path_hold.go): the hold's own counting.
// The transport tests that drive it over the in-memory network arrive with the
// transport wiring.
package connect

import (
	"testing"
	"time"
)

func testingH3PathHoldEnd(lifetime time.Duration, silent bool) h3ConnectionEnd {
	return h3ConnectionEnd{
		lifetime:    lifetime,
		idleTimeout: 20 * time.Second,
		silent:      silent,
	}
}

// A hold, and an h1 connection that has carried for an hour beside it.
func testingH3PathHoldWithCarrier(now time.Time) (*h3PathHold, *H3PathHoldSettings, uint64) {
	settings := DefaultH3PathHoldSettings()
	pathHold := newH3PathHold(*settings)
	generation := pathHold.generation()
	pathHold.noteCarrierUp(h3PathHoldKey{mode: TransportModeH1}, generation, now.Add(-time.Hour))
	return pathHold, settings, generation
}

// EarlyDeathCount early deaths in a row hold the mode for HoldTimeout; after a
// hold, one early death holds it again for twice as long, up to HoldMaxTimeout.
func TestH3PathHoldHoldsAfterEarlyDeathsAndDoubles(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	pathHold, settings, generation := testingH3PathHoldWithCarrier(now)
	key := h3PathHoldKey{mode: TransportModeH3}

	for i := range settings.EarlyDeathCount - 1 {
		if hold := pathHold.noteEnd(key, generation, testingH3PathHoldEnd(25*time.Second, true), now); hold != 0 {
			t.Fatalf("early death %d held for %s", i+1, hold)
		}
		now = now.Add(30 * time.Second)
	}
	want := settings.HoldTimeout
	for range 8 {
		hold := pathHold.noteEnd(key, generation, testingH3PathHoldEnd(25*time.Second, true), now)
		if hold != want {
			t.Fatalf("hold = %s, want %s", hold, want)
		}
		if heldUntil, _ := pathHold.heldUntil(key, now.Add(hold-time.Millisecond)); !heldUntil.Equal(now.Add(hold)) {
			t.Fatalf("held until %s, want %s", heldUntil, now.Add(hold))
		}
		if heldUntil, _ := pathHold.heldUntil(key, now.Add(hold)); !heldUntil.IsZero() {
			t.Fatalf("the hold outlived its end")
		}
		// a connection made before the hold that dies in it starts no hold
		if extra := pathHold.noteEnd(key, generation, testingH3PathHoldEnd(25*time.Second, true), now.Add(hold/2)); extra != 0 {
			t.Fatalf("a death inside the hold held again for %s", extra)
		}
		now = now.Add(hold + 25*time.Second)
		want = min(2*want, settings.HoldMaxTimeout)
	}
}

// A connection that outlived the early window ends the holds, however it
// ended; ends that say nothing of the path count as neither.
func TestH3PathHoldCountsOnlySilentEarlyDeaths(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	pathHold, settings, generation := testingH3PathHoldWithCarrier(now)
	key := h3PathHoldKey{mode: TransportModeH3}
	earlyDeath := testingH3PathHoldEnd(25*time.Second, true)
	early := func() time.Duration {
		now = now.Add(30 * time.Second)
		return pathHold.noteEnd(key, generation, earlyDeath, now)
	}

	if early() != 0 {
		t.Fatalf("one early death held")
	}
	// neither: a close of the platform, a network change or hold of the
	// transport, and an end on the network before this one
	neutralEnds := []h3ConnectionEnd{
		testingH3PathHoldEnd(5*time.Second, false),
		{lifetime: 25 * time.Second, idleTimeout: 20 * time.Second, silent: true, closedLocally: true},
	}
	for _, end := range neutralEnds {
		now = now.Add(30 * time.Second)
		if hold := pathHold.noteEnd(key, generation, end, now); hold != 0 {
			t.Fatalf("end %+v held for %s", end, hold)
		}
	}
	if hold := pathHold.noteEnd(key, generation+1, earlyDeath, now); hold != 0 {
		t.Fatalf("an end on another network held for %s", hold)
	}
	if early() != settings.HoldTimeout {
		t.Fatalf("the second early death in a row did not hold")
	}

	// a healthy connection, however it ended, ends the holds at once, and
	// wakes what waits them out
	_, notify := pathHold.heldUntil(key, now)
	now = now.Add(time.Second)
	healthy := testingH3PathHoldEnd(20*time.Second+settings.EarlySilenceTimeout, true)
	if hold := pathHold.noteEnd(key, generation, healthy, now); hold != 0 {
		t.Fatalf("a healthy connection held for %s", hold)
	}
	select {
	case <-notify:
	default:
		t.Fatalf("the end of the hold woke nothing")
	}
	if heldUntil, _ := pathHold.heldUntil(key, now); !heldUntil.IsZero() {
		t.Fatalf("held after a healthy connection")
	}
	if early() != 0 {
		t.Fatalf("one early death after a healthy connection held")
	}
	if early() != settings.HoldTimeout {
		t.Fatalf("after a healthy connection the holds did not start over")
	}
	// other modes and families are their own
	for _, otherKey := range []h3PathHoldKey{{mode: TransportModeH3Dns}, {mode: TransportModeH3, ipFamily: 6}} {
		if heldUntil, _ := pathHold.heldUntil(otherKey, now); !heldUntil.IsZero() {
			t.Fatalf("%+v is held", otherKey)
		}
	}
}

// A hold holds the mode only while another mode carries on its family: a
// connection up for CarrierProvenTimeout, or one that ended with its peer
// still heard within CarrierRecentTimeout. Nothing else that is up counts.
func TestH3PathHoldHoldsOnlyWhileAnotherModeCarries(t *testing.T) {
	settings := DefaultH3PathHoldSettings()
	pathHold := newH3PathHold(*settings)
	key := h3PathHoldKey{mode: TransportModeH3}
	now := time.Unix(1_000_000, 0)
	generation := pathHold.generation()
	for range settings.EarlyDeathCount {
		now = now.Add(30 * time.Second)
		pathHold.noteEnd(key, generation, testingH3PathHoldEnd(25*time.Second, true), now)
	}
	holdEndTime := now.Add(settings.HoldTimeout)
	held := func(at time.Time) time.Time {
		heldUntil, _ := pathHold.heldUntil(key, at)
		return heldUntil
	}
	if !held(now).IsZero() {
		t.Fatalf("held with nothing else up")
	}
	// the held mode itself, another family, and a connection too young to
	// have outlived an early death show nothing
	pathHold.noteCarrierUp(key, generation, now.Add(-time.Hour))
	pathHold.noteCarrierUp(h3PathHoldKey{mode: TransportModeH1, ipFamily: 6}, generation, now.Add(-time.Hour))
	h1Token := pathHold.noteCarrierUp(h3PathHoldKey{mode: TransportModeH1}, generation, now)
	if !held(now).IsZero() || !held(now.Add(settings.CarrierProvenTimeout-time.Millisecond)).IsZero() {
		t.Fatalf("held by a carrier that shows nothing")
	}
	now = now.Add(settings.CarrierProvenTimeout)
	if !held(now).Equal(holdEndTime) {
		t.Fatalf("held until %s beside a proven h1, want %s", held(now), holdEndTime)
	}
	// h1 goes silent: the hold no longer holds, and what waits it out wakes
	_, notify := pathHold.heldUntil(key, now)
	pathHold.noteCarrierDown(h1Token, false, now)
	select {
	case <-notify:
	default:
		t.Fatalf("the end of the carrier woke nothing")
	}
	if !held(now).IsZero() {
		t.Fatalf("held after the carrier went silent")
	}
	// a dns carrier that a better mode replaced, its peer heard: it counts
	// for CarrierRecentTimeout after its end
	dnsToken := pathHold.noteCarrierUp(h3PathHoldKey{mode: TransportModeH3Dns}, generation, now)
	now = now.Add(time.Second)
	pathHold.noteCarrierDown(dnsToken, true, now)
	recentEndTime := now.Add(settings.CarrierRecentTimeout)
	want := holdEndTime
	if recentEndTime.Before(want) {
		want = recentEndTime
	}
	if !held(now).Equal(want) {
		t.Fatalf("held until %s after a replaced dns carrier, want %s", held(now), want)
	}
	if !held(recentEndTime).IsZero() {
		t.Fatalf("held past the recent carrier")
	}
}

// A network change ends every hold at once, wakes what waits it out, and
// counts no connection of the network before.
func TestH3PathHoldEndsOnANetworkChange(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	pathHold, settings, generation := testingH3PathHoldWithCarrier(now)
	key := h3PathHoldKey{mode: TransportModeH3}
	h1Token := pathHold.noteCarrierUp(h3PathHoldKey{mode: TransportModeH1}, generation, now.Add(-time.Hour))
	for range settings.EarlyDeathCount {
		now = now.Add(30 * time.Second)
		pathHold.noteEnd(key, generation, testingH3PathHoldEnd(25*time.Second, true), now)
	}
	heldUntil, notify := pathHold.heldUntil(key, now)
	if heldUntil.IsZero() {
		t.Fatalf("not held")
	}
	pathHold.networkChanged()
	select {
	case <-notify:
	default:
		t.Fatalf("the network change woke nothing")
	}
	if heldUntil, _ := pathHold.heldUntil(key, now); !heldUntil.IsZero() {
		t.Fatalf("held after the network change")
	}
	// the old network's connections count for nothing
	pathHold.noteCarrierDown(h1Token, true, now)
	if token := pathHold.noteCarrierUp(h3PathHoldKey{mode: TransportModeH1}, generation, now.Add(-time.Hour)); token != 0 {
		t.Fatalf("a connection of the old network counted")
	}
	for range settings.EarlyDeathCount {
		now = now.Add(30 * time.Second)
		if hold := pathHold.noteEnd(key, generation, testingH3PathHoldEnd(25*time.Second, true), now); hold != 0 {
			t.Fatalf("an end on the old network held for %s", hold)
		}
	}
}

// A clean close records a recent carrier; when the only live connection of
// that key then dies silent, the recent record goes with it so a held mode
// is free to dial at once.
func TestH3PathHoldForgetsRecentCarrierWhenItDiesSilent(t *testing.T) {
	settings := DefaultH3PathHoldSettings()
	pathHold := newH3PathHold(*settings)
	key := h3PathHoldKey{mode: TransportModeH3}
	h1Key := h3PathHoldKey{mode: TransportModeH1}
	now := time.Unix(1_000_000, 0)
	generation := pathHold.generation()
	h1Old := pathHold.noteCarrierUp(h1Key, generation, now.Add(-time.Hour))
	for range settings.EarlyDeathCount {
		pathHold.noteEnd(key, generation, testingH3PathHoldEnd(25*time.Second, true), now)
	}
	holdEnd := now.Add(settings.HoldTimeout)
	if held, _ := pathHold.heldUntil(key, now); !held.Equal(holdEnd) {
		t.Fatalf("held until %s beside the old h1, want %s", held, holdEnd)
	}
	pathHold.noteCarrierDown(h1Old, true, now)
	h1 := pathHold.noteCarrierUp(h1Key, generation, now.Add(10*time.Second))
	pathHold.noteCarrierDown(h1, false, now.Add(40*time.Second))
	if held, _ := pathHold.heldUntil(key, now.Add(40*time.Second)); !held.IsZero() {
		t.Fatalf("held until %s with no carrier, want not held", held)
	}
}

// A silent death of one connection keeps the recent carrier record while
// another connection of the same key is still up.
func TestH3PathHoldKeepsRecentCarrierWhileSameKeyConnectionLives(t *testing.T) {
	settings := DefaultH3PathHoldSettings()
	pathHold := newH3PathHold(*settings)
	key := h3PathHoldKey{mode: TransportModeH3}
	h1Key := h3PathHoldKey{mode: TransportModeH1}
	now := time.Unix(1_000_000, 0)
	generation := pathHold.generation()
	h1Old := pathHold.noteCarrierUp(h1Key, generation, now.Add(-time.Hour))
	for range settings.EarlyDeathCount {
		pathHold.noteEnd(key, generation, testingH3PathHoldEnd(25*time.Second, true), now)
	}
	holdEnd := now.Add(settings.HoldTimeout)
	pathHold.noteCarrierDown(h1Old, true, now)
	h1A := pathHold.noteCarrierUp(h1Key, generation, now.Add(10*time.Second))
	h1B := pathHold.noteCarrierUp(h1Key, generation, now.Add(10*time.Second))
	pathHold.noteCarrierDown(h1A, false, now.Add(40*time.Second))
	if held, _ := pathHold.heldUntil(key, now.Add(40*time.Second)); !held.Equal(holdEnd) {
		t.Fatalf("held until %s while another h1 lives, want %s", held, holdEnd)
	}
	pathHold.noteCarrierDown(h1B, false, now.Add(50*time.Second))
	if held, _ := pathHold.heldUntil(key, now.Add(50*time.Second)); !held.IsZero() {
		t.Fatalf("held until %s after the last h1 died silent, want not held", held)
	}
}
