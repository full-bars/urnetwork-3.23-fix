package urnettools

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/internal/tui"
)

func bufferToANSI(b *tui.Buffer) string {
	var sb strings.Builder
	for y := 0; y < b.Height(); y++ {
		var last tui.Style
		styled := false
		for x := 0; x < b.Width(); x++ {
			c := b.Cell(x, y)
			r := c.Rune
			if r == 0 {
				r = ' '
			}
			if !styled || c.Style != last {
				sb.WriteString("\x1b[0m")
				if c.Style.Attrs&tui.AttrBold != 0 {
					sb.WriteString("\x1b[1m")
				}
				if c.Style.Attrs&tui.AttrDim != 0 {
					sb.WriteString("\x1b[2m")
				}
				switch c.Style.FG.Kind {
				case tui.ColorRGB:
					v := c.Style.FG.Value
					fmt.Fprintf(&sb, "\x1b[38;2;%d;%d;%dm", (v>>16)&0xff, (v>>8)&0xff, v&0xff)
				case tui.Color256:
					fmt.Fprintf(&sb, "\x1b[38;5;%dm", c.Style.FG.Value)
				case tui.Color16:
					idx := c.Style.FG.Value
					if idx < 8 {
						fmt.Fprintf(&sb, "\x1b[%dm", 30+idx)
					} else {
						fmt.Fprintf(&sb, "\x1b[%dm", 90+idx-8)
					}
				}
				switch c.Style.BG.Kind {
				case tui.ColorRGB:
					v := c.Style.BG.Value
					fmt.Fprintf(&sb, "\x1b[48;2;%d;%d;%dm", (v>>16)&0xff, (v>>8)&0xff, v&0xff)
				case tui.Color256:
					fmt.Fprintf(&sb, "\x1b[48;5;%dm", c.Style.BG.Value)
				case tui.Color16:
					idx := c.Style.BG.Value
					if idx < 8 {
						fmt.Fprintf(&sb, "\x1b[%dm", 40+idx)
					} else {
						fmt.Fprintf(&sb, "\x1b[%dm", 100+idx-8)
					}
				}
				last = c.Style
				styled = true
			}
			sb.WriteRune(r)
		}
		sb.WriteString("\x1b[0m\n")
	}
	return sb.String()
}

