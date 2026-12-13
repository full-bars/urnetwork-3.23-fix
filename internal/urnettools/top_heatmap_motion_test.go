package urnettools

import (
	"math"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

func TestProxyMotionLevel(t *testing.T) {
	at := time.Unix(0, 0)
	for _, tc := range []struct{ state, bucket uint8 }{{connect.ProxyCellUp, 0}, {connect.ProxyCellDead, 7}, {connect.ProxyCellConnecting, 7}, {connect.ProxyCellParked, 7}, {connect.ProxyCellDegraded, 7}} {
		if got := proxyMotionLevel(1, tc.state, tc.bucket, at); got != 0 {
			t.Fatalf("state %d bucket %d: got %v", tc.state, tc.bucket, got)
		}
	}
	if proxyMotionLevel(1, connect.ProxyCellUp, 7, at) == proxyMotionLevel(2, connect.ProxyCellUp, 7, at) {
		t.Fatal("different indices have the same phase")
	}
	// Index zero begins at phase zero. At one eighth of a second the fast
	// pulse reaches its peak while the slow pulse has not.
	fast := proxyMotionLevel(0, connect.ProxyCellUp, 7, at.Add(125*time.Millisecond))
	slow := proxyMotionLevel(0, connect.ProxyCellUp, 1, at.Add(125*time.Millisecond))
	if math.Abs(fast-0.2) > 1e-9 || slow <= 0 || slow >= 0.04 {
		t.Fatalf("fast=%v slow=%v", fast, slow)
	}
}

func TestProxyMotionGrades(t *testing.T) {
	at := time.Unix(0, 0)
	for _, tc := range []struct {
		bucket uint8
		peak   time.Duration
		depth  float64
	}{
		{1, 500 * time.Millisecond, 0.04},
		{3, 250 * time.Millisecond, 0.04 + 0.16/3},
		{7, 125 * time.Millisecond, 0.20},
	} {
		got := proxyMotionLevel(0, connect.ProxyCellUp, tc.bucket, at.Add(tc.peak))
		if math.Abs(got-tc.depth) > 1e-9 {
			t.Errorf("bucket %d at %v: got %v, want %v", tc.bucket, tc.peak, got, tc.depth)
		}
		got = proxyMotionLevel(0, connect.ProxyCellUp, tc.bucket, at.Add(2*tc.peak))
		if math.Abs(got) > 1e-9 {
			t.Errorf("bucket %d at half cycle: got %v, want zero", tc.bucket, got)
		}
	}
}

func TestProxyFlashEligibility(t *testing.T) {
	now := time.Unix(10, 0)
	up := func(bucket uint8) proxyCell { return proxyCell{state: connect.ProxyCellUp, bucket: bucket} }
	for _, tc := range []struct {
		name          string
		before, after proxyCell
		last          time.Time
		have, want    bool
	}{
		{"onset", up(0), up(1), time.Time{}, true, true},
		{"jump", up(2), up(5), time.Time{}, true, true},
		{"small jump", up(2), up(4), time.Time{}, true, false},
		{"cooldown", up(0), up(1), now.Add(-time.Second), true, false},
		{"cooldown boundary", up(0), up(1), now.Add(-2 * time.Second), true, true},
		{"first sample", up(0), up(1), time.Time{}, false, false},
		{"non-up", up(0), proxyCell{state: connect.ProxyCellDead, bucket: 7}, time.Time{}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := proxyFlashEligible(tc.before, tc.after, tc.last, now, tc.have); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestProxyFlashFrameAllowed(t *testing.T) {
	for _, tc := range []struct {
		flashes, visible int
		want             bool
	}{{0, 4, false}, {1, 3, false}, {1, 4, true}, {2, 7, false}, {2, 8, true}} {
		if got := proxyFlashFrameAllowed(tc.flashes, tc.visible); got != tc.want {
			t.Errorf("flashes=%d visible=%d: got %v", tc.flashes, tc.visible, got)
		}
	}
}

func TestProxyMotionChangeAllowed(t *testing.T) {
	now := time.Unix(100, 0)
	for _, tc := range []struct {
		name string
		last time.Time
		want bool
	}{
		{"first frame", time.Time{}, true},
		{"flash expires", now.Add(-200 * time.Millisecond), false},
		{"just before boundary", now.Add(-333333333 * time.Nanosecond), false},
		{"boundary", now.Add(-333333334 * time.Nanosecond), true},
		{"clock moved back", now.Add(time.Second), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := proxyMotionChangeAllowed(tc.last, now); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestProxyFlashTracking(t *testing.T) {
	m, _ := menuModel(t)
	now := time.Unix(100, 0)
	m.now = func() time.Time { return now }
	cell := proxyCell{index: 9, state: connect.ProxyCellUp}
	m.applyProxyCells(m.gen, []proxyCell{cell}, nil)
	cell.bucket = 1
	m.applyProxyCells(m.gen, []proxyCell{cell}, nil)
	if !proxyFlashActive(m.proxyFlashes[9], now) {
		t.Fatal("onset did not start a flash")
	}
	now = now.Add(200 * time.Millisecond)
	if proxyFlashActive(m.proxyFlashes[9], now) {
		t.Fatal("flash lasted beyond one frame")
	}
	cell.bucket = 0
	m.applyProxyCells(m.gen, []proxyCell{cell}, nil)
	cell.bucket = 7
	m.applyProxyCells(m.gen, []proxyCell{cell}, nil)
	if proxyFlashActive(m.proxyFlashes[9], now) {
		t.Fatal("cooldown did not suppress a repeated onset")
	}
	now = now.Add(2 * time.Second)
	cell.bucket = 0
	m.applyProxyCells(m.gen, []proxyCell{cell}, nil)
	cell.bucket = 3
	m.applyProxyCells(m.gen, []proxyCell{cell}, nil)
	if !proxyFlashActive(m.proxyFlashes[9], now) {
		t.Fatal("flash did not resume after cooldown")
	}
	m.applyProxyCells(m.gen, nil, nil)
	if len(m.proxyCells) != 0 {
		t.Fatal("missing grid retained proxy cells")
	}
}

func TestProxyFlashCooldownSurvivesMissingProxy(t *testing.T) {
	m, _ := menuModel(t)
	now := time.Unix(100, 0)
	m.now = func() time.Time { return now }
	cell := proxyCell{index: 9, state: connect.ProxyCellUp}
	m.applyProxyCells(m.gen, []proxyCell{cell}, nil)
	cell.bucket = 1
	m.applyProxyCells(m.gen, []proxyCell{cell}, nil)
	first := m.proxyFlashes[cell.index]
	now = now.Add(time.Second)
	m.applyProxyCells(m.gen, nil, nil)
	cell.bucket = 0
	m.applyProxyCells(m.gen, []proxyCell{cell}, nil)
	cell.bucket = 1
	m.applyProxyCells(m.gen, []proxyCell{cell}, nil)
	if got := m.proxyFlashes[cell.index]; !got.Equal(first) {
		t.Fatalf("flash cooldown lost after proxy disappeared: got %v, want %v", got, first)
	}
}
