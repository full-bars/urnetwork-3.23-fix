package connect

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// The bytes a sequence keeps outstanding after its peer advertised window, with
// much more than that waiting to be sent.
func outstandingAfterAdvertisement(t *testing.T, window int64) (items int, byteCount ByteCount) {
	synctest.Test(t, func(t *testing.T) {
		rig := startWindowRig(t, func(settings *SendBufferSettings) {
			settings.ResendQueueMaxByteCount = kib(64)
			settings.SequenceBufferSize = 64
			settings.MinResendInterval = time.Hour
			settings.RttMinResendInterval = time.Hour
			settings.MaxResendInterval = time.Hour
			settings.AckTimeout = time.Hour
		})
		rig.holdThenDrain(window)
		for range 64 {
			rig.send(2000)
		}
		synctest.Wait()
		items, byteCount = rig.seq.resendQueue.QueueSize()
	})
	return
}

func TestSendWindowHonoursSmallerAdvertisement(t *testing.T) {
	_, byteCount := outstandingAfterAdvertisement(t, int64(kib(8)))
	// the item that crosses the limit is admitted
	if kib(8)+2000 < byteCount || byteCount < kib(8) {
		t.Fatalf("outstanding = %d, want about %d", byteCount, kib(8))
	}
}

func TestSendWindowAllowsOneItemAtZeroAdvertisement(t *testing.T) {
	items, _ := outstandingAfterAdvertisement(t, 0)
	if items != 1 {
		t.Fatalf("outstanding items = %d, want 1", items)
	}
}

func TestSendWindowNeverExceedsConfiguredWindow(t *testing.T) {
	_, byteCount := outstandingAfterAdvertisement(t, int64(mib(8)))
	if kib(64)+2000 < byteCount || byteCount < kib(64) {
		t.Fatalf("outstanding = %d, want about %d", byteCount, kib(64))
	}
}

func TestSendWindowKeepsConfiguredWindowWithoutAdvertisement(t *testing.T) {
	_, byteCount := outstandingAfterAdvertisement(t, -1)
	if kib(64)+2000 < byteCount || byteCount < kib(64) {
		t.Fatalf("outstanding = %d, want about %d", byteCount, kib(64))
	}
}

// Time spent waiting on the peer's advertisement is counted apart from time
// spent waiting on the sender's own window.
func TestWindowStatsCountBlockedByPeer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := TransferWindowStatsNow()
		rig := startWindowRig(t, func(settings *SendBufferSettings) {
			settings.ResendQueueMaxByteCount = kib(64)
			settings.SequenceBufferSize = 64
			settings.MinResendInterval = time.Hour
			settings.RttMinResendInterval = time.Hour
			settings.MaxResendInterval = time.Hour
			settings.AckTimeout = time.Hour
		})
		rig.holdThenDrain(int64(kib(8)))
		for range 32 {
			rig.send(2000)
		}
		synctest.Wait()
		time.Sleep(10 * time.Second)
		rig.ackFirst(int64(kib(8)))
		synctest.Wait()

		after := TransferWindowStatsNow()
		if d := after.BlockedPeer - before.BlockedPeer; d < 10*time.Second || 11*time.Second < d {
			t.Fatalf("time blocked on the peer window = %s, want about 10s", d)
		}
		if after.BlockedOwn != before.BlockedOwn {
			t.Fatalf("time blocked on own window grew by %s", after.BlockedOwn-before.BlockedOwn)
		}
	})
}

// makes the peer report that it holds an item out of order, then acknowledges
// everything, leaving nothing outstanding
func (self *windowRig) holdThenDrain(window int64) {
	self.send(2000)
	self.send(2000)
	synctest.Wait()
	self.ack(self.seq.resendQueue.PeekLast(), window, true)
	synctest.Wait()
	self.ackFirst(window)
	synctest.Wait()
	self.ackFirst(window)
	synctest.Wait()
}

// An in-order peer holds nothing, so its hold capacity does not limit the sender.
func TestSendWindowIgnoresAdvertisementWhilePeerHoldsNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rig := startWindowRig(t, func(settings *SendBufferSettings) {
			settings.ResendQueueMaxByteCount = kib(64)
			settings.SequenceBufferSize = 64
			settings.MinResendInterval = time.Hour
			settings.RttMinResendInterval = time.Hour
			settings.MaxResendInterval = time.Hour
			settings.AckTimeout = time.Hour
		})
		rig.send(2000)
		synctest.Wait()
		rig.ackFirst(int64(kib(8)))
		synctest.Wait()
		for range 64 {
			rig.send(2000)
		}
		synctest.Wait()
		if _, byteCount := rig.seq.resendQueue.QueueSize(); byteCount < kib(64) {
			t.Fatalf("outstanding = %d, want the configured %d", byteCount, kib(64))
		}
	})
}

