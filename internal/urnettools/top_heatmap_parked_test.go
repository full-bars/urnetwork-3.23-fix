package urnettools

import (
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/internal/tui"
)

func TestProxyCellSeverityOrder(t *testing.T) {
	order := []uint8{
		connect.ProxyCellParked,
		connect.ProxyCellUp,
		connect.ProxyCellConnecting,
		connect.ProxyCellDegraded,
		connect.ProxyCellDead,
	}
	for i := 1; i < len(order); i++ {
		if proxyCellSeverity(order[i]) <= proxyCellSeverity(order[i-1]) {
			t.Fatalf("severity(%s)=%d <= severity(%s)=%d",
				proxyCellStateName(order[i]), proxyCellSeverity(order[i]),
				proxyCellStateName(order[i-1]), proxyCellSeverity(order[i-1]))
		}
	}
}

func TestProxyGridParkedAndActive(t *testing.T) {
	renderCell := func(states []uint8) tui.Cell {
		m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
		m.proxyCells = makeProxyCells(states)
		b := tui.New(1, 2)
		m.drawProxyGrid(b)
		return b.Cell(0, 0)
	}

	// Four proxies in a 1x2 grid (1x1 plot, 2 dot-rows) group two proxies per dot.
	// A parked proxy in the same grouped dot must not hide an active proxy.
	mixed := renderCell([]uint8{
		connect.ProxyCellParked, connect.ProxyCellParked,
		connect.ProxyCellUp, connect.ProxyCellUp,
	})
	active := renderCell([]uint8{
		connect.ProxyCellUp, connect.ProxyCellUp,
		connect.ProxyCellUp, connect.ProxyCellUp,
	})
	parked := renderCell([]uint8{
		connect.ProxyCellParked, connect.ProxyCellParked,
		connect.ProxyCellParked, connect.ProxyCellParked,
	})
	if mixed.Style != active.Style {
		t.Fatalf("mixed cell style = %+v, want active style %+v (parked style %+v)", mixed.Style, active.Style, parked.Style)
	}
	if parked.Style == active.Style {
		t.Fatalf("parked and active styles are identical (%+v); test cannot distinguish them", parked.Style)
	}
}
