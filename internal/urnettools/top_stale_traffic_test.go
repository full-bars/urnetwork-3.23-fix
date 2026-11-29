package urnettools

import (
	"errors"
	"testing"
	"time"
)

// A traffic reply that was requested before the provider was lost must not be
// folded into the live window. `lost` resets the window on purpose, and the
// reply's counters were sampled before that reset, so taking it would show
// pre-outage figures as the current rate once the provider is back.
func TestTopDropsATrafficReplyRequestedBeforeTheLoss(t *testing.T) {
	m, clock := liveModel(t, 100*time.Millisecond)
	snap, stale := topFlowingWithFamily(t)
	stale.AtUnixNano = clock.Now().Add(time.Second).UnixNano()

	gen, _, ok := m.wantTraffic(clock.Now())
	if !ok {
		t.Fatal("traffic was not requested")
	}

	// The provider goes away and answers a fresh snapshot again before the
	// slow reply lands.
	clock.Advance(time.Second)
	m.lost(clock.Now(), errors.New("gone"))
	m.apply(m.gen, snap, nil)
	if m.conn != topConnected {
		t.Fatalf("the provider did not reconnect: conn=%v", m.conn)
	}
	m.applyTraffic(gen, stale, nil)

	if n := len(m.live.samples); n != 0 {
		t.Fatalf("a reply from before the outage became the first sample of the new window: %d samples", n)
	}
	if m.liveFamilyBytes.ok {
		t.Fatalf("the family byte totals were taken from before the outage: %+v", m.liveFamilyBytes)
	}
	// The dropped reply still ends the request, so polling resumes.
	clock.Advance(100 * time.Millisecond)
	if _, _, ok := m.wantTraffic(clock.Now()); !ok {
		t.Fatal("traffic polling stopped after a dropped reply")
	}
}

// Without an outage in between, a reply is accepted exactly as before.
func TestTopAcceptsATrafficReplyWithNoLossInBetween(t *testing.T) {
	m, clock := liveModel(t, 100*time.Millisecond)
	_, lt := topFlowingWithFamily(t)
	lt.AtUnixNano = clock.Now().Add(time.Second).UnixNano()

	gen, _, ok := m.wantTraffic(clock.Now())
	if !ok {
		t.Fatal("traffic was not requested")
	}
	m.applyTraffic(gen, lt, nil)

	if n := len(m.live.samples); n != 1 {
		t.Fatalf("the reply did not reach the live window: %d samples", n)
	}
	if !m.liveFamilyBytes.ok {
		t.Fatalf("the family byte totals were not taken from the reply: %+v", m.liveFamilyBytes)
	}
}