// makeProductionIPv6Model builds a deterministic 4439-cell model matching the
// owner's 2026-12-21 production report: 1 direct + 103 IPv6 yes (1 UDP ok,
// 102 unchecked), 29 no, 4084 unknown, 10 not probed, 212 dead.
func makeProductionIPv6Model(t *testing.T, th tui.Theme, depth tui.Depth) *topModel {
	t.Helper()
	m := newTestModel(th, topProviders(1), &fakeClock{t: topBase})
	m.colorDepth = depth
	m.proxyHeatmapIPv6 = true

	const (
		nYesUDPOK     = 1
		nYesUnchecked = 102
		nNo           = 29
		nUnknown      = 4084
		nNotProbed    = 10
		nDead         = 212
	)
	total := 1 + nYesUDPOK + nYesUnchecked + nNo + nUnknown + nNotProbed + nDead
	m.proxyCells = make([]proxyCell, 0, total)
	m.proxyDetail = make(map[int]ProxyCellDetail, total)
	m.proxyCells = append(m.proxyCells, proxyCell{index: 0, state: connect.ProxyCellUp, bucket: 2})

	// Spread IPv6-yes and no evenly across the 4226 online proxies so they appear
	// across the whole grid rather than clumped in one corner.
	online := nYesUDPOK + nYesUnchecked + nNo + nUnknown + nNotProbed
	yesPos := make(map[int]bool, nYesUDPOK+nYesUnchecked)
	for k := 0; k < nYesUDPOK+nYesUnchecked; k++ {
		yesPos[(k*41+17)%online] = true
	}
	for len(yesPos) < nYesUDPOK+nYesUnchecked {
		for i := 0; i < online && len(yesPos) < nYesUDPOK+nYesUnchecked; i++ {
			yesPos[i] = true
		}
	}
	noPos := make(map[int]bool, nNo)
	for k := 0; len(noPos) < nNo; k++ {
		p := (k*137 + 5) % online
		if !yesPos[p] {
			noPos[p] = true
		}
	}

	yesAssigned := 0
	notProbedAssigned := 0
	for i := 0; i < online; i++ {
		idx := i + 1
		m.proxyCells = append(m.proxyCells, proxyCell{index: idx, state: connect.ProxyCellUp, bucket: 1})
		d := ProxyCellDetail{
			Index: idx,
			Addr:  fmt.Sprintf("198.51.100.%d:%d", (idx%250)+1, 10000+(idx%50000)),
			UDP:   "ok",
			IPv6:  "unknown",
		}
		switch {
		case yesPos[i]:
			d.IPv6 = "yes"
			d.IPv6Exit = fmt.Sprintf("2001:db8::%x", idx)
			if yesAssigned == 0 {
				d.IPv6UDP = "yes"
			} else {
				d.IPv6UDP = "unknown"
			}
			yesAssigned++
		case noPos[i]:
			d.IPv6 = "no"
		case notProbedAssigned < nNotProbed:
			d.IPv6 = ""
			notProbedAssigned++
		}
		m.proxyDetail[idx] = d
	}
	for i := 0; i < nDead; i++ {
		idx := online + 1 + i
		m.proxyCells = append(m.proxyCells, proxyCell{index: idx, state: connect.ProxyCellDead, bucket: 0})
		m.proxyDetail[idx] = ProxyCellDetail{
			Index: idx,
			Addr:  fmt.Sprintf("198.51.101.%d:%d", (idx%250)+1, 10000+(idx%50000)),
			State: connect.ProxyCellDead,
			UDP:   "unchecked",
			IPv6:  "unknown",
		}
	}
	m.snap = &NodeSnapshot{}
	m.snap.Proxies.IPv6 = &SnapshotProxyIPv6{
		Yes:        nYesUDPOK + nYesUnchecked,
		No:         nNo,
		Unknown:    nUnknown,
		NotProbed:  nNotProbed,
		UDPYes:     nYesUDPOK,
		UDPUnknown: nYesUnchecked,
		UDPNo:      0,
	}
	return m
}

