package connect

import (
	"testing"
	"time"
)

// The expiry scan drops what has expired, wherever it is queued, and schedules
// the next scan no later than the earliest deadline that can follow.
func TestDropExpiredRetainedSchedulesTheNextScan(t *testing.T) {
	_, seq := newH1TestSequence(t)
	now := time.Now()
	backstop := seq.sendBufferSettings.AckTimeout * 10

	add := func(sequenceNumber uint64, deadline time.Time) *sendItem {
		item := &sendItem{
			transferItem: transferItem{
				messageId:      NewId(),
				sequenceNumber: sequenceNumber,
			},
			retainAfterAckTimeout: true,
			backstopDeadline:      deadline,
			ackCallback:           func(error) {},
		}
		seq.sendItems = append(seq.sendItems, item)
		seq.resendQueue.Add(item)
		return item
	}
	queued := func(item *sendItem) bool {
		_, ok := seq.resendQueue.ContainsMessageId(item.messageId)
		return ok
	}

	seq.dropExpiredRetained(now)
	if !seq.nextRetainScan.Equal(now.Add(backstop)) {
		t.Fatalf("empty queue: next scan in %s, want %s", seq.nextRetainScan.Sub(now), backstop)
	}

	later := add(1, now.Add(backstop/2))
	expired := add(2, now)
	seq.dropExpiredRetained(now)
	if queued(expired) || !queued(later) {
		t.Fatalf("expired queued=%t, later queued=%t", queued(expired), queued(later))
	}
	if !seq.nextRetainScan.Equal(later.backstopDeadline) {
		t.Fatalf("next scan in %s, want %s", seq.nextRetainScan.Sub(now), backstop/2)
	}

	seq.dropExpiredRetained(later.backstopDeadline)
	if queued(later) {
		t.Fatal("item still queued at its deadline")
	}
}
