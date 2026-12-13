package urnettools

import (
	"math"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/internal/tui"
)

func TestSonarMath(t *testing.T) {
	for _, tc := range []struct {
		i    int
		x, y int
	}{{0, 10, 5}, {1, 20, 10}, {2, 10, 15}, {3, 0, 10}} {
		x, y := sonarPosition(10, 10, 10, 5, tc.i, 4, proxyCell{state: connect.ProxyCellUp, bucket: 7})
		if x != tc.x || y != tc.y {
			t.Errorf("position %d = %d,%d", tc.i, x, y)
		}
	}
	for _, tc := range []struct{ age, want float64 }{{0, 1}, {math.Pi, .18 + (.82 - 1.0/1.4)}, {2 * math.Pi, .18}} {
		if math.Abs(sonarGlow(tc.age)-tc.want) > 1e-9 {
			t.Errorf("glow %v = %v want %v", tc.age, sonarGlow(tc.age), tc.want)
		}
	}
	for _, tc := range []struct {
		checked, total int
		want           float64
	}{{0, 4, -math.Pi / 2}, {1, 4, 0}, {4, 4, 3 * math.Pi / 2}, {0, 0, -math.Pi / 2}} {
		if math.Abs(sonarScanAngle(tc.checked, tc.total)-tc.want) > 1e-9 {
			t.Errorf("scan angle %+v", tc)
		}
	}
	for _, tc := range []struct{ age, want float64 }{{0, 1}, {.55, .5}, {1.1, 0}} {
		if math.Abs(sonarWedge(tc.age, 1.1)-tc.want) > 1e-9 {
			t.Errorf("wedge %+v", tc)
		}
	}
	for _, tc := range []struct {
		class proxyUDPClass
		glyph rune
	}{{proxyUDPClassOK, '●'}, {proxyUDPClassUnchecked, '◐'}, {proxyUDPClassNoUDP, '×'}} {
		if sonarResult(tc.class) != tc.glyph {
			t.Errorf("result %+v", tc)
		}
	}
	for _, tc := range []struct {
		w, h int
		tiny bool
	}{{23, 6, true}, {24, 5, true}, {24, 6, false}} {
		if sonarTiny(tc.w, tc.h) != tc.tiny {
			t.Errorf("size %+v", tc)
		}
	}
}

func TestSonarGoldenFrames(t *testing.T) {
	cb, _ := tui.ThemeByName("colorblind")
	for _, tc := range []struct {
		name string
		th   tui.Theme
		w, h int
	}{{"top_heatmap_sonar_default_100x30", tui.DefaultTheme(), 100, 30}, {"top_heatmap_sonar_default_120x40", tui.DefaultTheme(), 120, 40}, {"top_heatmap_sonar_mono_100x30", tui.MonoTheme(), 100, 30}, {"top_heatmap_sonar_colorblind_100x30", cb, 100, 30}} {
		m := topHeatGridModelWithStyle(t, tc.th, 1001, heatmapSonar)
		got, _ := showOnSim(t, m, tc.w, tc.h)
		assertGolden(t, tc.name, got)
	}
	for _, tc := range []struct {
		name string
		th   tui.Theme
	}{{"top_heatmap_scan_default_100x30", tui.DefaultTheme()}, {"top_heatmap_scan_mono_100x30", tui.MonoTheme()}} {
		m := topHeatGridModel(t, tc.th, 1001)
		m.snap.Proxies.Scan = &SnapshotProxyScan{Running: true, Checked: 400, Total: 1001}
		got, _ := showOnSim(t, m, 100, 30)
		assertGolden(t, tc.name, got)
	}
}

func TestSonarTinyUsesGrid(t *testing.T) {
	for _, size := range []struct{ w, h int }{{23, 6}, {24, 5}} {
		for _, scanning := range []bool{false, true} {
			m := topHeatGridModel(t, tui.DefaultTheme(), 10)
			m.proxyHeatmapStyle = heatmapSonar
			if scanning {
				m.snap.Proxies.Scan = &SnapshotProxyScan{Running: true, Checked: 3, Total: 10}
			}
			got, want := tui.New(size.w, size.h), tui.New(size.w, size.h)
			m.drawProxyHeatmap(got)
			m.drawProxyGrid(want)
			if got.String() != want.String() {
				t.Fatalf("%dx%d scan=%v did not use grid", size.w, size.h, scanning)
			}
		}
	}
}
