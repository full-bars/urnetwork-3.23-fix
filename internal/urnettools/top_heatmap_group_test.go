package urnettools

import (
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/internal/tui"
)

func TestHeatmapAuroraMinorityDeadKeepsWorstSurvivor(t *testing.T) {
	m := topHeatGridModel(t, tui.DefaultTheme(), 3)
	m.proxyHeatmapStyle = heatmapAurora
	m.proxyCells = []proxyCell{
		{index: 0, state: connect.ProxyCellDead},
		{index: 1, state: connect.ProxyCellDegraded},
		{index: 2, state: connect.ProxyCellDegraded},
	}
	b := tui.New(1, 3)
	m.drawProxyHeatmap(b)
	if got, want := b.Cell(0, 0).Style, m.proxyCellStyle(connect.ProxyCellDegraded, 0); got != want {
		t.Fatalf("minority-dead Aurora style = %+v, want degraded %+v", got, want)
	}
}

func TestHeatmapBlocksRepresentsEveryProxy(t *testing.T) {
	m := topHeatGridModel(t, tui.MonoTheme(), 4000)
	m.proxyHeatmapStyle = heatmapBlocks
	b := tui.New(32, 8)
	m.drawProxyHeatmap(b)

	seen := make(map[int]bool, len(m.proxyCells))
	for point, indices := range m.proxyHeatmapHits {
		got := m.proxyCellAt(point.x, point.y)
		if len(got) != len(indices) {
			t.Fatalf("cell (%d,%d) hit %d proxies, map contains %d", point.x, point.y, len(got), len(indices))
		}
		for _, index := range got {
			found := false
			for _, want := range indices {
				if index == want {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("cell (%d,%d) returned unexpected proxy %d", point.x, point.y, index)
			}
		}
		for _, index := range indices {
			seen[index] = true
		}
	}
	if len(seen) != len(m.proxyCells) {
		t.Fatalf("Blocks represents %d of %d proxies", len(seen), len(m.proxyCells))
	}
}

func TestHeatmapPopupRefreshesWhenCellGroupChanges(t *testing.T) {
	m := topHeatGridModel(t, tui.DefaultTheme(), 2)
	p := proxyHeatmapPoint{x: 0, y: 0}
	m.proxyHeatmapHits = map[proxyHeatmapPoint][]int{p: {0}}
	if !m.proxyPopupAt(p.x, p.y) {
		t.Fatal("popup did not open for the first proxy")
	}
	m.proxyPopupFetch = false
	m.proxyHeatmapHits[p] = []int{0, 1}
	if !m.proxyPopupAt(p.x, p.y) {
		t.Fatal("popup closed after its cell group changed")
	}
	if !m.proxyPopupFetch {
		t.Fatal("popup did not request details after its proxy group changed")
	}
}

func TestHeatmapHitsClearWithProxyCells(t *testing.T) {
	m := topHeatGridModel(t, tui.DefaultTheme(), 2)
	m.proxyHeatmapHits = map[proxyHeatmapPoint][]int{{x: 0, y: 0}: {0}}
	m.applyProxyCells(m.gen, nil, nil)
	if m.proxyHeatmapHits != nil {
		t.Fatal("hit map survived a cleared proxy grid")
	}
	m.proxyHeatmapHits = map[proxyHeatmapPoint][]int{{x: 0, y: 0}: {0}}
	m.applyProxyCells(m.gen, []proxyCell{}, nil)
	if m.proxyHeatmapHits != nil {
		t.Fatal("hit map survived an empty proxy refresh")
	}
}

func TestHeatmapHitsClearWhenProviderChanges(t *testing.T) {
	m := topHeatGridModel(t, tui.DefaultTheme(), 2)
	m.providers = topProviders(2)
	m.proxyHeatmapHits = map[proxyHeatmapPoint][]int{{x: 0, y: 0}: {0}}
	m.selectProviderIndex(1)
	if m.proxyHeatmapHits != nil {
		t.Fatal("hit map survived a provider change")
	}
}
