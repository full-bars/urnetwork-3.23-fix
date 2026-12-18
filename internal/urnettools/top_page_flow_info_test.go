package urnettools

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/internal/tui"
)

// flowSetRates gives the model a billable and a total history at fixed rates.
func flowSetRates(m *topModel, out, back float64) {
	hist := func(v float64) []float64 { return []float64{v, v, v, v, v} }
	if m.snap.Traffic == nil {
		m.snap.Traffic = &SnapshotTraffic{}
	}
	m.snap.Traffic.Directions = &SnapshotTrafficDirections{
		BillableTx: SnapshotTrafficDirection{NowBps: out, HistoryBps: hist(out)},
		BillableRx: SnapshotTrafficDirection{NowBps: back, HistoryBps: hist(back)},
		TotalTx:    SnapshotTrafficDirection{NowBps: out, HistoryBps: hist(out)},
		TotalRx:    SnapshotTrafficDirection{NowBps: back, HistoryBps: hist(back)},
	}
}

// flowFrame renders the Lanes page at the given size.
func flowFrame(t *testing.T, w, h int, ascii bool, cpu *panelCPUWindow, carriers int) string {
	t.Helper()
	m, b, _ := pageModel(t, w, h)
	if ascii {
		m.theme = tui.MonoTheme()
	}
	flowSetRates(m, 2<<20, 6<<20)
	m.panelCPU = cpu
	m.extender = flowCarrierFixture(carriers)
	m.transportsHistory.push(int64(time.Second), &LiveTransports{H1WebSocket: &LiveTransport{BytesRx: 100, BytesTx: 200}, H3: &LiveTransport{BytesRx: 300, BytesTx: 400}})
	m.transportsHistory.push(int64(2*time.Second), &LiveTransports{H1WebSocket: &LiveTransport{BytesRx: 1124, BytesTx: 2248}, H3: &LiveTransport{BytesRx: 3372, BytesTx: 4496}})
	m.selectPageID("flow")
	renderFresh(m, b)
	return b.String()
}

func TestFlowInfoBlocksWide(t *testing.T) {
	for _, ascii := range []bool{false, true} {
		text := flowFrame(t, 120, 40, ascii, panelCPUFixture(), 4)
		for _, want := range []string{
			"Link to URnetwork", "H1  1.0 KiB/s / 2.0 KiB/s", "H3  3.0 KiB/s / 4.0 KiB/s", "in / out, control not split yet",
			"All counted sockets", "RX ", "Coverage incomplete", "What the host spends CPU on", "280 samples, 0 s old",
			"H3", "Proxy dial", "Contracts", "GC", "Idle", "Other", "How to read the lanes", "higher rate",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("ascii=%v missing %q:\n%s", ascii, want, text)
			}
		}
	}
}

func TestFlowCPUStates(t *testing.T) {
	for _, tc := range []struct {
		state, want string
	}{{"ok", "280 samples"}, {"warming", "Collecting"}, {"busy", "Profiler busy"}, {"unavailable", "Unavailable on this provider"}} {
		for _, size := range [][2]int{{120, 40}, {80, 24}} {
			for _, ascii := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s_%dx%d_ascii%v", tc.state, size[0], size[1], ascii), func(t *testing.T) {
					cpu := panelCPUFixture()
					cpu.State = tc.state
					text := flowFrame(t, size[0], size[1], ascii, cpu, 2)
					if size[0] == 80 && tc.state == "ok" {
						tc.want = "CPU  H3 25%"
					}
					if !strings.Contains(text, tc.want) {
						t.Errorf("missing %q:\n%s", tc.want, text)
					}
					if tc.state != "ok" && strings.Contains(text, "samples") {
						t.Errorf("a %s window must not show samples:\n%s", tc.state, text)
					}
				})
			}
		}
	}
	if text := flowFrame(t, 120, 40, false, nil, 0); !strings.Contains(text, "Unavailable on this provider") {
		t.Errorf("no window must read unavailable:\n%s", text)
	}
}

func TestFlowCompactLayout(t *testing.T) {
	for _, ascii := range []bool{false, true} {
		text := flowFrame(t, 80, 24, ascii, panelCPUFixture(), 3)
		for _, want := range []string{
			"URNETWORK", "THIS HOST", "THE INTERNET", "OUT ", "BACK ", "paid", "balanced", "mostly", "CLIENTS (filtered)", "EXT IN ",
			"CPU  H3 25%", "Link H3 3.0 KiB/s / 4.0 KiB/s", "Coverage incomplete", "OUT = request leaving for a website. BACK = reply to the user.",
		} {
			if want == "balanced" || want == "mostly" {
				if !strings.Contains(text, "balanced") && !strings.Contains(text, "mostly") && !strings.Contains(text, "no data") {
					t.Errorf("ascii=%v no verdict:\n%s", ascii, text)
				}
				continue
			}
			if !strings.Contains(text, want) {
				t.Errorf("ascii=%v missing %q:\n%s", ascii, want, text)
			}
		}
		if strings.Contains(text, "What the host spends CPU on") {
			t.Errorf("the narrow page has one CPU line only:\n%s", text)
		}
	}
}

