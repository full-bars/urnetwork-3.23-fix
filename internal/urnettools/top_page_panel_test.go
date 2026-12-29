package urnettools

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/internal/tui"
)

func TestPanelMathAndDots(t *testing.T) {
	for _, tc := range []struct{ input, want float64 }{{0, 0}, {40, 1}, {80, 1}, {2.5, math.Pow(2.5/40, .4)}} {
		if got := panelLevel(tc.input); math.Abs(got-tc.want) > 1e-9 {
			t.Fatalf("level(%v) = %v", tc.input, got)
		}
	}
	if math.Abs(panelAngle(0)-3*math.Pi/4) > 1e-9 || math.Abs(panelAngle(1)-9*math.Pi/4) > 1e-9 {
		t.Fatal("dial angles")
	}
	for _, ascii := range []bool{false, true} {
		b := tui.New(3, 2)
		c := panelCanvas{b: b, dots: make(map[[2]int]panelDot)}
		c.dot(0, 0, tui.Style{})
		c.dot(0, 1, tui.Style{})
		c.dot(1, 0, tui.Style{})
		c.flush(ascii)
		want := '⠋'
		if ascii {
			want = '*'
		}
		if got := b.Cell(0, 0).Rune; got != want {
			t.Fatalf("ascii=%v got %q want %q", ascii, got, want)
		}
	}
}

func TestPanelNeedleUsesHostFallback(t *testing.T) {
	if v, live := panelNeedle(false, true, true, .6); v != .6 || !live {
		t.Fatalf("host fallback needle %v %v", v, live)
	}
	if v, live := panelNeedle(false, true, false, .6); v != 0 || live {
		t.Fatalf("no CPU source needle %v %v", v, live)
	}
	if v, live := panelNeedle(true, true, true, .6); v != 0 || live {
		t.Fatalf("stale needle %v %v", v, live)
	}
	if v, live := panelNeedle(false, false, false, .4); v != .4 || !live {
		t.Fatalf("traffic dial needle %v %v", v, live)
	}
}

func TestPanelPageAndLayout(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(2), clock)
	m.snap = &NodeSnapshot{}
	m.snapAt = topBase
	m.snap.Resources.Host = &SnapshotHostResources{}
	m.host.cpu = []float64{.5}
	m.snap.Traffic = &SnapshotTraffic{Directions: &SnapshotTrafficDirections{BillableTx: SnapshotTrafficDirection{NowBps: 1e6}, BillableRx: SnapshotTrafficDirection{NowBps: 2e6}}}
	m.selectPageID("panel")
	for _, tc := range []struct {
		w, h  int
		ascii bool
	}{{120, 40, false}, {80, 24, false}, {120, 40, true}, {80, 24, true}} {
		m.theme = tui.DefaultTheme()
		if tc.ascii {
			m.theme = tui.MonoTheme()
		}
		b := tui.New(tc.w, tc.h)
		renderFresh(m, b)
		frame := b.String()
		for _, label := range []string{"Gauges", "CPU BUSY", "TRIP"} {
			if !strings.Contains(frame, label) {
				t.Fatalf("%dx%d missing %q\n%s", tc.w, tc.h, label, frame)
			}
		}
		if tc.ascii {
			for _, r := range frame {
				if r > 127 {
					t.Fatalf("non-ASCII %q", r)
				}
			}
		}
	}
	pressRune(m, 'f')
	if m.selectedPage().id != "panel" {
		t.Fatal("f must not leave the Gauges page")
	}
	m.selectPageID("system")
	sys := tui.New(120, 40)
	renderFresh(m, sys)
	if strings.Contains(sys.String(), "CPU BUSY") {
		t.Fatal("Host page shows panel content")
	}
}

