package connect

import (
	"testing"
	"testing/synctest"
	"time"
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
		rig.send(2000)
		synctest.Wait()
		// acknowledge it, leaving nothing outstanding
		rig.ackFirst(window)
		synctest.Wait()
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
		rig.send(2000)
		synctest.Wait()
		rig.ackFirst(int64(kib(8)))
		synctest.Wait()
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
