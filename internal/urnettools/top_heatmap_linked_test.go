package urnettools

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/internal/tui"
	"github.com/urnetwork/connect/internal/tui/tcellui"
)

// linkedMapsOwnerFixture builds a deterministic model shaped like the owner's
// ~4450-proxy production node: 4214 up + 13 degraded (4227 online), 11
// connecting, 212 dead, 103 IPv6 yes (1 UDP6 ok, 102 UDP6 unchecked), 29 IPv6
// no, 4084 unknown, 11 not probed, UDP 3655 ok, 541 no UDP (523 no_relay + 18
// mismatch), 30 unknown, 1 unchecked (plus direct index 0).
func linkedMapsOwnerFixture(t *testing.T, th tui.Theme) *topModel {
	t.Helper()
	clock := &fakeClock{t: topBase}
	m := newTestModel(th, topProviders(1), clock)
	m.colorDepth = tui.DepthTrue
	snap := topFlowing(t)
	snap.Proxies = SnapshotProxies{
		Up:         4214,
		Degraded:   13,
		Connecting: 11,
		Dead:       212,
		UDP: &SnapshotProxyUDP{
			OK:        3655,
			NoRelay:   523,
			Mismatch:  18,
			Unknown:   30,
			Unchecked: 1,
		},
		IPv6: &SnapshotProxyIPv6{
			Yes:        103,
			No:         29,
			Unknown:    4084,
			NotProbed:  11,
			UDPYes:     1,
			UDPNo:      0,
			UDPUnknown: 102,
		},
	}
	m.apply(0, snap, nil)

	const totalPool = 4450 // 4214 up + 13 degraded + 11 connecting + 212 dead
	cells := make([]proxyCell, 0, totalPool+1)
	cells = append(cells, proxyCell{index: 0, state: connect.ProxyCellUp, bucket: 4, clients: 8})
	detail := make(map[int]ProxyCellDetail, totalPool+1)
	detail[0] = ProxyCellDetail{Index: 0, State: connect.ProxyCellUp, UDP: "direct", Clients: 8}

	// Place states deterministically across indices 1..4450 so dead, connecting,
	// degraded, IPv6 yes/no and UDP failures appear across multiple groups.
	deadLeft := 212
	connLeft := 11
	degLeft := 13
	v6YesLeft := 103
	v6NoLeft := 29
	v6NotProbedLeft := 11
	udpNoRelayLeft := 540
	udpMismatchLeft := 18
	udpUnkLeft := 30
	udpUnchLeft := 1
	udp6Done := false

	for i := 1; i <= totalPool; i++ {
		state := uint8(connect.ProxyCellUp)
		bucket := uint8((i*7 + 1) % 7)
		clients := uint8(1 + i%5)
		switch {
		case deadLeft > 0 && i%21 == 3:
			state = connect.ProxyCellDead
			bucket, clients = 0, 0
			deadLeft--
		case connLeft > 0 && i%397 == 17:
			state = connect.ProxyCellConnecting
			bucket, clients = 0, 0
			connLeft--
		case degLeft > 0 && i%331 == 29:
			state = connect.ProxyCellDegraded
			bucket = 1
			degLeft--
		}
		cells = append(cells, proxyCell{index: i, state: state, bucket: bucket, clients: clients})

		rec := ProxyCellDetail{
			Index:      i,
			Addr:       fmt.Sprintf("198.51.100.%d:%d", (i%250)+1, 10000+(i%1000)),
			State:      state,
			Clients:    int64(clients),
			AgeSeconds: int64(7200 + i*10),
		}
		if state == connect.ProxyCellUp || state == connect.ProxyCellDegraded {
			// Assign IPv6 verdicts: put the sole UDP6 pass in index 1 (group [0,0]).
			switch {
			case !udp6Done:
				rec.IPv6 = "yes"
				rec.IPv6UDP = "yes"
				rec.IPv6Exit = "2001:db8::1"
				udp6Done = true
				v6YesLeft--
			case v6YesLeft > 0 && i%41 == 5:
				rec.IPv6 = "yes"
				rec.IPv6UDP = "unknown"
				rec.IPv6Exit = fmt.Sprintf("2001:db8::%x", i)
				v6YesLeft--
			case v6NoLeft > 0 && i%149 == 11:
				rec.IPv6 = "no"
				v6NoLeft--
			case v6NotProbedLeft > 0 && i%389 == 19:
				rec.IPv6 = ""
				v6NotProbedLeft--
			default:
				rec.IPv6 = "unknown"
			}

			// Assign general UDP verdicts.
			switch {
			case udpUnchLeft > 0 && i == 2500:
				rec.UDP = "unchecked"
				udpUnchLeft--
			case udpMismatchLeft > 0 && i%233 == 13:
				rec.UDP = "mismatch"
				udpMismatchLeft--
			case udpUnkLeft > 0 && i%139 == 7:
				rec.UDP = "unknown"
				udpUnkLeft--
			case udpNoRelayLeft > 0 && i%8 == 2:
				rec.UDP = "no_relay"
				udpNoRelayLeft--
			default:
				rec.UDP = "ok"
			}
		}
		detail[i] = rec
	}

	m.applyProxyCells(0, cells, nil)
	m.applyProxyCellDetail(0, detail, nil)
	m.proxyHeatmapLinked = true
	return m
}

