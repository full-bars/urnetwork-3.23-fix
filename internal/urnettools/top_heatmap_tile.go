package urnettools

import "github.com/urnetwork/connect"

// proxyTileTally counts the proxies that share one heat map tile.
type proxyTileTally struct {
	up, degraded, connecting, held, parked, dead int
}

func (t *proxyTileTally) add(state uint8) {
	switch state {
	case connect.ProxyCellDegraded:
		t.degraded++
	case connect.ProxyCellConnecting:
		t.connecting++
	case connect.ProxyCellHeld:
		t.held++
	case connect.ProxyCellParked:
		t.parked++
	case connect.ProxyCellDead:
		t.dead++
	default:
		t.up++
	}
}

// state is the one state a shared tile shows. A large pool puts dozens of
// proxies on a tile, so a worst-state rule paints the whole map dead. Live
// proxies come first: dropped wins when it is at least as common as up. Then
// connecting, held and parked. Dead shows only when the whole tile is dead.
// The legend carries the exact count of every state.
func (t proxyTileTally) state() uint8 {
	switch {
	case t.degraded > 0 && t.degraded >= t.up:
		return connect.ProxyCellDegraded
	case t.up > 0:
		return connect.ProxyCellUp
	case t.connecting > 0:
		return connect.ProxyCellConnecting
	case t.held > 0:
		return connect.ProxyCellHeld
	case t.parked > 0:
		return connect.ProxyCellParked
	}
	return connect.ProxyCellDead
}

// proxySharedDotStates picks the state each screen cell shows for renderers that
// plot one dot per proxy, where cells[i] lands on points[i]. It returns nil on
// the IPv6 layer, which is not colored by state.
func (m *topModel) proxySharedDotStates(cells []proxyCell, points []proxyHeatmapPoint) map[proxyHeatmapPoint]uint8 {
	if m.proxyHeatmapIPv6 {
		return nil
	}
	tallies := make(map[proxyHeatmapPoint]proxyTileTally)
	for i, c := range cells {
		t := tallies[points[i]]
		t.add(c.state)
		tallies[points[i]] = t
	}
	shown := make(map[proxyHeatmapPoint]uint8, len(tallies))
	for p, t := range tallies {
		shown[p] = t.state()
	}
	return shown
}
