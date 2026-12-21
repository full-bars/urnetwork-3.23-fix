package urnettools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/internal/tui"
)

// unifiedFixture builds a deterministic snapshot with Traffic.Directions
// scaled by ratio (Total / Billable), optional Traffic.Packets, and either a
// steadily rising trace or an older distinct peak at sample index 24.
func unifiedFixture(t *testing.T, ratio float64, withPackets, rising bool) *NodeSnapshot {
	t.Helper()
	s := topFlowing(t)
	const n = 60
	const mib = float64(1 << 20)
	bUp, bDn := make([]float64, n), make([]float64, n)
	tUp, tDn := make([]float64, n), make([]float64, n)
	pUp, pDn := make([]float64, n), make([]float64, n)
	for i := 0; i < n; i++ {
		var v float64
		if rising {
			v = (1.0 + float64(i)*0.15) * mib
		} else {
			v = (2.0 + float64((i%7)*3)/10.0) * mib
			if i == 24 {
				v = 9.0 * mib
			}
		}
		bUp[i] = v * 0.25
		bDn[i] = v
		tUp[i] = bUp[i] * ratio
		tDn[i] = bDn[i] * ratio
		pUp[i] = 100 + float64((i*11)%40)
		pDn[i] = 500 + float64((i*37)%160)
	}
	s.Rate.HistorySeq = 1000
	s.Rate.HistoryIntervalSeconds = 1
	s.Rate.HistoryBps = bDn
	s.Traffic.TotalHistoryBps = tDn
	s.Traffic.Directions = &SnapshotTrafficDirections{
		BillableTx: SnapshotTrafficDirection{HistoryBps: bUp, NowBps: bUp[n-1]},
		BillableRx: SnapshotTrafficDirection{HistoryBps: bDn, NowBps: bDn[n-1]},
		TotalTx:    SnapshotTrafficDirection{HistoryBps: tUp, NowBps: tUp[n-1]},
		TotalRx:    SnapshotTrafficDirection{HistoryBps: tDn, NowBps: tDn[n-1]},
	}
	if withPackets {
		s.Traffic.Packets = &SnapshotTrafficPackets{
			BillableTx: SnapshotPacketRate{HistoryPps: pUp, NowPps: pUp[n-1]},
			BillableRx: SnapshotPacketRate{HistoryPps: pDn, NowPps: pDn[n-1]},
		}
	} else {
		s.Traffic.Packets = nil
	}
	return s
}

func renderUnifiedPage(t *testing.T, th tui.Theme, snap *NodeSnapshot, mode, pageID string, w, h int) (*topModel, *tui.Buffer, string) {
	t.Helper()
	clock := &fakeClock{t: topBase.Add(time.Minute)}
	m := newTestModel(th, topProviders(1), clock)
	m.graphMode = mode
	m.apply(0, snap, nil)
	m.page = pageByID(pageID)
	b := tui.New(w, h)
	renderFresh(m, b)
	return m, b, b.String()
}

// Step 1 & 3: packets show in pink with no fill when present, and a visible
// note replaces silence when Traffic.Packets is nil.
func TestTopUnifiedPacketsPresenceAndNote(t *testing.T) {
	th := tui.DefaultTheme()
	_, pktStyle := remotePalette(th)

	for _, page := range []struct {
		id   string
		mode string
	}{
		{"overview", topGraphModeOverlay},
		{"remote", topGraphModeSplit},
		{"billable", topGraphModeSplit},
	} {
		t.Run(page.id+"_with_packets", func(t *testing.T) {
			snap := unifiedFixture(t, 3, true, false)
			_, b, text := renderUnifiedPage(t, th, snap, page.mode, page.id, 120, 40)
			if !strings.Contains(text, "pkt/s") {
				t.Fatalf("%s with packets missing pkt/s:\n%s", page.id, text)
			}
			if strings.Contains(text, "no packet data from this provider") {
				t.Fatalf("%s with packets should not show missing-packet note:\n%s", page.id, text)
			}
			_, pktCells := styleCells(b, pktStyle)
			if pktCells == 0 {
				t.Fatalf("%s with packets drew zero pink packet cells", page.id)
			}
		})
		t.Run(page.id+"_without_packets", func(t *testing.T) {
			snap := unifiedFixture(t, 3, false, false)
			_, b, text := renderUnifiedPage(t, th, snap, page.mode, page.id, 120, 40)
			if strings.Contains(text, "pkt/s") {
				t.Fatalf("%s without packets should not show pkt/s:\n%s", page.id, text)
			}
			if !strings.Contains(text, "no packet data from this provider") {
				t.Fatalf("%s without packets missing visible note:\n%s", page.id, text)
			}
			_, pktCells := styleCells(b, pktStyle)
			if pktCells != 0 {
				t.Fatalf("%s without packets drew %d pink packet cells", page.id, pktCells)
			}
		})
	}

	// Page 6 (Total) never shows packets or the missing-packet note.
	snap := unifiedFixture(t, 3, false, false)
	_, _, totalText := renderUnifiedPage(t, th, snap, topGraphModeSplit, "total", 120, 40)
	if strings.Contains(totalText, "pkt/s") || strings.Contains(totalText, "no packet data") {
		t.Fatalf("total page should not mention packets:\n%s", totalText)
	}
}