// At 60 columns three side-by-side maps get 19 columns each; the short
// legends must wrap instead of being truncated so every glyph stays explained.
func TestHeatmapLinked60ColLegendsFit(t *testing.T) {
	m := linkedMapsOwnerFixture(t, tui.DefaultTheme())
	buf := tui.New(60, 6)
	m.drawProxyLinkedMaps(buf)
	out := buf.String()
	for _, want := range []string{
		"* udp6 ! udp6 fail", "6 yes - no",
		"1-9 fail * v6", "! udp6 fail ? unk",
		"1-9 dead !drop", "oconn +up p park",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("60-col linked legends missing %q:\n%s", want, out)
		}
	}
	for i, line := range strings.Split(out, "\n") {
		if w := tui.StringWidth(line); w > 60 {
			t.Fatalf("row %d is %d cells in 60 columns", i, w)
		}
	}
}

// At a popup height of five rows the compact summary still shows the UDP
// counts (the disclaimer is the only line that cannot fit).
func TestHeatmapLinkedCompactPopupFiveRowsKeepsUDP(t *testing.T) {
	m := linkedMapsOwnerFixture(t, tui.DefaultTheme())
	base := tui.New(60, 5)
	m.drawProxyLinkedMaps(base)
	m.proxyPopup = true
	m.proxyLinkedCurX, m.proxyLinkedCurY = 0, 0
	m.proxyPopupRect = tui.Rect{W: 60, H: 5}
	buf := tui.New(60, 5)
	m.drawLinkedProxyPopup(buf)
	out := buf.String()
	for _, want := range []string{"G[0,0]", "v6:", "udp:"} {
		if !strings.Contains(out, want) {
			t.Errorf("five-row compact popup missing %q:\n%s", want, out)
		}
	}
}

// A dense pool in a 60x6 linked pane keeps the popup summary complete: compact
// lines still name health, IPv6, UDP counts and the identity disclaimer.
func TestHeatmapLinkedDensePopupCompactFitsHeight(t *testing.T) {
	m := linkedMapsOwnerFixture(t, tui.DefaultTheme())
	base := tui.New(60, 6)
	m.drawProxyLinkedMaps(base)
	m.proxyPopup = true
	m.proxyLinkedCurX, m.proxyLinkedCurY = 0, 0
	m.proxyPopupRect = tui.Rect{W: 60, H: 6}
	buf := tui.New(60, 6)
	m.drawLinkedProxyPopup(buf)
	out := buf.String()
	for _, want := range []string{"G[0,0]", "H:", "v6:", "udp:", "Shared location does not prove shared identity."} {
		if !strings.Contains(out, want) {
			t.Errorf("compact 60x6 popup missing %q:\n%s", want, out)
		}
	}
	for i, line := range strings.Split(out, "\n") {
		if w := tui.StringWidth(line); w > 60 {
			t.Fatalf("compact popup row %d is %d cells in 60 columns", i, w)
		}
	}
}