func TestSendWindowLimitLapsesAfterThePeerStopsHolding(t *testing.T) {
	state := advertisedSendWindowState(kib(8))
	start := time.Unix(1000, 0)
	state.observeHeld(start)
	if window, byPeer := state.limit(kib(64), start.Add(29*time.Second)); window != kib(8) || !byPeer {
		t.Fatalf("window = %d byPeer = %t while holding", window, byPeer)
	}
	if window, byPeer := state.limit(kib(64), start.Add(31*time.Second)); window != kib(64) || byPeer {
		t.Fatalf("window = %d byPeer = %t after the hold lapsed", window, byPeer)
	}
}

// The peer window clamp is on by default and can be turned off live.
func TestSendWindowPeerLimitSwitch(t *testing.T) {
	if !SendWindowPeerLimitEnabled() {
		t.Fatal("peer window limit must default on")
	}
	t.Cleanup(func() { SetSendWindowPeerLimit(true) })
	state := advertisedSendWindowState(kib(8))
	start := time.Unix(1000, 0)
	state.observeHeld(start)
	SetSendWindowPeerLimit(false)
	if window, byPeer := state.limit(kib(64), start.Add(time.Second)); window != kib(64) || byPeer {
		t.Fatalf("switch off: window = %d byPeer = %t, want %d false", window, byPeer, kib(64))
	}
	SetSendWindowPeerLimit(true)
	if window, byPeer := state.limit(kib(64), start.Add(time.Second)); window != kib(8) || !byPeer {
		t.Fatalf("switch on: window = %d byPeer = %t, want %d true", window, byPeer, kib(8))
	}
}

// The hold start is elapsed time from a process start value, so a wall clock
// step cannot lengthen the hold.
func TestSendWindowHoldStoresMonotonicElapsedTime(t *testing.T) {
	state := advertisedSendWindowState(kib(8))
	start := time.Now()
	state.observeHeld(start)
	if held := state.heldAt.Load(); held <= 0 || held >= int64(365*24*time.Hour) {
		t.Fatalf("heldAt = %d, want elapsed nanoseconds since process start, not a unix timestamp", held)
	}
	if !state.holding(start.Add(29 * time.Second)) {
		t.Fatal("hold lapsed before 30 seconds")
	}
	if state.holding(start.Add(31 * time.Second)) {
		t.Fatal("hold did not lapse after 30 seconds")
	}
}

// A window update repeats the latest ack with no tag, even when that ack was
// selective. It carries no new gap, so it must not restart the hold.
func TestSendWindowWindowUpdateDoesNotRestartHold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		window := uint64(kib(8))
		state := &sendWindowState{}
		state.observeAdvertisement(&protocol.Ack{
			Selective:              true,
			Tag:                    &protocol.Tag{SendTime: uint64(time.Now().UnixMilli())},
			ReceiveWindowByteCount: &window,
		})
		time.Sleep(29 * time.Second)
		state.observeAdvertisement(&protocol.Ack{
			Selective:              true,
			ReceiveWindowByteCount: &window,
		})
		time.Sleep(2 * time.Second)
		if w, byPeer := state.limit(kib(64), state.holdClock()); w != kib(64) || byPeer {
			t.Fatalf("after 31s window = %d byPeer = %t, want the configured window", w, byPeer)
		}
	})
}

// A peer that advertises zero still leaves the queue a one byte limit, so the
// exact-accounting admission cannot refuse an empty queue.
func TestSendWindowZeroAdvertisementLimitIsOneByte(t *testing.T) {
	state := advertisedSendWindowState(0)
	start := time.Unix(1000, 0)
	state.observeHeld(start)
	if window, byPeer := state.limit(kib(64), start.Add(time.Second)); window != 1 || !byPeer {
		t.Fatalf("window = %d byPeer = %t, want 1 true", window, byPeer)
	}
}

// The same with retained-byte accounting on: an empty queue still admits one
// item at a zero advertisement.
func TestSendWindowAllowsOneItemAtZeroAdvertisementWithRetainedAccounting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		budget := NewTransferMemoryBudget(kib(64))
		child := NewTransferMemoryBudgetWithParent(kib(32), budget)
		rig := startWindowRig(t, func(settings *SendBufferSettings) {
			settings.ResendQueueMaxByteCount = kib(64)
			settings.SequenceBufferSize = 64
			settings.MinResendInterval = time.Hour
			settings.RttMinResendInterval = time.Hour
			settings.MaxResendInterval = time.Hour
			settings.AckTimeout = time.Hour
			settings.ResendQueueBudget = child
			settings.ResendQueueRetainedByteAccounting = true
		})
		rig.holdThenDrain(0)
		for range 64 {
			rig.send(2000)
		}
		synctest.Wait()
		items, _ := rig.seq.resendQueue.QueueSize()
		if items != 1 {
			t.Fatalf("outstanding items = %d, want 1", items)
		}
	})
}