// Step 1: demo mode must populate Traffic.Packets so `top --demo` renders the
// pink packet curve and header rates.
func TestTopDemoProvidesPacketRates(t *testing.T) {
	clock := &fakeClock{t: demoAnchor.Add(10 * time.Minute)}
	src := newDemoTopSource(clock.Now)
	snap, err := src.Fetch(demoProvider())
	if err != nil {
		t.Fatalf("demo Fetch: %v", err)
	}
	if snap.Traffic == nil || snap.Traffic.Packets == nil {
		t.Fatal("demo snapshot has nil Traffic.Packets")
	}
	if len(snap.Traffic.Packets.BillableRx.HistoryPps) != demoHistoryLen || len(snap.Traffic.Packets.BillableTx.HistoryPps) != demoHistoryLen {
		t.Fatalf("demo packet history len = %d/%d, want %d", len(snap.Traffic.Packets.BillableRx.HistoryPps), len(snap.Traffic.Packets.BillableTx.HistoryPps), demoHistoryLen)
	}
	if !anyPositive(snap.Traffic.Packets.BillableRx.HistoryPps) || !anyPositive(snap.Traffic.Packets.BillableTx.HistoryPps) {
		t.Fatal("demo packet histories have no positive values")
	}
}

// Step 2 & 4: unified Overview and Page 4 Traffic draw both Billable (bright)
// and Total (dim, same hue) with upload above and download below.
func TestTopUnifiedModeAndPage4Colors(t *testing.T) {
	th := tui.DefaultTheme()
	bytesStyle, pktStyle := remotePalette(th)
	dimStyle := remoteDimStyle(bytesStyle)

	snap := unifiedFixture(t, 3, true, false)
	for _, tc := range []struct {
		name, page, mode string
	}{
		{"overview_unified", "overview", topGraphModeOverlay},
		{"page4_traffic", "remote", topGraphModeSplit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, b, text := renderUnifiedPage(t, th, snap, tc.mode, tc.page, 120, 40)
			for _, want := range []string{"Billable / Total", "B ", "T ", "pkt/s", "▲", "▼"} {
				if !strings.Contains(text, want) {
					t.Fatalf("%s missing %q:\n%s", tc.name, want, text)
				}
			}
			_, brightCells := styleCells(b, bytesStyle)
			_, dimCells := styleCells(b, dimStyle)
			_, pktCells := styleCells(b, pktStyle)
			if brightCells == 0 || dimCells == 0 || pktCells == 0 {
				t.Fatalf("%s style counts: bright=%d dim=%d pkt=%d (want all > 0)", tc.name, brightCells, dimCells, pktCells)
			}
		})
	}
}