func TestHeatmapLinkedMapsGolden140x40(t *testing.T) {
	m := linkedMapsOwnerFixture(t, tui.DefaultTheme())
	got, _ := showOnSim(t, m, 140, 40)
	assertGolden(t, "top_proxy_linked_140x40", got)
	for i, line := range strings.Split(strings.TrimRight(got, "\n"), "\n") {
		if w := tui.StringWidth(line); w > 140 {
			t.Fatalf("row %d is %d cells in a 140 wide screen", i, w)
		}
	}
	for _, want := range []string{"Proxies [Linked]", "HEALTH", "IPv6", "UDP", "Cov v6:", "132/4227", "4084 unk", "11 unp", "[0,0] #1..#"} {
		if !strings.Contains(got, want) {
			t.Errorf("140x40 linked render missing %q", want)
		}
	}
}

func TestHeatmapLinkedMapsGolden80x24(t *testing.T) {
	m := linkedMapsOwnerFixture(t, tui.DefaultTheme())
	got, _ := showOnSim(t, m, 80, 24)
	assertGolden(t, "top_proxy_linked_80x24", got)
	for i, line := range strings.Split(strings.TrimRight(got, "\n"), "\n") {
		if w := tui.StringWidth(line); w > 80 {
			t.Fatalf("row %d is %d cells in an 80 wide screen", i, w)
		}
	}
	for _, want := range []string{"Proxies [Linked]", "Narrow stacked", "HEALTH", "IPv6", "UDP", "v6:132/4227 (3.1%) 4084u 11np", "UDP cov: 4196/4227 (99%) 30 unk 1 unch"} {
		if !strings.Contains(got, want) {
			t.Errorf("80x24 linked render missing %q", want)
		}
	}
}

func TestHeatmapLinkedNarrowShortFallbackToSingleMap(t *testing.T) {
	m := linkedMapsOwnerFixture(t, tui.DefaultTheme())
	buf := tui.New(48, 8) // too narrow for 3 side-by-side AND too short for 3 stacked
	m.drawProxyLinkedMaps(buf)
	out := buf.String()
	if !strings.Contains(out, "Narrow pane") || !strings.Contains(out, "single map") {
		t.Fatalf("expected narrow single-map fallback note, got:\n%s", out)
	}
	if len(m.proxyLinkedState.panes) != 0 {
		t.Fatalf("expected empty linked panes in single-map fallback, got %d", len(m.proxyLinkedState.panes))
	}
}

func TestHeatmapLinkedNarrowPopupWrapsAndRenderClearsStaleState(t *testing.T) {
	m := linkedMapsOwnerFixture(t, tui.DefaultTheme())
	buf := tui.New(80, 24)
	m.render(buf)
	if len(m.proxyLinkedState.panes) != 3 {
		t.Fatalf("expected 3 stacked panes at 80x24, got %d", len(m.proxyLinkedState.panes))
	}
	// Open popup at 80x24: IPv6 summary must wrap so no/unk/unp stay visible.
	m.handle(tcellui.Event{Kind: tcellui.EventKey, Key: tcellui.KeyEnter})
	buf = tui.New(80, 24)
	m.render(buf)
	popOut := buf.String()
	for _, want := range []string{"Group [0,0]", "Health:", "IPv6:", "no,", "unk,", "unp", "UDP:"} {
		if !strings.Contains(popOut, want) {
			t.Errorf("80x24 linked popup missing %q:\n%s", want, popOut)
		}
	}

	// Render a compact screen (< topMin): stale linked panes must be cleared so
	// a mouse click on an old pane coordinate does not open a linked popup.
	oldPane := m.proxyLinkedState.panes[0]
	clickX := m.proxyPopupRect.X + oldPane.rect.X
	clickY := m.proxyPopupRect.Y + oldPane.rect.Y
	m.proxyPopup = false
	small := tui.New(50, 12)
	m.render(small)
	if len(m.proxyLinkedState.panes) != 0 {
		t.Fatalf("expected render in compact mode to clear proxyLinkedState, got %d panes", len(m.proxyLinkedState.panes))
	}
	m.handle(tcellui.Event{Kind: tcellui.EventMouse, Action: tcellui.MousePress, Button: tcellui.MouseLeft, X: clickX, Y: clickY})
	if m.proxyPopup {
		t.Fatalf("click after compact render must not open stale linked popup")
	}
}