// A wide terminal that is too short for the wide layout gets the compact one,
// so no info row falls outside the buffer.
func TestFlowWideNeedsHeight(t *testing.T) {
	short := flowFrame(t, 120, 24, false, panelCPUFixture(), 4)
	if strings.Contains(short, "What the host spends CPU on") || !strings.Contains(short, "Link H3 ") {
		t.Errorf("120x24 with four carriers is not compact:\n%s", short)
	}
	tall := flowFrame(t, 120, 40, false, panelCPUFixture(), 4)
	if !strings.Contains(tall, "What the host spends CPU on") || !strings.Contains(tall, "How to read the lanes") {
		t.Errorf("120x40 with four carriers is not wide:\n%s", tall)
	}
	m, _, _ := pageModel(t, 120, 40)
	m.extender = flowCarrierFixture(4)
	if got := m.flowWideHeight(); got != 35 {
		t.Errorf("wide height with four carriers = %d, want 35", got)
	}
	m.extender = flowCarrierFixture(0)
	if got := m.flowWideHeight(); got != 30 {
		t.Errorf("wide height with no carriers = %d, want 30", got)
	}
}

// At the smallest height that picks the wide layout, the CPU list ends above
// the host box's bottom border. The last subsystem row (Other) is followed by
// the border row, with and without carrier pairs.
func TestFlowWideKeepsTheHostBorderBelowTheCPUList(t *testing.T) {
	for _, carriers := range []int{0, 1, 4} {
		wide := 0
		for h := 20; h <= 50; h++ {
			text := flowFrame(t, 120, h, false, panelCPUFixture(), carriers)
			if !strings.Contains(text, "What the host spends CPU on") {
				continue
			}
			wide++
			rows := strings.Split(text, "\n")
			last := -1
			for i, row := range rows {
				if strings.Contains(row, " Other ") {
					last = i
				}
			}
			if last < 0 || last+1 >= len(rows) || strings.Contains(rows[last], "╰") || !strings.Contains(rows[last+1], "╰") {
				t.Errorf("carriers=%d height=%d: the last CPU row does not sit above the host border:\n%s", carriers, h, text)
			}
			break
		}
		if wide == 0 {
			t.Errorf("carriers=%d: no height gave the wide layout", carriers)
		}
	}
}

// The H1 rate adds H1WebSocket and H1Plus, as the Gauges page does. A transport
// with a missing counter or a reset counter adds nothing, and H1 shows "-" only
// when neither has a rate.
func TestFlowH1RateCountsBothCarriers(t *testing.T) {
	tr := func(rx, tx uint64) *LiveTransport { return &LiveTransport{BytesRx: rx, BytesTx: tx} }
	cases := []struct {
		name         string
		a, b         *LiveTransports
		wantRX, want string
	}{
		{"plus only", &LiveTransports{H1Plus: tr(0, 0)}, &LiveTransports{H1Plus: tr(2048, 4096)}, "2.0 KiB/s", "4.0 KiB/s"},
		{"both", &LiveTransports{H1WebSocket: tr(1024, 1024), H1Plus: tr(0, 0)}, &LiveTransports{H1WebSocket: tr(2048, 3072), H1Plus: tr(1024, 1024)}, "2.0 KiB/s", "3.0 KiB/s"},
		{"plus counter reset", &LiveTransports{H1WebSocket: tr(0, 0), H1Plus: tr(5000, 5000)}, &LiveTransports{H1WebSocket: tr(1024, 1024), H1Plus: tr(10, 10)}, "1.0 KiB/s", "1.0 KiB/s"},
		{"plus missing", &LiveTransports{H1WebSocket: tr(0, 0)}, &LiveTransports{H1WebSocket: tr(1024, 2048)}, "1.0 KiB/s", "2.0 KiB/s"},
		{"neither", &LiveTransports{}, &LiveTransports{}, "-", "-"},
		{"both reset", &LiveTransports{H1WebSocket: tr(9, 9), H1Plus: tr(9, 9)}, &LiveTransports{H1WebSocket: tr(1, 1), H1Plus: tr(1, 1)}, "-", "-"},
	}
	for _, c := range cases {
		m, _, _ := pageModel(t, 120, 40)
		m.transportsHistory.push(int64(time.Second), c.a)
		m.transportsHistory.push(int64(2*time.Second), c.b)
		rx, tx, _, _ := m.flowPlatformRates()
		if rx != c.wantRX || tx != c.want {
			t.Errorf("%s: H1 %s / %s, want %s / %s", c.name, rx, tx, c.wantRX, c.want)
		}
	}
}

func TestFlowWrap(t *testing.T) {
	for _, line := range flowWrap("Dots move with traffic. Faster and denser dots mean a higher rate.", 20) {
		if len(line) > 20 {
			t.Errorf("line %q is too wide", line)
		}
	}
	if got := flowWrap("a b", 2); got != nil {
		t.Errorf("tiny width = %v", got)
	}
}