func TestPanelTicksAndNeedle(t *testing.T) {
	for _, tc := range []struct{ f, x, y float64 }{{0, -math.Sqrt(.5), math.Sqrt(.5) * 1.1}, {.5, 0, -1.1}, {1, math.Sqrt(.5), math.Sqrt(.5) * 1.1}} {
		x, y := panelPoint(0, 0, 1, tc.f)
		if math.Abs(x-tc.x) > 1e-9 || math.Abs(y-tc.y) > 1e-9 {
			t.Fatalf("point %v = %v,%v", tc.f, x, y)
		}
	}
	for _, tc := range []struct {
		cpu    bool
		labels []string
		values []float64
	}{
		{false, []string{"0", "1", "5", "10", "20", "40"}, []float64{0, 1, 5, 10, 20, 40}},
		{true, []string{"0", "25", "50", "75", "100"}, []float64{0, .25, .5, .75, 1}},
	} {
		ticks := panelTicks(tc.cpu)
		if len(ticks) != len(tc.labels) {
			t.Fatal(ticks)
		}
		for i, tick := range ticks {
			want := tc.values[i]
			if !tc.cpu {
				want = panelLevel(want)
			}
			if tick.label != tc.labels[i] || math.Abs(tick.fraction-want) > 1e-9 {
				t.Fatal(tick)
			}
		}
	}
}

func TestPanelCPUStates(t *testing.T) {
	for _, tc := range []struct{ state, text string }{
		{"unavailable", "Unavailable on this provider"},
		{"busy", "Profiler busy"}, {"warming", "Collecting"}, {"ok", "25% H3"},
	} {
		t.Run(tc.state, func(t *testing.T) {
			m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
			m.snap = &NodeSnapshot{}
			m.snap.Resources.Host = &SnapshotHostResources{}
			m.snapAt = topBase
			m.panelCPU = panelCPUFixture()
			m.panelCPU.State = tc.state
			m.selectPageID("panel")
			b := tui.New(120, 40)
			renderFresh(m, b)
			if !strings.Contains(b.String(), tc.text) {
				t.Fatalf("missing %q\n%s", tc.text, b.String())
			}
		})
	}
	if panelCPUStatus(nil) != "Waiting for first sample" {
		t.Fatal("nil source")
	}
	src := newDemoTopSource(func() time.Time { return topBase })
	fixture, err := src.(panelCPUSource).FetchCPUWindow(Provider{})
	if err != nil || fixture.State != "ok" || panelCPUValue(fixture, "idle") != 310 {
		t.Fatal(fixture, err)
	}
}

func TestPanelLamps(t *testing.T) {
	w := panelCPUFixture()
	cases := []struct {
		name     string
		stale    bool
		gc, idle int
		ext      uint64
		busy     float64
		index    int
		want     bool
	}{
		{"stale on", true, 0, 310, 0, 0, 0, true}, {"stale off", false, 0, 310, 0, 0, 0, false},
		{"coverage", false, 0, 310, 0, 0, 1, true},
		{"gc on", false, 90, 310, 0, 0, 2, true}, {"gc off", false, 89, 310, 0, 0, 2, false},
		{"ext on", false, 0, 310, 100001, 0, 3, true}, {"ext off", false, 0, 310, 100000, 0, 3, false},
		{"cpu on", false, 0, 310, 0, .851, 4, true}, {"cpu off", false, 0, 310, 0, .85, 4, false},
		{"idle on", false, 0, 149, 0, 0, 5, true}, {"idle off", false, 0, 150, 0, 0, 5, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w.Rows = []panelCPURow{{"gc", tc.gc}, {"idle", tc.idle}}
			got := panelLampStates(tc.stale, w, tc.ext, tc.busy)
			if got[tc.index] != tc.want {
				t.Fatal(got)
			}
		})
	}
}

func TestPanelCPUProviderResponses(t *testing.T) {
	for _, state := range []string{"ok", "warming", "busy", "unavailable"} {
		t.Run(state, func(t *testing.T) {
			raw := `{"ok":true,"cpu_window":{"state":"` + state + `","age_ms":12,"samples":3,"lost":1,"truncated":true,"rows":[{"class":"h3","tenths":240}]}}`
			w, err := decodePanelCPUResponse(controlResponse{OK: true, Raw: []byte(raw)})
			if err != nil || w.State != state || w.AgeMS != 12 || w.Samples != 3 || w.Lost != 1 || !w.Truncated || panelCPUValue(w, "h3") != 240 {
				t.Fatalf("response: %#v, %v", w, err)
			}
		})
	}
	w, err := decodePanelCPUResponse(controlResponse{Error: "unknown command"})
	if err != nil || w.State != "unavailable" {
		t.Fatalf("old provider: %#v, %v", w, err)
	}
}