func TestHeatmapLinkedCursorKeyboardAndMouse(t *testing.T) {
	m := linkedMapsOwnerFixture(t, tui.DefaultTheme())
	buf := tui.New(140, 40)
	m.render(buf)

	if len(m.proxyLinkedState.panes) != 3 {
		t.Fatalf("expected 3 linked panes at 140x40, got %d", len(m.proxyLinkedState.panes))
	}
	if m.proxyLinkedCurX != 0 || m.proxyLinkedCurY != 0 {
		t.Fatalf("expected initial cursor (0,0), got (%d,%d)", m.proxyLinkedCurX, m.proxyLinkedCurY)
	}

	// Move cursor with keyboard arrows: Right, Right, Down.
	m.handle(tcellui.Event{Kind: tcellui.EventKey, Key: tcellui.KeyRight})
	m.handle(tcellui.Event{Kind: tcellui.EventKey, Key: tcellui.KeyRight})
	m.handle(tcellui.Event{Kind: tcellui.EventKey, Key: tcellui.KeyDown})
	if m.proxyLinkedCurX != 2 || m.proxyLinkedCurY != 1 {
		t.Fatalf("after Right,Right,Down expected (2,1), got (%d,%d)", m.proxyLinkedCurX, m.proxyLinkedCurY)
	}
	buf = tui.New(140, 40)
	m.render(buf)
	// Verify all three panes highlight the exact same cursor position (2,1).
	for _, pane := range m.proxyLinkedState.panes {
		sx := m.proxyPopupRect.X + pane.rect.X + 2
		sy := m.proxyPopupRect.Y + pane.rect.Y + 1
		cell := buf.Cell(sx, sy)
		if cell.Style.Attrs&tui.AttrReverse == 0 {
			t.Errorf("pane %d cursor cell (%d,%d) missing reverse highlight", pane.kind, sx, sy)
		}
	}
	if !strings.Contains(buf.String(), "[2,1] #") {
		t.Errorf("detail line did not update to [2,1]")
	}

	// Mouse hover over the UDP pane (pane 2) at local cell (4, 2) must move the
	// linked cursor for ALL three panes to (4, 2).
	udpPane := m.proxyLinkedState.panes[2]
	hoverX := m.proxyPopupRect.X + udpPane.rect.X + 4
	hoverY := m.proxyPopupRect.Y + udpPane.rect.Y + 2
	beforeSig := m.hoverSignature()
	m.handle(tcellui.Event{Kind: tcellui.EventMouse, Action: tcellui.MouseMove, X: hoverX, Y: hoverY})
	if m.proxyLinkedCurX != 4 || m.proxyLinkedCurY != 2 {
		t.Fatalf("mouse hover on UDP pane expected cursor (4,2), got (%d,%d)", m.proxyLinkedCurX, m.proxyLinkedCurY)
	}
	if m.hoverSignature() == beforeSig {
		t.Errorf("hoverSignature did not change after moving linked cursor by mouse")
	}

	// Enter opens the linked group popup with exact counts, ID range and
	// identity disclaimer.
	m.handle(tcellui.Event{Kind: tcellui.EventKey, Key: tcellui.KeyEnter})
	if !m.proxyPopup {
		t.Fatalf("Enter should open linked group popup")
	}
	buf = tui.New(140, 40)
	m.render(buf)
	popOut := buf.String()
	for _, want := range []string{"Group [4,2]", "Health:", "IPv6:", "UDP:", "Shared location does not prove shared identity."} {
		if !strings.Contains(popOut, want) {
			t.Errorf("linked popup missing %q", want)
		}
	}

	// First Esc closes popup without leaving linked mode.
	if eff := m.handle(tcellui.Event{Kind: tcellui.EventKey, Key: tcellui.KeyEsc}); eff != topNone {
		t.Fatalf("first Esc should close popup only, got effect %v", eff)
	}
	if m.proxyPopup || !m.proxyHeatmapLinked {
		t.Fatalf("after first Esc: popup=%v linked=%v, want false/true", m.proxyPopup, m.proxyHeatmapLinked)
	}
	// Second Esc exits linked mode without quitting.
	if eff := m.handle(tcellui.Event{Kind: tcellui.EventKey, Key: tcellui.KeyEsc}); eff != topNone {
		t.Fatalf("second Esc should exit linked mode, got effect %v", eff)
	}
	if m.proxyHeatmapLinked {
		t.Fatalf("second Esc did not exit linked mode")
	}
}

