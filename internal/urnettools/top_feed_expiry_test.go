package urnettools

import (
	"errors"
	"testing"
	"time"
)

func TestIndependentFeedExpiry(t *testing.T) {
	now := time.Unix(100, 0)
	m := topModel{now: func() time.Time { return now }, interval: time.Second, conn: topConnected, snap: &NodeSnapshot{}}
	m.snap.Rate.NowBps = 7
	m.rt.reset()
	sample := func(epoch int64, b uint64) {
		now = now.Add(time.Second)
		m.applyTraffic(0, &LiveTraffic{AtUnixNano: now.UnixNano(), ProcessEpoch: epoch, BillableBytes: b, TotalBytes: b, Transports: &LiveTransports{}}, nil)
	}
	sample(1, 1)
	sample(1, 101)
	m.applyInternals(0, &NodeInternals{AtUnixNano: now.UnixNano()}, nil)
	if m.rates().billable != 100 || !m.hasInternals() {
		t.Fatal(m.rates())
	}
	m.liveFamilyBytes.ok = true
	m.applyTraffic(0, nil, errors.New("miss"))
	if m.rates().billable != 7 || m.liveFamilyBytes.ok || len(m.transportsHistory.readings) != 0 || !m.hasInternals() {
		t.Fatal("traffic failure left stale data or cleared internals")
	}
	sample(1, 200)
	sample(1, 300)
	m.applyInternals(0, nil, errors.New("miss"))
	if m.hasInternals() || m.rates().billable != 100 {
		t.Fatal("internals failure affected traffic")
	}
	sample(2, 9999)
	if m.rates().billable != 7 {
		t.Fatal("spanned process change")
	}
	sample(2, 10099)
	m.expireReadings(now.Add(4 * time.Second))
	if m.rates().billable != 7 {
		t.Fatal("suppressed poll left stale rate")
	}
}