// Step 0b: peak labels must never read as a duplicate of the live numbers.
// (a) rising series puts no peak text in or directly under live-value rows,
// (b) a peak equal to the live value draws no text,
// (c) an older distinct peak draws "peak ..." away from live rows and moves
// left by 1 column per step as the clock advances, never right.
func TestTopPeakLabelSuppressionAndScroll(t *testing.T) {
	t.Run("rising_series_no_peak_text", func(t *testing.T) {
		up := make([]float64, 60)
		dn := make([]float64, 60)
		for i := range up {
			up[i] = float64(i+1) * 100 * 1024
			dn[i] = float64(i+1) * 200 * 1024
		}
		c := remoteTestChart(up, dn)
		b := tui.New(80, 14)
		drawRemoteChart(b, c)
		text := b.String()
		if strings.Contains(text, "peak ") {
			t.Fatalf("rising series should not draw peak text:\n%s", text)
		}
		lines := strings.Split(text, "\n")
		if strings.Contains(lines[0], "•") || strings.Contains(lines[1], "•") {
			t.Fatalf("peak marker leaked into live header rows:\n%s", text)
		}
		if !strings.Contains(lines[2], "•") {
			t.Fatalf("rising series should draw marker dot on upPeak row:\n%s", text)
		}
	})

	t.Run("peak_equals_live_draws_no_text", func(t *testing.T) {
		up := remoteFlat(60, 4096)
		dn := remoteFlat(60, 8192)
		c := remoteTestChart(up, dn)
		b := tui.New(80, 14)
		drawRemoteChart(b, c)
		text := b.String()
		if strings.Contains(text, "peak ") {
			t.Fatalf("flat series (peak == live) should not draw peak text:\n%s", text)
		}
		lines := strings.Split(text, "\n")
		if !strings.Contains(lines[2], "•") {
			t.Fatalf("flat series should draw marker dot on upPeak row:\n%s", text)
		}
	})

	t.Run("older_distinct_peak_moves_left_only", func(t *testing.T) {
		up := remoteFlat(60, 1024)
		up[35] = 64 * 1024 // distinct peak, 24s before Newest
		dn := remoteFlat(60, 2048)
		dn[35] = 128 * 1024
		c := remoteTestChart(up, dn)
		const w = 60 // 1 cell = 1 second in a 60s window
		prevCol := w
		movedLeft := 0
		for step := 0; step < 10; step++ {
			c.Now = c.Newest.Add(time.Duration(step) * time.Second)
			b := tui.New(w, 14)
			drawRemoteChart(b, c)
			lines := strings.Split(b.String(), "\n")
			// Live rows 0 and 1 must never hold peak text.
			if strings.Contains(lines[0], "peak ") || strings.Contains(lines[1], "peak ") {
				t.Fatalf("step %d: peak text leaked into live header rows:\n%s", step, b.String())
			}
			col := strings.Index(lines[2], "peak 64.0 KiB/s ▲")
			if col < 0 {
				t.Fatalf("step %d: expected older distinct peak label on row 2:\n%s", step, b.String())
			}
			if col > prevCol {
				t.Fatalf("step %d: peak label stepped RIGHT from %d to %d", step, prevCol, col)
			}
			if step > 0 && col == prevCol-1 {
				movedLeft++
			}
			prevCol = col
		}
		if movedLeft < 5 {
			t.Fatalf("expected peak label to move left by 1 column per step, got %d left steps", movedLeft)
		}
	})

	t.Run("trace_graph_rising_and_flat_suppress_peak_text", func(t *testing.T) {
		rising := make([]float64, 60)
		for i := range rising {
			rising[i] = float64(i+1) * 1024 * 1024
		}
		b := tui.New(70, 10)
		tui.DrawGraph(b, tui.Graph{Samples: rising, Binary: true}, false)
		if strings.Contains(b.String(), "peak ") {
			t.Fatalf("rising tui.Graph should not draw peak text:\n%s", b.String())
		}

		flat := remoteFlat(60, 8*1024*1024)
		b2 := tui.New(70, 10)
		tui.DrawGraph(b2, tui.Graph{Samples: flat, Binary: true}, false)
		if strings.Contains(b2.String(), "peak ") {
			t.Fatalf("flat tui.Graph (peak == live) should not draw peak text:\n%s", b2.String())
		}
	})
}

// Step 0 invariant verified on unified Overview and Page 4 Traffic under
// jittered poll times (0.0s, 1.3s, 2.1s, 3.4s) with 10 frame times between polls.
func TestTopUnifiedAndPage4NeverStepRight(t *testing.T) {
	pollOffsets := []time.Duration{
		0,
		1300 * time.Millisecond,
		2100 * time.Millisecond,
		3400 * time.Millisecond,
	}
	for _, tc := range []struct {
		name, page, mode string
	}{
		{"overview_unified", "overview", topGraphModeOverlay},
		{"page4_traffic", "remote", topGraphModeSplit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := &fakeClock{t: topBase}
			m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
			m.graphMode = tc.mode
			m.page = pageByID(tc.page)

			baseHist := make([]float64, 60)
			for i := range baseHist {
				baseHist[i] = 1024 * 1024
			}
			// Put a tall isolated spike at index 35 (24s before initial Newest).
			spikeIdx := 35
			baseHist[spikeIdx] = 50 * 1024 * 1024

			prevCol := 1000
			for pIdx, off := range pollOffsets {
				clock.t = topBase.Add(off)
				hist := make([]float64, 60)
				copy(hist, baseHist)
				// Shift history by pIdx seconds as polls advance.
				if pIdx > 0 {
					copy(hist, baseHist[pIdx:])
					for k := 60 - pIdx; k < 60; k++ {
						hist[k] = 1024 * 1024
					}
				}
				snap := unifiedFixture(t, 3, true, false)
				snap.Rate.HistorySeq = uint64(100 + pIdx)
				snap.Traffic.Directions.BillableTx.HistoryBps = hist
				snap.Traffic.Directions.BillableRx.HistoryBps = hist
				snap.Traffic.Directions.TotalTx.HistoryBps = hist
				snap.Traffic.Directions.TotalRx.HistoryBps = hist
				m.apply(0, snap, nil)

				nextOff := off + time.Second
				if pIdx+1 < len(pollOffsets) {
					nextOff = pollOffsets[pIdx+1]
				}
				step := (nextOff - off) / 10
				for f := 0; f < 10; f++ {
					clock.t = topBase.Add(off + time.Duration(f)*step)
					b := tui.New(120, 30)
					renderFresh(m, b)
					for _, line := range strings.Split(b.String(), "\n") {
						if idx := strings.Index(line, "peak "); idx >= 0 {
							if idx > prevCol {
								t.Fatalf("poll %d frame %d: peak label stepped RIGHT from %d to %d", pIdx, f, prevCol, idx)
							}
							prevCol = idx
							break
						}
					}
				}
			}
		})
	}
}