func TestHeatmapLinkedDigitSaturationAt9(t *testing.T) {
	cases := []struct {
		n    int
		want rune
	}{
		{0, '0'}, {1, '1'}, {5, '5'}, {8, '8'}, {9, '9'}, {10, '9'}, {42, '9'},
	}
	for _, tc := range cases {
		if got := linkedCountDigit(tc.n); got != tc.want {
			t.Errorf("linkedCountDigit(%d) = %q, want %q", tc.n, got, tc.want)
		}
	}

	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	m.colorDepth = tui.DepthTrue
	snap := topFlowing(t)
	snap.Proxies = SnapshotProxies{
		Up:   15,
		Dead: 12,
		UDP:  &SnapshotProxyUDP{OK: 0, NoRelay: 15},
		IPv6: &SnapshotProxyIPv6{Unknown: 15},
	}
	m.apply(0, snap, nil)

	// Put 12 dead + 15 up/no_relay in a small grid where all 27 land in 1 cell
	// or a few cells; use 270 proxies so group [0,0] has >=12 dead and >=15 fail.
	cells := make([]proxyCell, 0, 27)
	detail := make(map[int]ProxyCellDetail, 27)
	for i := 1; i <= 12; i++ {
		cells = append(cells, proxyCell{index: i, state: connect.ProxyCellDead})
		detail[i] = ProxyCellDetail{Index: i, State: connect.ProxyCellDead}
	}
	for i := 13; i <= 27; i++ {
		cells = append(cells, proxyCell{index: i, state: connect.ProxyCellUp})
		detail[i] = ProxyCellDetail{Index: i, State: connect.ProxyCellUp, UDP: "no_relay", IPv6: "unknown"}
	}
	m.applyProxyCells(0, cells, nil)
	m.applyProxyCellDetail(0, detail, nil)
	m.proxyHeatmapLinked = true

	st := m.linkedGroupSummary(linkedPool(m.proxyCells), 0, 1)
	if st.dead != 12 || st.udpFail != 15 {
		t.Fatalf("group summary dead=%d udpFail=%d, want 12/15", st.dead, st.udpFail)
	}
	hr, _ := m.linkedHealthCell(st)
	ur, _ := m.linkedUDPCell(st)
	if hr != '9' || ur != '9' {
		t.Fatalf("expected saturated '9' glyphs for dead=12, udpFail=15; got health=%q udp=%q", hr, ur)
	}
}

