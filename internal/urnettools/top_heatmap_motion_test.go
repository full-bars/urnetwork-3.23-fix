package urnettools

import (
	"math"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/internal/tui"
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
	if !proxyFlashActive(m.proxyFlashes[9], now) {
		t.Fatal("flash expired before 350ms")
	}
	now = now.Add(150 * time.Millisecond)
	if proxyFlashActive(m.proxyFlashes[9], now) {
		t.Fatal("flash lasted beyond 350ms")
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

func buffersEqualCells(a, b *tui.Buffer) bool {
	if a.Width() != b.Width() || a.Height() != b.Height() {
		return false
	}
	for y := 0; y < a.Height(); y++ {
		for x := 0; x < a.Width(); x++ {
			if a.Cell(x, y) != b.Cell(x, y) {
				return false
			}
		}
	}
	return true
}

func TestProxyMotionStyleModes(t *testing.T) {
	at := time.Unix(0, 0).Add(125 * time.Millisecond) // index 0 bucket 7 peaks at +0.20
	trough := time.Unix(0, 0).Add(375 * time.Millisecond)

	neon := tui.NeonThemeDepth(tui.DepthTrue)
	m := newTopModel(nil, 0, time.Second, neon, func() time.Time { return at })
	m.colorDepth = tui.DepthTrue
	base := m.proxyCellStyleWithUDP(connect.ProxyCellUp, 7, proxyUDPClassOK)

	m.proxyMotion = "off"
	if got := m.applyProxyMotionStyle(base, 0, connect.ProxyCellUp, 7, true, at); got != base {
		t.Fatalf("off mode altered style: got %+v, want %+v", got, base)
	}

	m.proxyMotion = "pulse"
	if got := m.applyProxyMotionStyle(base, 0, connect.ProxyCellUp, 0, false, at); got != base {
		t.Fatalf("idle cell moved: got %+v, want %+v", got, base)
	}
	if got := m.applyProxyMotionStyle(base, 0, connect.ProxyCellDead, 7, true, at); got != base {
		t.Fatalf("dead cell moved: got %+v, want %+v", got, base)
	}
	peakStyle := m.applyProxyMotionStyle(base, 0, connect.ProxyCellUp, 7, false, at)
	troughStyle := m.applyProxyMotionStyle(base, 0, connect.ProxyCellUp, 7, false, trough)
	if peakStyle == base || troughStyle == base || peakStyle == troughStyle {
		t.Fatalf("pulse did not modulate truecolor style: base=%+v peak=%+v trough=%+v", base, peakStyle, troughStyle)
	}
	flashStyle := m.applyProxyMotionStyle(base, 0, connect.ProxyCellUp, 7, true, at)
	if flashStyle.FG != tui.RGB(255, 255, 255) || flashStyle.Attrs&tui.AttrBold == 0 {
		t.Fatalf("truecolor flash = %+v, want white bold", flashStyle)
	}

	m.proxyMotion = "flash"
	if got := m.applyProxyMotionStyle(base, 0, connect.ProxyCellUp, 7, false, at); got != base {
		t.Fatalf("flash mode pulsed non-flashing cell: got %+v, want %+v", got, base)
	}
	if got := m.applyProxyMotionStyle(base, 0, connect.ProxyCellUp, 7, true, at); got != flashStyle {
		t.Fatalf("flash mode did not flash: got %+v, want %+v", got, flashStyle)
	}

	monoTheme, _ := tui.ThemeByName("mono")
	mono := newTopModel(nil, 0, time.Second, monoTheme, func() time.Time { return at })
	mono.proxyMotion = "pulse"
	monoBase := mono.proxyCellStyleWithUDP(connect.ProxyCellUp, 7, proxyUDPClassOK)
	if got := mono.applyProxyMotionStyle(monoBase, 0, connect.ProxyCellUp, 7, false, at); got.Attrs&tui.AttrBold == 0 {
		t.Fatalf("mono peak did not set bold: %+v", got)
	}
	if got := mono.applyProxyMotionStyle(monoBase, 0, connect.ProxyCellUp, 7, false, trough); got.Attrs&tui.AttrDim == 0 {
		t.Fatalf("mono trough did not set dim: %+v", got)
	}
	if got := mono.applyProxyMotionStyle(monoBase, 0, connect.ProxyCellUp, 7, true, at); got.Attrs&tui.AttrReverse == 0 {
		t.Fatalf("mono flash did not set reverse: %+v", got)
	}
}

func TestProxyMotionRenderStylesAndStrobeGuard(t *testing.T) {
	now := time.Unix(120, 0).Add(125 * time.Millisecond)
	neon := tui.NeonThemeDepth(tui.DepthTrue)
	styles := []struct {
		name  string
		style heatmapStyle
	}{
		{"glow", heatmapGlow},
		{"aurora", heatmapAurora},
		{"locality", heatmapLocality},
		{"blocks", heatmapBlocks},
		{"timeline", heatmapTimeline},
	}

	makeModel := func(style heatmapStyle, motion string, flashCount int) *topModel {
		m := newTopModel(nil, 0, time.Second, neon, func() time.Time { return now })
		m.colorDepth = tui.DepthTrue
		m.proxyHeatmapStyle = style
		m.proxyMotion = motion
		cells := make([]proxyCell, 8)
		flashes := make(map[int]time.Time)
		for i := range cells {
			cells[i] = proxyCell{index: i, state: connect.ProxyCellUp, bucket: 7}
			if i < flashCount {
				flashes[i] = now
			}
		}
		m.proxyCells = cells
		m.proxyFlashes = flashes
		return m
	}

	for _, tc := range styles {
		t.Run(tc.name, func(t *testing.T) {
			off := makeModel(tc.style, "off", 1)
			pulse := makeModel(tc.style, "pulse", 0)
			flashOK := makeModel(tc.style, "flash", 1)   // 1/8 <= 25%, allowed
			flashMany := makeModel(tc.style, "flash", 4) // 4/8 > 25%, suppressed

			render := func(m *topModel) *tui.Buffer {
				b := tui.New(32, 10)
				m.drawProxyHeatmap(b)
				return b
			}

			bOff := render(off)
			bPulse := render(pulse)
			bFlashOK := render(flashOK)
			bFlashMany := render(flashMany)

			if buffersEqualCells(bOff, bPulse) {
				t.Fatalf("%s: pulse produced same buffer as off", tc.name)
			}
			if buffersEqualCells(bOff, bFlashOK) {
				t.Fatalf("%s: allowed flash produced same buffer as off", tc.name)
			}
			if !buffersEqualCells(bOff, bFlashMany) {
				t.Fatalf("%s: strobe guard did not suppress >25%% flashes", tc.name)
			}
		})
	}
}

func TestWantMotionTick(t *testing.T) {
	now := time.Unix(200, 0)
	m := newTopModel(nil, 0, time.Second, tui.DefaultTheme(), func() time.Time { return now })
	m.proxyCells = []proxyCell{{index: 1, state: connect.ProxyCellUp, bucket: 5}}
	m.proxyFlashes = map[int]time.Time{1: now}

	// Sonar visible ticks regardless of motion mode or heatmapVisible.
	m.sonarVisible = true
	m.proxyMotion = "off"
	if !m.wantMotionTick(now) {
		t.Fatal("sonarVisible should request motion tick")
	}
	m.sonarVisible = false

	// Heatmap hidden does not tick.
	m.proxyMotion = "pulse"
	m.heatmapVisible = false
	if m.wantMotionTick(now) {
		t.Fatal("hidden heatmap should not request motion tick")
	}

	// Heatmap visible + motion off does not tick.
	m.heatmapVisible = true
	m.proxyMotion = "off"
	if m.wantMotionTick(now) {
		t.Fatal("motion off should not request motion tick")
	}

	// Pulse mode ticks when an up cell has bucket > 0.
	m.proxyMotion = "pulse"
	if !m.wantMotionTick(now) {
		t.Fatal("pulse mode with busy up cell should request motion tick")
	}

	// Pulse mode does not tick when all cells are idle or non-up and no flash is active.
	m.proxyCells = []proxyCell{
		{index: 1, state: connect.ProxyCellUp, bucket: 0},
		{index: 2, state: connect.ProxyCellDead, bucket: 7},
	}
	m.proxyFlashes = nil
	if m.wantMotionTick(now) {
		t.Fatal("idle and dead cells should not request motion tick")
	}

	// Flash mode ticks only while a flash is active.
	m.proxyMotion = "flash"
	m.proxyCells = []proxyCell{{index: 1, state: connect.ProxyCellUp, bucket: 5}}
	if m.wantMotionTick(now) {
		t.Fatal("flash mode without active flash should not request motion tick")
	}
	m.proxyFlashes = map[int]time.Time{1: now}
	if !m.wantMotionTick(now) {
		t.Fatal("flash mode with active flash should request motion tick")
	}
	if m.wantMotionTick(now.Add(proxyFlashDuration)) {
		t.Fatal("flash mode should stop ticking after flash expires")
	}
}

func TestTopMotionFrameGoldens(t *testing.T) {
	at := topBase.Add(125 * time.Millisecond)

	t.Run("top_motion_flash_100x30", func(t *testing.T) {
		m := topHeatGridModel(t, tui.NeonThemeDepth(tui.DepthTrue), 100)
		m.colorDepth = tui.DepthTrue
		m.proxyMotion = "flash"
		m.now = func() time.Time { return at }
		m.proxyFlashes = map[int]time.Time{0: at, 5: at}
		got, _ := showOnSim(t, m, 100, 30)
		assertGolden(t, "top_motion_flash_100x30", got)

		buf := tui.New(100, 30)
		m.render(buf)
		foundWhite := false
		for y := 0; y < buf.Height(); y++ {
			for x := 0; x < buf.Width(); x++ {
				st := buf.Cell(x, y).Style
				if (st.FG == tui.RGB(255, 255, 255) || st.BG == tui.RGB(255, 255, 255)) && st.Attrs&tui.AttrBold != 0 {
					foundWhite = true
				}
			}
		}
		if !foundWhite {
			t.Fatal("flash frame did not render any white flash cell")
		}
	})

	t.Run("top_motion_breath_100x30", func(t *testing.T) {
		m := topHeatGridModel(t, tui.NeonThemeDepth(tui.DepthTrue), 100)
		m.colorDepth = tui.DepthTrue
		m.proxyMotion = "pulse"
		m.now = func() time.Time { return at }
		for i := range m.proxyCells {
			if m.proxyCells[i].state == connect.ProxyCellUp {
				m.proxyCells[i].bucket = 7
			}
		}
		got, _ := showOnSim(t, m, 100, 30)
		assertGolden(t, "top_motion_breath_100x30", got)

		pulseBuf := tui.New(100, 30)
		m.render(pulseBuf)
		m.proxyMotion = "off"
		offBuf := tui.New(100, 30)
		m.render(offBuf)
		if buffersEqualCells(pulseBuf, offBuf) {
			t.Fatal("deep-breath frame matched motion-off buffer")
		}
	})
}