// Step 5: golden frames for unified mirrored mode and Page 4 Traffic.
func TestTopUnifiedGoldenFrames(t *testing.T) {
	def := tui.DefaultTheme()
	mono := tui.MonoTheme()
	cases := []struct {
		name        string
		ratio       float64
		withPackets bool
		theme       tui.Theme
		mode        string
		page        string
		w, h        int
	}{
		{"unified_3x_pkts_80x24", 3, true, def, topGraphModeOverlay, "overview", 80, 24},
		{"unified_3x_pkts_200x40", 3, true, def, topGraphModeOverlay, "overview", 200, 40},
		{"unified_30x_pkts_80x24", 30, true, def, topGraphModeOverlay, "overview", 80, 24},
		{"unified_30x_pkts_200x40", 30, true, def, topGraphModeOverlay, "overview", 200, 40},
		{"unified_3x_nopkts_80x24", 3, false, def, topGraphModeOverlay, "overview", 80, 24},
		{"unified_3x_mono_80x24", 3, true, mono, topGraphModeOverlay, "overview", 80, 24},
		{"page4_3x_pkts_80x24", 3, true, def, topGraphModeSplit, "remote", 80, 24},
		{"page4_3x_pkts_200x40", 3, true, def, topGraphModeSplit, "remote", 200, 40},
		{"page4_3x_nopkts_80x24", 3, false, def, topGraphModeSplit, "remote", 80, 24},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			snap := unifiedFixture(t, tc.ratio, tc.withPackets, false)
			_, _, got := renderUnifiedPage(t, tc.theme, snap, tc.mode, tc.page, tc.w, tc.h)
			assertGolden(t, "top_unified_"+tc.name, got)
		})
	}
}

// Step 5 & 0b: write after evidence text frames into URTOP_UNIFIED_DUMP_DIR.
func TestTopUnifiedDumpEvidence(t *testing.T) {
	dir := os.Getenv("URTOP_UNIFIED_DUMP_DIR")
	if dir == "" {
		t.Skip("set URTOP_UNIFIED_DUMP_DIR to write evidence frames")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	def := tui.DefaultTheme()
	sizes := []struct {
		label string
		w, h  int
	}{{"80x24", 80, 24}, {"200x40", 200, 40}}

	// After frames matching the before frames (Step 0b + Page 4 + Page 5).
	for _, sz := range sizes {
		for _, tc := range []struct {
			label, page, mode string
			ratio             float64
			pkts, rising      bool
		}{
			{"after_page1_overview_split_rising", "overview", topGraphModeSplit, 3, false, true},
			{"after_page1_overview_unified_3x_pkts", "overview", topGraphModeOverlay, 3, true, false},
			{"after_page1_overview_unified_3x_nopkts", "overview", topGraphModeOverlay, 3, false, false},
			{"after_page1_overview_unified_30x_pkts", "overview", topGraphModeOverlay, 30, true, false},
			{"after_page1_overview_unified_30x_nopkts", "overview", topGraphModeOverlay, 30, false, false},
			{"after_page4_traffic_3x_pkts", "remote", topGraphModeSplit, 3, true, false},
			{"after_page4_traffic_3x_nopkts", "remote", topGraphModeSplit, 3, false, false},
			{"after_page4_traffic_30x_pkts", "remote", topGraphModeSplit, 30, true, false},
			{"after_page5_billable_pkts", "billable", topGraphModeSplit, 3, true, false},
			{"after_page5_billable_nopkts", "billable", topGraphModeSplit, 3, false, false},
		} {
			snap := unifiedFixture(t, tc.ratio, tc.pkts, tc.rising)
			_, _, got := renderUnifiedPage(t, def, snap, tc.mode, tc.page, sz.w, sz.h)
			name := tc.label + "_" + sz.label + ".txt"
			if err := os.WriteFile(filepath.Join(dir, name), []byte(got), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
}