func TestHeatmapLinkedOldProviderFallback(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	m.colorDepth = tui.DepthTrue
	snap := topFlowing(t)
	snap.Proxies = SnapshotProxies{Up: 90, Dead: 10} // no UDP or IPv6 blocks
	m.apply(0, snap, nil)

	cells := make([]proxyCell, 0, 100)
	detail := make(map[int]ProxyCellDetail, 100)
	for i := 1; i <= 100; i++ {
		st := uint8(connect.ProxyCellUp)
		if i <= 10 {
			st = connect.ProxyCellDead
		}
		cells = append(cells, proxyCell{index: i, state: st})
		detail[i] = ProxyCellDetail{Index: i, State: st} // empty UDP and IPv6
	}
	m.applyProxyCells(0, cells, nil)
	m.applyProxyCellDetail(0, detail, nil)
	m.proxyHeatmapLinked = true

	buf := tui.New(96, 12)
	m.drawProxyLinkedMaps(buf)
	out := buf.String()
	if len(m.proxyLinkedState.panes) != 1 || m.proxyLinkedState.panes[0].kind != linkedMapHealth {
		t.Fatalf("old provider should render only Health map, got %d panes", len(m.proxyLinkedState.panes))
	}
	if !strings.Contains(out, "Health only: provider reports no IPv6 or UDP detail") {
		t.Errorf("old provider fallback missing explanation note:\n%s", out)
	}
	if strings.Contains(out, "IPv6") && !strings.Contains(out, "no IPv6 or UDP detail") {
		t.Errorf("unexpected IPv6 panel in old provider fallback:\n%s", out)
	}
}

func TestHeatmapLinkedKeyHandlingAndMotionOff(t *testing.T) {
	m := linkedMapsOwnerFixture(t, tui.DefaultTheme())
	m.proxyHeatmapLinked = false // verify default single-map behavior

	// Toggle on with 'x'.
	m.handle(tcellui.Event{Kind: tcellui.EventRune, Rune: 'x'})
	if !m.proxyHeatmapLinked || !m.proxyLayerFetch {
		t.Fatalf("expected 'x' to enable linked mode and request detail fetch")
	}

	// Render so heatmapVisible is set, then verify motion ticker is disabled.
	buf := tui.New(140, 40)
	m.render(buf)
	if !m.heatmapVisible {
		t.Fatalf("expected heatmapVisible=true")
	}
	if m.wantMotionTick(topBase.Add(time.Second)) {
		t.Fatalf("wantMotionTick must be false in linked maps view")
	}

	// 'h' still toggles IPv6 layer independently.
	m.handle(tcellui.Event{Kind: tcellui.EventRune, Rune: 'h'})
	if !m.proxyHeatmapIPv6 {
		t.Fatalf("expected 'h' to toggle proxyHeatmapIPv6")
	}

	// Toggle off with 'X'.
	m.handle(tcellui.Event{Kind: tcellui.EventRune, Rune: 'X'})
	if m.proxyHeatmapLinked {
		t.Fatalf("expected 'X' to disable linked mode")
	}

	// While help overlay is open, 'x' must not toggle linked mode.
	m.help = true
	m.handle(tcellui.Event{Kind: tcellui.EventRune, Rune: 'x'})
	if m.proxyHeatmapLinked {
		t.Fatalf("'x' must be ignored while help overlay is open")
	}

	// Help text must document 'x' and the shared-location disclaimer.
	joined := strings.Join(helpLines, "\n")
	for _, want := range []string{
		"x                toggle three linked maps",
		"Shared location does not prove shared identity.",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("helpLines missing %q", want)
		}
	}
}