func TestPanelCPUFrames(t *testing.T) {
	for _, size := range [][2]int{{120, 40}, {80, 24}} {
		for _, state := range []string{"ok", "warming"} {
			m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
			m.snap = &NodeSnapshot{}
			m.snap.Resources.Host = &SnapshotHostResources{}
			m.snapAt = topBase
			m.panelCPU = panelCPUFixture()
			m.panelCPU.State = state
			m.selectPageID("panel")
			b := tui.New(size[0], size[1])
			renderFresh(m, b)
			want := "25% H3"
			if state == "warming" {
				want = "Collecting"
			}
			if !strings.Contains(b.String(), want) {
				t.Fatalf("%dx%d %s missing %q\n%s", size[0], size[1], state, want, b.String())
			}
		}
	}
}

func TestPanelCarrierFrames(t *testing.T) {
	for _, size := range [][2]int{{120, 40}, {80, 24}} {
		for _, count := range []int{0, 1, 4, 8} {
			m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
			m.snap = &NodeSnapshot{}
			m.snap.Resources.Host = &SnapshotHostResources{}
			m.snapAt = topBase
			m.panelCPU = panelCPUFixture()
			m.selectPageID("panel")
			for i := 0; i < count; i++ {
				m.extender.CarrierBytes = append(m.extender.CarrierBytes, ExtenderCarrierBytes{Carrier: fmt.Sprintf("test%d", i), RateInBps: uint64(i+1) * 1048576, LiveConns: uint64(i + 1)})
			}
			b := tui.New(size[0], size[1])
			renderFresh(m, b)
			frame := b.String()
			if count == 0 && !strings.Contains(frame, "unavailable") {
				t.Fatalf("%v missing unavailable", size)
			}
			if count > 0 && !strings.Contains(frame, fmt.Sprintf("test%d", count-1)) {
				t.Fatalf("%v count %d missing highest carrier", size, count)
			}
			limit := 6
			if size[0] == 80 {
				limit = 3
			}
			if count > limit && !strings.Contains(frame, fmt.Sprintf("+%d more", count-limit)) {
				t.Fatalf("%v count %d missing overflow\n%s", size, count, frame)
			}
		}
	}
}

// panelSizedModel is a model on the Gauges page with direction data.
func panelSizedModel() *topModel {
	m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	m.snap = &NodeSnapshot{}
	m.snap.Resources.Host = &SnapshotHostResources{}
	m.snapAt = topBase
	m.snap.Traffic = &SnapshotTraffic{Directions: &SnapshotTrafficDirections{BillableTx: SnapshotTrafficDirection{NowBps: 1e6}, BillableRx: SnapshotTrafficDirection{NowBps: 2e6}}}
	m.selectPageID("panel")
	return m
}

// A layout is chosen only when the rows it writes fit. The full one writes down
// to the socket row, the compact one to the trip line, and a smaller page says
// it needs more room.
func TestPanelLayoutFitsItsRows(t *testing.T) {
	for _, tc := range []struct {
		w, inner int
		want     []string
		unwanted []string
	}{
		{120, 35, []string{"SOCKETS RX", "coverage incomplete", "OUT TO THE INTERNET"}, nil},
		{120, 34, []string{"SOCKETS RX", "coverage incomplete"}, nil},
		{120, 33, []string{"TRIP", "SOCKETS RX"}, []string{"OUT TO THE INTERNET", "coverage incomplete"}},
		{120, 22, []string{"TRIP", "SOCKETS RX"}, []string{"OUT TO THE INTERNET"}},
		{80, 19, []string{"TRIP", "SOCKETS RX"}, nil},
		{80, 18, []string{"Gauges need more room"}, []string{"TRIP", "CPU BUSY"}},
		{120, 16, []string{"Gauges need more room"}, []string{"TRIP", "CPU BUSY"}},
	} {
		m := panelSizedModel()
		b := tui.New(tc.w, tc.inner+5)
		renderFresh(m, b)
		frame := b.String()
		for _, s := range tc.want {
			if !strings.Contains(frame, s) {
				t.Errorf("%dx%d inner: missing %q\n%s", tc.w, tc.inner, s, frame)
			}
		}
		for _, s := range tc.unwanted {
			if strings.Contains(frame, s) {
				t.Errorf("%dx%d inner: unexpected %q\n%s", tc.w, tc.inner, s, frame)
			}
		}
	}
}

