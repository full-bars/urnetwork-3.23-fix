package urnettools

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/internal/tui"
	"github.com/urnetwork/connect/internal/tui/tcellui"
)

func scanViewModel(t *testing.T) *topModel {
	t.Helper()
	m := topHeatGridModel(t, tui.DefaultTheme(), 40)
	m.snap.Proxies.Scan = &SnapshotProxyScan{Running: true, Started: topBase, Checked: 10, Total: 40}
	return m
}

func frameOf(m *topModel, w, h int) string {
	b := tui.New(w, h)
	m.render(b)
	return b.String()
}

func TestScanViewFillsTheScreen(t *testing.T) {
	m := scanViewModel(t)
	before := m.settings()
	got := frameOf(m, 100, 30)
	want := tui.New(100, 30)
	m.drawSonar(want, m.snap.Proxies.Scan)
	if got != want.String() {
		t.Fatalf("the scan view does not fill the screen:\n%s", got)
	}
	if len(m.regions) != 0 || m.pageKeysActive() {
		t.Fatalf("the hidden dashboard still takes input: regions=%d", len(m.regions))
	}
	if !m.wantMotionTick(m.now()) {
		t.Fatal("no redraw tick for the scan view")
	}
	if m.settings().ProxyHeatmapStyle != before.ProxyHeatmapStyle {
		t.Fatal("the saved style changed")
	}
	m.snap.Proxies.Scan.Running = false
	if frameOf(m, 100, 30); len(m.regions) == 0 {
		t.Fatal("the dashboard did not come back after the scan")
	}
}

func TestScanViewEscHidesOnlyThisScan(t *testing.T) {
	m := scanViewModel(t)
	frameOf(m, 100, 30)
	if eff := pressSpecial(m, tcellui.KeyEsc); eff != topNone || m.quit {
		t.Fatal("Esc must leave the scan view without quitting")
	}
	if frameOf(m, 100, 30); len(m.regions) == 0 || !m.snap.Proxies.Scan.Running {
		t.Fatal("Esc must bring the dashboard back and leave the scan running")
	}
	next := *m.snap.Proxies.Scan
	next.Started = topBase.Add(1)
	m.snap.Proxies.Scan = &next
	if frameOf(m, 100, 30); len(m.regions) != 0 {
		t.Fatal("the next scan must show its view")
	}
}

func TestScanViewKeysAndOverlays(t *testing.T) {
	for _, ev := range []tcellui.Event{{Kind: tcellui.EventRune, Rune: 'q'}, {Kind: tcellui.EventKey, Key: tcellui.KeyCtrlC}} {
		m := scanViewModel(t)
		frameOf(m, 100, 30)
		if m.handle(ev) != topQuit {
			t.Fatalf("%+v must quit", ev)
		}
	}
	m := scanViewModel(t)
	pressKey(m, 'm')
	if got := frameOf(m, 100, 30); !strings.Contains(got, "Capability scan") {
		t.Fatalf("the menu is not drawn over the scan view:\n%s", got)
	}
}

func TestScanViewLeavesSmallAndDisconnectedScreens(t *testing.T) {
	m := scanViewModel(t)
	if frameOf(m, 60, 16); m.scanViewShown {
		t.Fatal("a small terminal must keep the compact view")
	}
	m.lost(m.now(), errors.New("gone"))
	if frameOf(m, 100, 30); m.scanViewShown {
		t.Fatal("a stale scan must not cover a disconnected dashboard")
	}
}

func TestScanRefreshesPerProxyResultsSooner(t *testing.T) {
	m := scanViewModel(t)
	m.proxyLayerFetch = false // the fixture has one pending
	m.proxyDetailAt = m.now()
	if m.wantProxyDetail(m.now().Add(4 * time.Second)) {
		t.Fatal("the fetch must stay rate limited")
	}
	if !m.wantProxyDetail(m.now().Add(5 * time.Second)) {
		t.Fatal("a running scan must refresh the results after 5 seconds")
	}
}

func TestScanViewCountIsBrightAndRingsAreFaint(t *testing.T) {
	m := scanViewModel(t)
	b := tui.New(100, 30)
	m.drawSonar(b, m.snap.Proxies.Scan)
	var count, ring bool
	for y := 0; y < 30; y++ {
		for x := 0; x < 100; x++ {
			c := b.Cell(x, y)
			if c.Rune == '/' && c.Style == (tui.Style{}) {
				count = true
			}
			if c.Rune == '·' && c.Style == m.theme.Dim.With(tui.AttrDim) {
				ring = true
			}
		}
	}
	if !count || !ring {
		t.Fatalf("count bright=%v rings faint=%v", count, ring)
	}
}