func TestHeatmapLinkedPaletteAndMono(t *testing.T) {
	m := linkedMapsOwnerFixture(t, tui.DefaultTheme())
	pal := tui.HeatmapPaletteDepth(tui.DepthTrue)

	// IPv6 yes uses leaf green (#C1F28C), IPv6 no and IPv4 UDP ok use IPv4 blue (#508CEE).
	r6, st6 := m.linkedIPv6Cell(linkedGroupStats{count: 5, up: 5, v6Yes: 1})
	if r6 != '6' || st6.FG != pal.IPv6YesUDPOK {
		t.Errorf("IPv6 yes cell = (%q, %v), want ('6', %v)", r6, st6.FG, pal.IPv6YesUDPOK)
	}
	rNo, stNo := m.linkedIPv6Cell(linkedGroupStats{count: 5, up: 5, v6No: 1})
	if rNo != '-' || stNo.FG != pal.IPv6No {
		t.Errorf("IPv6 no cell = (%q, %v), want ('-', %v)", rNo, stNo.FG, pal.IPv6No)
	}
	rU4, stU4 := m.linkedUDPCell(linkedGroupStats{count: 5, up: 5, udpOK: 5})
	if rU4 != '·' || stU4.FG != pal.IPv6No {
		t.Errorf("UDP IPv4 ok cell = (%q, %v), want ('·', %v)", rU4, stU4.FG, pal.IPv6No)
	}
	rU6, stU6 := m.linkedUDPCell(linkedGroupStats{count: 5, up: 5, v6UDPYes: 1, udpOK: 5})
	if rU6 != '*' || stU6.FG != pal.IPv6YesUDPOK {
		t.Errorf("UDP IPv6 ok cell = (%q, %v), want ('*', %v)", rU6, stU6.FG, pal.IPv6YesUDPOK)
	}

	// Mono / ASCII theme must render distinct glyphs without panic or overflow.
	mono := linkedMapsOwnerFixture(t, tui.MonoTheme())
	got, _ := showOnSim(t, mono, 140, 40)
	for _, want := range []string{"HEALTH", "IPv6", "UDP", "Proxies [Linked]"} {
		if !strings.Contains(got, want) {
			t.Errorf("mono linked render missing %q", want)
		}
	}
}

// The IPv6 and UDP capability legends must explain the ! glyph they draw for
// IPv6 yes with a failed UDP over IPv6 check, in full and short forms.
func TestLinkedMapLegendsExplainIPv6UDPFailure(t *testing.T) {
	for _, tc := range []struct {
		name   string
		legend string
	}{
		{"ipv6 full", linkedMapLegend(linkedMapIPv6, false)},
		{"ipv6 full ascii", linkedMapLegend(linkedMapIPv6, true)},
		{"ipv6 short", linkedMapLegendShort(linkedMapIPv6)},
		{"udp full", linkedMapLegend(linkedMapUDP, false)},
		{"udp full ascii", linkedMapLegend(linkedMapUDP, true)},
		{"udp short", linkedMapLegendShort(linkedMapUDP)},
	} {
		if !strings.Contains(tc.legend, "! udp6 fail") {
			t.Errorf("%s legend %q does not explain ! udp6 fail", tc.name, tc.legend)
		}
	}
	for _, kind := range []linkedMapKind{linkedMapIPv6, linkedMapUDP} {
		if w := tui.StringWidth(linkedMapLegendShort(kind)); w > 31 {
			t.Errorf("%v short legend width = %d, want <= 31 for three side-by-side panes", kind, w)
		}
	}
}

func TestDemoModeSupportsLinkedMaps(t *testing.T) {
	src := newDemoTopSource(func() time.Time { return topBase })
	gridSrc, ok := src.(topProxyGridSource)
	if !ok {
		t.Fatalf("demoTopSource must implement topProxyGridSource")
	}
	snap, err := src.Fetch(demoProvider())
	if err != nil {
		t.Fatalf("demo Fetch: %v", err)
	}
	cells, err := gridSrc.FetchProxyCells(demoProvider())
	if err != nil || len(cells) == 0 {
		t.Fatalf("demo FetchProxyCells: len=%d err=%v", len(cells), err)
	}
	detail, err := gridSrc.FetchProxyCellDetail(demoProvider())
	if err != nil || len(detail) == 0 {
		t.Fatalf("demo FetchProxyCellDetail: len=%d err=%v", len(detail), err)
	}
	m := newTestModel(tui.DefaultTheme(), []Provider{demoProvider()}, &fakeClock{t: topBase})
	m.apply(0, snap, nil)
	m.applyProxyCells(0, cells, nil)
	m.applyProxyCellDetail(0, detail, nil)
	m.handle(tcellui.Event{Kind: tcellui.EventRune, Rune: 'x'})
	got, _ := showOnSim(t, m, 140, 40)
	for _, want := range []string{"Proxies [Linked]", "HEALTH", "IPv6", "UDP", "v6:1380/4128", "udp:3856/4128"} {
		if !strings.Contains(got, want) {
			t.Errorf("demo linked maps render missing %q", want)
		}
	}
}