// panelDialCells counts the cells in the OUT dial area drawn in the live
// colours (the paid arc and the live needle).
func panelDialCells(m *topModel) int {
	b := tui.New(80, 24)
	renderFresh(m, b)
	th := m.theme
	n := 0
	for y := 6; y <= 10; y++ {
		for x := 0; x < 26; x++ {
			fg := b.Cell(x, y).Style.FG
			if b.Cell(x, y).Rune != ' ' && (fg == th.OK.FG || fg == th.Accent.FG) {
				n++
			}
		}
	}
	return n
}

// With no direction block the OUT dial draws no paid arc and no live needle.
// A provider that reports zero keeps the live needle.
func TestPanelDialsDimWithoutDirectionData(t *testing.T) {
	missing := panelSizedModel()
	missing.snap.Traffic.Directions = nil
	if n := panelDialCells(missing); n != 0 {
		t.Errorf("a dial without data drew %d live cells", n)
	}
	zero := panelSizedModel()
	zero.snap.Traffic.Directions = &SnapshotTrafficDirections{}
	if n := panelDialCells(zero); n == 0 {
		t.Error("a reported zero lost its live needle")
	}
}

// The Gauges verdict follows the Lanes rule: rates within 15 percent of their
// sum are balanced.
func TestPanelVerdictMatchesTheLanesRule(t *testing.T) {
	for _, tc := range []struct {
		out, back float64
		want      string
	}{
		{1e6, 1.25e6, "balanced"}, {1e6, 2e6, "mostly BACK to users"}, {2e6, 1e6, "mostly OUT to the internet"}, {0, 0, "balanced"},
	} {
		m := panelSizedModel()
		m.snap.Traffic.Directions.BillableTx.NowBps = tc.out
		m.snap.Traffic.Directions.BillableRx.NowBps = tc.back
		b := tui.New(120, 40)
		renderFresh(m, b)
		if frame := b.String(); !strings.Contains(frame, tc.want) {
			t.Errorf("out=%v back=%v: want %q\n%s", tc.out, tc.back, tc.want, frame)
		}
		if want, got := flowVerdict(tc.out, tc.back, false), tc.want; want != got {
			t.Errorf("out=%v back=%v: Lanes says %q, Gauges says %q", tc.out, tc.back, want, got)
		}
	}
}

// A transport with a missing record or a reset counter shows "-" on the trip
// line, not a measured zero. A valid unchanged counter still shows 0.0.
func TestPanelTripLinkShowsPlaceholdersForMissingRates(t *testing.T) {
	tr := func(rx, tx uint64) *LiveTransport { return &LiveTransport{BytesRx: rx, BytesTx: tx} }
	for _, tc := range []struct {
		name       string
		first, now *LiveTransports
		want       string
	}{
		{"only H1Plus", &LiveTransports{H1Plus: tr(0, 0)}, &LiveTransports{H1Plus: tr(1<<20, 2<<20)}, "LINK H1 1.0 / 2.0  H3 - / - MiB/s"},
		{"only H3", &LiveTransports{H3: tr(0, 0)}, &LiveTransports{H3: tr(3<<20, 4<<20)}, "LINK H1 - / -  H3 3.0 / 4.0 MiB/s"},
		{"reset H3", &LiveTransports{H1WebSocket: tr(0, 0), H3: tr(9, 9)}, &LiveTransports{H1WebSocket: tr(1<<20, 1<<20), H3: tr(1, 1)}, "LINK H1 1.0 / 1.0  H3 - / - MiB/s"},
		{"unchanged", &LiveTransports{H1WebSocket: tr(5, 5), H3: tr(7, 7)}, &LiveTransports{H1WebSocket: tr(5, 5), H3: tr(7, 7)}, "LINK H1 0.0 / 0.0  H3 0.0 / 0.0 MiB/s"},
	} {
		m := panelSizedModel()
		m.transportsHistory.push(int64(time.Second), tc.first)
		m.transportsHistory.push(int64(2*time.Second), tc.now)
		b := tui.New(120, 40)
		renderFresh(m, b)
		if frame := b.String(); !strings.Contains(frame, tc.want) {
			t.Errorf("%s: want %q\n%s", tc.name, tc.want, frame)
		}
	}
}