func TestDumpProductionIPv6LayerANSI(t *testing.T) {
	outPath := os.Getenv("DUMP_IPV6_ANSI")
	if outPath == "" {
		t.Skip("set DUMP_IPV6_ANSI to write an ANSI dump")
	}
	m := makeProductionIPv6Model(t, tui.DefaultTheme(), tui.DepthTrue)
	b := tui.New(120, 20)
	gridB := b.Sub(tui.Rect{X: 0, Y: 0, W: 120, H: 18})
	m.drawProxyGrid(gridB)
	m.drawIPv6LayerFooter(b, 18)
	// Also open a hover popup over a cell that contains an IPv6-yes proxy.
	m.proxyPopupRect = tui.Rect{X: 0, Y: 0, W: 120, H: 17}
	for y := 0; y < m.proxyGridH && !m.proxyPopup; y++ {
		for x := 0; x < m.proxyGridW && !m.proxyPopup; x++ {
			indices := m.proxyCellAt(x, y)
			for _, idx := range indices {
				if m.proxyDetail[idx].IPv6 == "yes" {
					m.proxyPopupAt(x, y)
					break
				}
			}
		}
	}
	if m.proxyPopup {
		m.drawProxyPopup(b)
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outPath, []byte(bufferToANSI(b)), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestHeatmapIPv6ProductionGridVisibilityAcrossSizes(t *testing.T) {
	pal := tui.HeatmapPaletteDepth(tui.DepthTrue)
	// IPv6YesUDPOK must be brand leaf green #C1F28C; IPv6Unknown must be a dim
	// neutral (not saturated deep navy where B >> R, G).
	if pal.IPv6YesUDPOK.Kind != tui.ColorRGB || pal.IPv6YesUDPOK.Value != 0xC1F28C {
		t.Fatalf("IPv6YesUDPOK = %+v, want brand leaf green #C1F28C", pal.IPv6YesUDPOK)
	}
	unkR := (pal.IPv6Unknown.Value >> 16) & 0xff
	unkG := (pal.IPv6Unknown.Value >> 8) & 0xff
	unkB := pal.IPv6Unknown.Value & 0xff
	if unkB > unkR+25 || unkB > unkG+25 {
		t.Fatalf("IPv6Unknown #%06X is too saturated blue; want dim neutral", pal.IPv6Unknown.Value)
	}

	for _, sz := range [][2]int{{60, 10}, {88, 14}, {120, 20}} {
		t.Run(fmt.Sprintf("%dx%d", sz[0], sz[1]), func(t *testing.T) {
			m := makeProductionIPv6Model(t, tui.DefaultTheme(), tui.DepthTrue)
			b := tui.New(sz[0], sz[1])
			m.drawProxyGrid(b)

			yesDots, unkDots := 0, 0
			for y := 0; y < sz[1]-1; y++ {
				for x := 0; x < sz[0]; x++ {
					cell := b.Cell(x, y)
					for _, col := range []tui.Color{cell.Style.FG, cell.Style.BG} {
						switch col {
						case pal.IPv6YesUDPOK, pal.IPv6YesUnchecked, pal.IPv6YesNoUDP:
							yesDots++
						case pal.IPv6Unknown:
							unkDots++
						}
					}
				}
			}
			if yesDots == 0 {
				t.Fatalf("%dx%d grid painted 0 IPv6-yes dots out of 103 yes proxies", sz[0], sz[1])
			}
			if unkDots == 0 {
				t.Fatalf("%dx%d grid painted 0 IPv6-unknown dots", sz[0], sz[1])
			}
			// Legend row must include an exact swatch matching IPv6Unknown as well as yes/no.
			legendY := sz[1] - 1
			sawYesLegend, sawUnkLegend := false, false
			for x := 0; x < sz[0]; x++ {
				fg := b.Cell(x, legendY).Style.FG
				if fg == pal.IPv6YesUDPOK {
					sawYesLegend = true
				}
				if fg == pal.IPv6Unknown {
					sawUnkLegend = true
				}
			}
			if !sawYesLegend || !sawUnkLegend {
				t.Fatalf("%dx%d legend missing matching cell swatches: yes=%v unk=%v", sz[0], sz[1], sawYesLegend, sawUnkLegend)
			}
		})
	}
}

func TestFormatIPv6Pct(t *testing.T) {
	cases := []struct {
		num, den int
		want     string
	}{
		{0, 0, "n/a"},
		{0, 4450, "0%"},
		{1, 4450, "<1%"},
		{1, 103, "<1%"},
		{103, 4450, "2.3%"},
		{103, 4226, "2.4%"},
		{85, 120, "71%"},
		{120, 828, "14%"},
		{100, 100, "100%"},
		{996, 10000, "10%"},
	}
	for _, tc := range cases {
		if got := formatIPv6Pct(tc.num, tc.den); got != tc.want {
			t.Errorf("formatIPv6Pct(%d, %d) = %q, want %q", tc.num, tc.den, got, tc.want)
		}
	}
}

func TestIPv6LayerFooterShowsShareAndDenominator(t *testing.T) {
	m := makeProductionIPv6Model(t, tui.DefaultTheme(), tui.DepthTrue)
	b := tui.New(120, 2)
	m.drawIPv6LayerFooter(b, 0)
	text := b.String()
	for _, want := range []string{"2.4% IPv6 yes", "of 4226 online", "UDP ok <1%", "of 103 yes", "212 dead", "h health layer"} {
		if !strings.Contains(text, want) {
			t.Errorf("footer missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "0% of IPv6 yes") {
		t.Errorf("footer still shows misleading '0%% of IPv6 yes':\n%s", text)
	}
}

func TestProxyPopupGroupedShowsCountAndIPv6Info(t *testing.T) {
	m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	m.proxyHeatmapIPv6 = true
	m.proxyCells = []proxyCell{
		{index: 10, state: connect.ProxyCellUp, bucket: 1},
		{index: 11, state: connect.ProxyCellUp, bucket: 1},
		{index: 12, state: connect.ProxyCellUp, bucket: 1},
		{index: 13, state: connect.ProxyCellUp, bucket: 1},
	}
	m.proxyDetail = map[int]ProxyCellDetail{
		10: {Index: 10, Addr: "198.51.100.10:1080", UDP: "ok", IPv6: "unknown"},
		11: {Index: 11, Addr: "198.51.100.11:1080", UDP: "ok", IPv6: "no"},
		12: {Index: 12, Addr: "198.51.100.12:1080", UDP: "ok", IPv6: "yes", IPv6UDP: "unknown"},
		13: {Index: 13, Addr: "198.51.100.13:1080", UDP: "ok", IPv6: "yes", IPv6UDP: "yes"},
	}
	// 1x2 buffer packs all 4 proxies into a single text cell (0,0).
	m.drawProxyGrid(tui.New(1, 2))
	m.proxyPopupRect = tui.Rect{X: 0, Y: 0, W: 70, H: 10}
	if !m.proxyPopupAt(0, 0) {
		t.Fatal("proxyPopupAt(0,0) returned false")
	}
	// On the IPv6 layer, IPv6-yes proxies must sort first.
	if len(m.proxyPopupIndices) != 4 || m.proxyPopupIndices[0] != 13 || m.proxyPopupIndices[1] != 12 {
		t.Fatalf("IPv6 layer popup order = %v, want [13 12 ...]", m.proxyPopupIndices)
	}
	buf := tui.New(70, 10)
	m.drawProxyPopup(buf)
	out := buf.String()
	for _, want := range []string{"4 proxies", "v6 yes (udp ok)", "v6 yes (udp unch)", "v6 no", "v6 unknown"} {
		if !strings.Contains(out, want) {
			t.Errorf("grouped popup missing %q:\n%s", want, out)
		}
	}

	// Even a 2-proxy dense cell must show its group count and IPv6 state.
	m2 := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	m2.proxyHeatmapIPv6 = true
	m2.proxyCells = []proxyCell{
		{index: 12433, state: connect.ProxyCellUp, bucket: 1},
		{index: 12434, state: connect.ProxyCellUp, bucket: 1},
	}
	m2.proxyDetail = map[int]ProxyCellDetail{
		12433: {Index: 12433, Addr: "198.51.100.33:1080", UDP: "ok", IPv6: "unknown"},
		12434: {Index: 12434, Addr: "198.51.100.34:1080", UDP: "ok", IPv6: "yes", IPv6UDP: "no"},
	}
	m2.drawProxyGrid(tui.New(1, 2))
	m2.proxyPopupRect = tui.Rect{X: 0, Y: 0, W: 70, H: 8}
	if !m2.proxyPopupAt(0, 0) {
		t.Fatal("2-proxy proxyPopupAt(0,0) returned false")
	}
	buf2 := tui.New(70, 8)
	m2.drawProxyPopup(buf2)
	out2 := buf2.String()
	for _, want := range []string{"2 proxies", "v6 yes (no udp)", "v6 unknown"} {
		if !strings.Contains(out2, want) {
			t.Errorf("2-proxy popup missing %q:\n%s", want, out2)
		}
	}

	// Narrow 50-column popup must still reserve space for the IPv6 summary.
	m2.proxyPopupRect = tui.Rect{X: 0, Y: 0, W: 50, H: 8}
	bufNarrow := tui.New(50, 8)
	m2.drawProxyPopup(bufNarrow)
	outNarrow := bufNarrow.String()
	for _, want := range []string{"2 proxies", "v6 yes (no udp)", "v6 unknown"} {
		if !strings.Contains(outNarrow, want) {
			t.Errorf("narrow 50-col popup clipped %q:\n%s", want, outNarrow)
		}
	}

	// An open popup re-sorts when details arrive asynchronously.
	m3 := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	m3.proxyHeatmapIPv6 = true
	m3.proxyCells = []proxyCell{
		{index: 1, state: connect.ProxyCellUp, bucket: 1},
		{index: 2, state: connect.ProxyCellUp, bucket: 1},
		{index: 3, state: connect.ProxyCellUp, bucket: 1},
		{index: 4, state: connect.ProxyCellUp, bucket: 1},
		{index: 5, state: connect.ProxyCellUp, bucket: 1},
	}
	m3.drawProxyGrid(tui.New(1, 2))
	m3.proxyPopupRect = tui.Rect{X: 0, Y: 0, W: 70, H: 10}
	if !m3.proxyPopupAt(0, 0) {
		t.Fatal("proxyPopupAt(0,0) returned false")
	}
	m3.proxyPopupFetch = false
	m3.applyProxyCellDetail(m3.gen, map[int]ProxyCellDetail{
		5: {Index: 5, Addr: "198.51.100.5:1080", UDP: "ok", IPv6: "yes", IPv6UDP: "yes"},
	}, nil)
	if len(m3.proxyPopupIndices) != 5 || m3.proxyPopupIndices[0] != 5 {
		t.Fatalf("after detail load, popup order = %v, want index 5 first", m3.proxyPopupIndices)
	}
	if m3.proxyPopupFetch {
		t.Fatal("applyProxyCellDetail unexpectedly re-armed proxyPopupFetch")
	}
}

func TestFetchProxyCellDetailHandlesLargePoolOver1MiB(t *testing.T) {
	// Keep the socket directory short: t.TempDir() includes the full test name,
	// which can push a unix socket path over the ~104 byte limit on macOS.
	dir, dirErr := os.MkdirTemp("", "s")
	if dirErr != nil {
		t.Fatalf("temp dir: %v", dirErr)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sockPath := filepath.Join(dir, "provider.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer ln.Close()

	// Build 4500 proxy detail records (>1.3 MiB JSON, exceeding the old 1 MiB cap).
	details := make([]ProxyCellDetail, 4500)
	for i := range details {
		details[i] = ProxyCellDetail{
			Index:            i + 1,
			Addr:             fmt.Sprintf("198.51.100.%d:%d", (i%250)+1, 10000+(i%50000)),
			State:            connect.ProxyCellUp,
			Clients:          1,
			IntervalBytes:    12345,
			AgeSeconds:       86400,
			LifetimeBillable: &ProxyCellTraffic{Rx: 100000, Tx: 200000},
			LifetimeTotal:    &ProxyCellTraffic{Rx: 150000, Tx: 250000},
			UDP:              "ok",
			TCPExit:          "198.51.100.1",
			UDPExit:          "198.51.100.1",
			IPv6:             "unknown",
		}
	}
	details[42].IPv6 = "yes"
	details[42].IPv6UDP = "yes"
	details[42].IPv6Exit = "2001:db8::42"

	payload, err := json.Marshal(controlResponse{OK: true, ProxyCellDetail: details})
	if err != nil {
		t.Fatal(err)
	}
	if len(payload) <= 1<<20 {
		t.Fatalf("test payload only %d bytes, expected > 1 MiB", len(payload))
	}
	payload = append(payload, '\n')

	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		var req controlRequest
		_ = json.NewDecoder(conn).Decode(&req)
		_, _ = conn.Write(payload)
	}()

	got, err := fetchProxyCellDetail(Provider{StateDir: dir})
	<-done
	if err != nil {
		t.Fatalf("fetchProxyCellDetail on 4500-proxy payload (%d bytes) failed: %v", len(payload), err)
	}
	if len(got) != 4500 {
		t.Fatalf("got %d detail records, want 4500", len(got))
	}
	if got[43].IPv6 != "yes" || got[43].IPv6UDP != "yes" {
		t.Fatalf("got[43] = %+v, want IPv6=yes IPv6UDP=yes", got[43])
	}
}

func TestIPv6CachedPopupOrderIPv6ClassThenSeverity(t *testing.T) {
	m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	m.proxyHeatmapIPv6 = true
	m.proxyCells = []proxyCell{
		{index: 10, state: connect.ProxyCellDegraded, bucket: 1},
		{index: 11, state: connect.ProxyCellUp, bucket: 1},
		{index: 12, state: connect.ProxyCellUp, bucket: 1},
		{index: 13, state: connect.ProxyCellDegraded, bucket: 1},
	}
	m.proxyDetail = map[int]ProxyCellDetail{
		10: {Index: 10, IPv6: "no"},
		11: {Index: 11, IPv6: "yes", IPv6UDP: "yes"},
		12: {Index: 12, IPv6: "yes", IPv6UDP: "unknown"},
		13: {Index: 13, IPv6: "yes", IPv6UDP: "unknown"},
	}
	p := proxyHeatmapPoint{x: 0, y: 0}
	m.proxyHeatmapHits = map[proxyHeatmapPoint][]int{p: {10, 11, 12, 13}}
	got := m.proxyCellAt(p.x, p.y)
	want := []int{11, 13, 12, 10}
	if len(got) != len(want) {
		t.Fatalf("cached popup order = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("cached popup order = %v, want %v (IPv6 class first, severity tie-break)", got, want)
		}
	}
}