// TestDumpLinkedMapsANSI optionally writes truecolor ANSI snapshots at 80 and
// 140 columns when URTOP_DUMP_LINKED_DIR is set, for review reports.
func TestDumpLinkedMapsANSI(t *testing.T) {
	dir := os.Getenv("URTOP_DUMP_LINKED_DIR")
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	for _, tc := range []struct {
		name string
		w, h int
	}{
		{"2026-12-21-urtop-heatmap-linked-maps-140-cols.ansi", 140, 40},
		{"2026-12-21-urtop-heatmap-linked-maps-80-cols.ansi", 80, 24},
	} {
		m := linkedMapsOwnerFixture(t, tui.DefaultTheme())
		buf := tui.New(tc.w, tc.h)
		m.render(buf)
		ansi := renderBufferTruecolorANSI(buf)
		if err := os.WriteFile(filepath.Join(dir, tc.name), []byte(ansi), 0o644); err != nil {
			t.Fatalf("write %s: %v", tc.name, err)
		}
	}
}

func renderBufferTruecolorANSI(b *tui.Buffer) string {
	var sb strings.Builder
	for y := 0; y < b.Height(); y++ {
		for x := 0; x < b.Width(); x++ {
			c := b.Cell(x, y)
			if c.Continuation() {
				continue
			}
			r := c.Rune
			if r == 0 {
				r = ' '
			}
			var codes []string
			if c.Style.Attrs&tui.AttrBold != 0 {
				codes = append(codes, "1")
			}
			if c.Style.Attrs&tui.AttrDim != 0 {
				codes = append(codes, "2")
			}
			if c.Style.Attrs&tui.AttrReverse != 0 {
				codes = append(codes, "7")
			}
			switch c.Style.FG.Kind {
			case tui.ColorRGB:
				R, G, B := c.Style.FG.Components()
				codes = append(codes, fmt.Sprintf("38;2;%d;%d;%d", R, G, B))
			case tui.Color256:
				codes = append(codes, fmt.Sprintf("38;5;%d", c.Style.FG.Value))
			case tui.Color16:
				v := int(c.Style.FG.Value) % 16
				if v < 8 {
					codes = append(codes, fmt.Sprintf("%d", 30+v))
				} else {
					codes = append(codes, fmt.Sprintf("%d", 90+v-8))
				}
			}
			switch c.Style.BG.Kind {
			case tui.ColorRGB:
				R, G, B := c.Style.BG.Components()
				codes = append(codes, fmt.Sprintf("48;2;%d;%d;%d", R, G, B))
			case tui.Color256:
				codes = append(codes, fmt.Sprintf("48;5;%d", c.Style.BG.Value))
			}
			if len(codes) > 0 {
				sb.WriteString("\x1b[" + strings.Join(codes, ";") + "m")
				sb.WriteRune(r)
				sb.WriteString("\x1b[0m")
			} else {
				sb.WriteRune(r)
			}
		}
		sb.WriteByte('\n')
	}
	return sb.String()
}

// The health legends explain both the degraded drop marker and the parked
// group glyph in full and short forms.
func TestLinkedMapLegendsExplainHealthStates(t *testing.T) {
	for _, tc := range []struct {
		name   string
		legend string
	}{
		{"health full", linkedMapLegend(linkedMapHealth, false)},
		{"health full ascii", linkedMapLegend(linkedMapHealth, true)},
		{"health short", linkedMapLegendShort(linkedMapHealth)},
	} {
		for _, want := range []string{"dead", "drop", "conn", "up", "park"} {
			if !strings.Contains(tc.legend, want) {
				t.Errorf("%s legend %q does not explain %q", tc.name, tc.legend, want)
			}
		}
	}
	if w := tui.StringWidth(linkedMapLegendShort(linkedMapHealth)); w > 31 {
		t.Errorf("health short legend width = %d, want <= 31 for three side-by-side panes", w)
	}
}
