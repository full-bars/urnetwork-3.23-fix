package urnettools

import (
	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/internal/tui"
)

// neonProxyCellStyle maps a proxy state and UDP class onto Palette A at the
// depth the neon theme was built for.
func neonProxyCellStyle(th tui.Theme, state, bucket uint8) tui.Style {
	depth := tui.DepthTrue
	switch th.OK.FG.Kind {
	case tui.Color256:
		depth = tui.Depth256
	case tui.Color16:
		depth = tui.Depth16
	}
	return paletteAHealthStyle(depth, state, bucket, proxyUDPClassUnchecked)
}

func paletteAHealthStyle(depth tui.Depth, state, bucket uint8, udp proxyUDPClass) tui.Style {
	pal := tui.HeatmapPaletteDepth(depth)
	switch state {
	case connect.ProxyCellDead:
		return tui.Style{FG: pal.Dead}
	case connect.ProxyCellDegraded:
		return tui.Style{FG: pal.Degraded}
	case connect.ProxyCellConnecting:
		return tui.Style{FG: pal.Connecting}
	case connect.ProxyCellParked, connect.ProxyCellHeld:
		st := tui.Style{FG: pal.Parked}
		if depth == tui.Depth16 {
			st.Attrs |= tui.AttrDim
		}
		return st
	}
	if int(bucket) >= len(pal.UpUDPOKRamp) {
		bucket = uint8(len(pal.UpUDPOKRamp) - 1)
	}
	switch udp {
	case proxyUDPClassOK:
		st := tui.Style{FG: pal.UpUDPOKRamp[bucket]}
		if depth == tui.Depth16 && bucket >= 4 {
			st.Attrs |= tui.AttrBold
		}
		return st
	case proxyUDPClassNoUDP:
		st := tui.Style{FG: pal.UpNoUDP}
		if bucket >= 4 {
			st.Attrs |= tui.AttrBold
		}
		return st
	default:
		st := tui.Style{FG: pal.UpUncheckedRamp[bucket]}
		if depth == tui.Depth16 && bucket >= 4 {
			st.Attrs |= tui.AttrBold
		}
		return st
	}
}

func paletteAIPv6Style(depth tui.Depth, cls proxyIPv6Class) tui.Style {
	pal := tui.HeatmapPaletteDepth(depth)
	switch cls {
	case proxyIPv6ClassYesUDPOK:
		return tui.Style{FG: pal.IPv6YesUDPOK}
	case proxyIPv6ClassYesUnchecked:
		return tui.Style{FG: pal.IPv6YesUnchecked}
	case proxyIPv6ClassYesNoUDP:
		return tui.Style{FG: pal.IPv6YesNoUDP}
	case proxyIPv6ClassNo:
		return tui.Style{FG: pal.IPv6No}
	case proxyIPv6ClassUnknown:
		return tui.Style{FG: pal.IPv6Unknown}
	default:
		return tui.Style{FG: pal.Dead}
	}
}
