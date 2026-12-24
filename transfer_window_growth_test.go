package connect

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// turns growth on for one test, on a host of hostByteCount with its own budget
func useSendWindowGrowth(t *testing.T, budgetByteCount ByteCount, hostByteCount int64) *TransferMemoryBudget {
	budget := NewTransferMemoryBudget(budgetByteCount)
	previousBudget := sendWindowGrowth.budget
	previousHost := sendWindowGrowth.hostByteCount
	sendWindowGrowth.budget = budget
	sendWindowGrowth.hostByteCount = func() int64 { return hostByteCount }
	SetSendWindowGrowth(true)
	t.Cleanup(func() {
		SetSendWindowGrowth(false)
		sendWindowGrowth.budget = previousBudget
		sendWindowGrowth.hostByteCount = previousHost
	})
	return budget
}

const growthTestHostByteCount = int64(8) << 30

// acks perInterval bytes every 10 ms for one second on a 100 ms round trip
func feedSendWindow(state *sendWindowState, configured ByteCount, perInterval ByteCount) {
	roundTrip := func(time.Time) time.Duration { return 100 * time.Millisecond }
	start := time.Unix(1000, 0)
	for i := range 100 {
		state.observeAcked(perInterval, start.Add(time.Duration(i)*10*time.Millisecond), configured, roundTrip)
	}
}

func advertisedSendWindowState(window ByteCount) *sendWindowState {
	state := &sendWindowState{}
	advertised := uint64(window)
	state.observeAdvertisement(&protocol.Ack{ReceiveWindowByteCount: &advertised})
	return state
}

// 512 KiB per 10 ms over 100 ms is 5 MiB per round trip, so the rule wants 10 MiB
func TestSendWindowGrowsToTwiceTheDeliveredBandwidthDelay(t *testing.T) {
	budget := useSendWindowGrowth(t, mib(64), growthTestHostByteCount)
	state := advertisedSendWindowState(mib(32))
	feedSendWindow(state, mib(4), kib(512))

	window, byPeer := state.limit(mib(4), time.Unix(3000, 0))
	if window != mib(10) || byPeer {
		t.Fatalf("window = %d byPeer = %t, want %d", window, byPeer, mib(10))
	}
	if budget.UsedByteCount() != mib(6) {
		t.Fatalf("budget used = %d, want the %d above the configured window", budget.UsedByteCount(), mib(6))
	}

	state.release()
	if window, _ := state.limit(mib(4), time.Unix(3000, 0)); window != mib(4) || budget.UsedByteCount() != 0 {
		t.Fatalf("after release window = %d, budget used = %d", window, budget.UsedByteCount())
	}
}

func TestSendWindowGrowthFollowsAFallingRate(t *testing.T) {
	budget := useSendWindowGrowth(t, mib(64), growthTestHostByteCount)
	state := advertisedSendWindowState(mib(32))
	feedSendWindow(state, mib(4), kib(512))
	roundTrip := func(time.Time) time.Duration { return 100 * time.Millisecond }
	start := time.Unix(2000, 0)
	for i := range 100 {
		state.observeAcked(kib(8), start.Add(time.Duration(i)*10*time.Millisecond), mib(4), roundTrip)
	}
	if window, _ := state.limit(mib(4), time.Unix(3000, 0)); window != mib(4) || budget.UsedByteCount() != 0 {
		t.Fatalf("window = %d, budget used = %d, want the configured window", window, budget.UsedByteCount())
	}
}

func TestSendWindowGrowthStaysWithinTheAdvertisement(t *testing.T) {
	useSendWindowGrowth(t, mib(64), growthTestHostByteCount)
	state := advertisedSendWindowState(mib(6))
	feedSendWindow(state, mib(4), kib(512))
	if window, _ := state.limit(mib(4), time.Unix(3000, 0)); window != mib(6) {
		t.Fatalf("window = %d, want the advertised %d", window, mib(6))
	}
}

// every sequence draws on one budget, and no one sequence takes over a quarter
func TestSendWindowGrowthSharesOneBudget(t *testing.T) {
	budget := useSendWindowGrowth(t, mib(16), growthTestHostByteCount)
	states := []*sendWindowState{}
	for range 6 {
		state := advertisedSendWindowState(mib(32))
		feedSendWindow(state, mib(4), kib(512))
		states = append(states, state)
	}
	if window, _ := states[0].limit(mib(4), time.Unix(3000, 0)); window != mib(8) {
		t.Fatalf("first window = %d, want %d", window, mib(8))
	}
	if window, _ := states[5].limit(mib(4), time.Unix(3000, 0)); window != mib(4) {
		t.Fatalf("last window = %d, want the configured %d", window, mib(4))
	}
	if budget.UsedByteCount() != mib(16) {
		t.Fatalf("budget used = %d, want %d", budget.UsedByteCount(), mib(16))
	}
}

