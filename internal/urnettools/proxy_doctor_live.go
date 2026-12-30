package urnettools

import "github.com/urnetwork/connect"

// doctorLiveCellsFn reads the running provider's state per proxy. Tests
// override it.
var doctorLiveCellsFn = fetchProxyCellDetail

// doctorStoppedHealth and doctorGoneHealth replace a saved "up" that the live
// provider does not back.
const (
	doctorStoppedHealth = "stopped"
	doctorGoneHealth    = "not running"
)

// applyDoctorLiveHealth replaces the health saved in proxy.state. That value is
// only as new as the last heartbeat: after a restart it still holds the old
// process's "up", and an evicted proxy keeps its last one. cells is keyed by
// the registry index, which proxy.state records as the entry id. A nil cells
// with stopped false leaves the saved values: the provider is there but did not
// answer.
func applyDoctorLiveHealth(state *doctorProxyState, cells map[int]ProxyCellDetail, stopped bool) {
	if cells == nil && !stopped {
		return
	}
	for key, entry := range state.Proxies {
		if key == "direct" {
			continue
		}
		cell, live := cells[entry.ID]
		// a trim cap placeholder was never launched: its parked cell must not
		// turn it into a connecting proxy
		if isDoctorHeldPlaceholder(entry) && (!live || int(cell.State) != connect.ProxyCellUp) {
			continue
		}
		switch {
		case live:
			entry.Health = doctorCellHealth(cell.State)
		case entry.Health != "up":
			continue
		case stopped:
			entry.Health = doctorStoppedHealth
		default:
			entry.Health = doctorGoneHealth
		}
		state.Proxies[key] = entry
	}
}

func doctorCellHealth(state uint8) string {
	switch int(state) {
	case connect.ProxyCellUp:
		return "up"
	case connect.ProxyCellDegraded:
		return "degraded"
	case connect.ProxyCellConnecting, connect.ProxyCellParked:
		return "connecting"
	case connect.ProxyCellHeld:
		return "held"
	}
	return "dead"
}