// The SOCKETS row shows placeholders once the snapshot is stale.
func TestPanelSocketsRowDimsWhenStale(t *testing.T) {
	m := panelSizedModel()
	m.snap.Traffic.Directions.TotalRx.NowBps = 3 << 20
	m.snap.Traffic.Directions.TotalTx.NowBps = 5 << 20
	b := tui.New(80, 24)
	renderFresh(m, b)
	if !strings.Contains(b.String(), "SOCKETS RX 3.0  TX 5.0 MiB/s") {
		t.Fatalf("fresh socket rates missing\n%s", b.String())
	}
	m.snapAt = topBase.Add(-time.Hour)
	renderFresh(m, b)
	frame := b.String()
	if !strings.Contains(frame, "STALE DATA") || strings.Contains(frame, "3.0") || !strings.Contains(frame, "SOCKETS RX -  TX -") {
		t.Fatalf("stale frame still shows socket rates\n%s", frame)
	}
}

// The carrier row sizes its bars after reserving room for the values, the unit
// and the live count, so none of them is clipped.
func TestPanelCarrierRowFitsTheWidth(t *testing.T) {
	c := ExtenderCarrierBytes{Carrier: "tcp-443", RateInBps: 1 << 20, RateOutBps: 1 << 20, LiveConns: 2}
	for _, size := range [][2]int{{90, 39}, {100, 40}, {120, 40}, {80, 24}} {
		m := panelSizedModel()
		m.extender.CarrierBytes = []ExtenderCarrierBytes{c}
		b := tui.New(size[0], size[1])
		renderFresh(m, b)
		found := false
		for _, row := range strings.Split(b.String(), "\n") {
			if strings.Contains(row, "tcp 443") {
				found = true
				if !strings.Contains(row, "1.0 MiB/s 2 live") {
					t.Errorf("%v: the carrier row is clipped: %q", size, row)
				}
			}
		}
		if !found {
			t.Errorf("%v: no carrier row", size)
		}
	}
	if n := panelCarrierBars(90, 30, "tcp 443", c); n >= 30 || n < 1 {
		t.Errorf("bars at 90 columns = %d", n)
	}
	if n := panelCarrierBars(200, 30, "tcp 443", c); n != 30 {
		t.Errorf("bars at 200 columns = %d, want the full 30", n)
	}
	if n := panelCarrierBars(10, 30, "tcp 443", c); n != 0 {
		t.Errorf("bars at 10 columns = %d, want none", n)
	}
}

func TestPanelThemeAndStaleFrames(t *testing.T) {
	for _, name := range []string{"default", "mono", "high-contrast", "colorblind"} {
		theme, ok := tui.ThemeByName(name)
		if !ok {
			t.Fatal(name)
		}
		for _, size := range [][2]int{{120, 40}, {80, 24}} {
			for _, stale := range []bool{false, true} {
				m := newTestModel(theme, topProviders(1), &fakeClock{t: topBase})
				m.snap = &NodeSnapshot{}
				m.snap.Resources.Host = &SnapshotHostResources{}
				m.snapAt = topBase
				m.snap.Traffic = &SnapshotTraffic{Directions: &SnapshotTrafficDirections{BillableTx: SnapshotTrafficDirection{NowBps: 1048576}}}
				m.panelCPU = panelCPUFixture()
				m.selectPageID("panel")
				if stale {
					m.snapAt = topBase.Add(-time.Minute)
				}
				b := tui.New(size[0], size[1])
				renderFresh(m, b)
				frame := b.String()
				if stale && !strings.Contains(frame, "no data") {
					t.Fatalf("%s %v missing stale verdict\n%s", name, size, frame)
				}
				if theme.ASCII {
					for _, r := range frame {
						if r > 127 {
							t.Fatalf("%s %v non-ASCII %q", name, size, r)
						}
					}
				}
			}
		}
	}
}