func TestSendWindowGrowthHoldsTheConfiguredWindow(t *testing.T) {
	cases := []struct {
		name       string
		configured ByteCount
		prepare    func(t *testing.T)
		advertised bool
	}{
		{name: "off", configured: mib(4), advertised: true, prepare: func(t *testing.T) {
			SetSendWindowGrowth(false)
		}},
		{name: "tier window", configured: mib(1), advertised: true},
		{name: "small host", configured: mib(4), advertised: true, prepare: func(t *testing.T) {
			sendWindowGrowth.hostByteCount = func() int64 { return 2 << 30 }
		}},
		{name: "memory pressure", configured: mib(4), advertised: true, prepare: func(t *testing.T) {
			previous := MemoryBudget()
			SetMemoryBudget(mib(32))
			t.Cleanup(func() { SetMemoryBudget(previous) })
		}},
		{name: "no advertisement", configured: mib(4)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			budget := useSendWindowGrowth(t, mib(64), growthTestHostByteCount)
			if c.prepare != nil {
				c.prepare(t)
			}
			state := &sendWindowState{}
			if c.advertised {
				state = advertisedSendWindowState(mib(32))
			}
			feedSendWindow(state, c.configured, kib(512))
			if window, _ := state.limit(c.configured, time.Unix(3000, 0)); window != c.configured || budget.UsedByteCount() != 0 {
				t.Fatalf("window = %d, budget used = %d", window, budget.UsedByteCount())
			}
		})
	}
}

// a sequence with nothing outstanding, or gone, keeps none of the shared budget
func TestSendSequenceReturnsGrowthWhenIdleAndOnExit(t *testing.T) {
	budget := useSendWindowGrowth(t, mib(64), growthTestHostByteCount)
	synctest.Test(t, func(t *testing.T) {
		rig := startWindowRig(t, nil)
		hold := func() {
			budget.Reserve(mib(2))
			rig.seq.sendWindow.held = mib(2)
			rig.seq.sendWindow.budget = budget
		}
		rig.send(100)
		synctest.Wait()
		hold()
		rig.ackFirst(int64(mib(32)))
		synctest.Wait()
		if budget.UsedByteCount() != 0 {
			t.Fatalf("idle sequence holds %d", budget.UsedByteCount())
		}

		rig.send(100)
		synctest.Wait()
		hold()
		rig.seq.cancel()
		synctest.Wait()
		if budget.UsedByteCount() != 0 {
			t.Fatalf("exited sequence holds %d", budget.UsedByteCount())
		}
	})
}

// On a long fast path the configured 4 MiB is the limit. A larger advertised
// window then raises goodput, and all of the budget comes back at the end.
func TestSendWindowGrowthRaisesGoodputOnALongPath(t *testing.T) {
	cell := windowPathCell{
		roundTrip: 500 * time.Millisecond, megabits: 1000, flows: 1, advertised: mib(32),
	}
	fixed := runWindowPath(t, cell, 4*time.Second, 3*time.Second)
	budget := useSendWindowGrowth(t, mib(64), growthTestHostByteCount)
	grown := runWindowPath(t, cell, 4*time.Second, 3*time.Second)
	if grown.megabits < 1.5*fixed.megabits {
		t.Fatalf("goodput %.1f Mbit/s with growth, %.1f without", grown.megabits, fixed.megabits)
	}
	if budget.UsedByteCount() != 0 {
		t.Fatalf("budget used after close = %d", budget.UsedByteCount())
	}
}

// The documented limit: a memory target at the 64 MiB reference or above
// does not hold the configured window.
func TestSendWindowGrowthAllowsTargetAtReference(t *testing.T) {
	budget := useSendWindowGrowth(t, mib(64), growthTestHostByteCount)
	previous := MemoryBudget()
	SetMemoryBudget(referenceMemoryBudgetByteCount)
	t.Cleanup(func() { SetMemoryBudget(previous) })
	state := advertisedSendWindowState(mib(32))
	feedSendWindow(state, mib(4), kib(512))
	if window, _ := state.limit(mib(4), time.Unix(3000, 0)); window != mib(10) {
		t.Fatalf("window = %d, want %d", window, mib(10))
	}
	if budget.UsedByteCount() != mib(6) {
		t.Fatalf("budget used = %d, want %d", budget.UsedByteCount(), mib(6))
	}
	state.release()
}
