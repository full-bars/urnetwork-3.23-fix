package connect

import (
	"testing"
	"time"
)

func TestPlatformDeadlineUsesMeasuredTime(t *testing.T) {
	for _, offset := range []time.Duration{-time.Hour, time.Hour} {
		now := time.Now()
		clock := newPlatformClockWithDeviceNow(nil, func() time.Time { return now })
		if !clock.Observe(now.Add(offset), time.Millisecond, now, now) {
			t.Fatal("clock rejected sample")
		}
		deadline := now.Add(offset / 2).UnixMilli()
		c := sequenceContract{platformClock: clock, expirationTimeUnixMilli: &deadline}
		want := offset > 0
		if c.expired() != want {
			t.Fatalf("wrong active expiry with offset %v", offset)
		}
		q := newContractQueue(nil, false)
		q.platformClock = clock
		q.contracts[NewId()] = &queuedContract{expirationTimeUnixMilli: &deadline}
		_, expired := q.Poll(time.Time{})
		if (len(expired) > 0) != want {
			t.Fatalf("wrong queued expiry with offset %v", offset)
		}
	}
}
