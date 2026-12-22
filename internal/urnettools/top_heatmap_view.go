package urnettools

import "strings"

// heatmapView is what the Proxies panel draws when the grid has room: the
// health heatmap, the IPv6 layer, the three linked maps or the probe coverage
// bars. The m menu cycles it and saves the choice as proxy.heatmap_view.
type heatmapView uint8

const (
	heatmapViewHealth heatmapView = iota
	heatmapViewIPv6
	heatmapViewLinked
	heatmapViewProbeCoverage
)

var heatmapViews = [...]heatmapView{
	heatmapViewHealth, heatmapViewIPv6, heatmapViewLinked, heatmapViewProbeCoverage,
}

var heatmapViewNames = [...]string{"Health", "IPv6 layer", "Linked maps", "Probe coverage"}

// heatmapViewSettings are the values written to proxy.heatmap_view in top.conf.
var heatmapViewSettings = [...]string{"health", "ipv6", "linked_maps", "probe_coverage"}

func (v heatmapView) String() string {
	if int(v) >= len(heatmapViewNames) {
		return heatmapViewNames[heatmapViewHealth]
	}
	return heatmapViewNames[v]
}

func (v heatmapView) setting() string {
	if int(v) >= len(heatmapViewSettings) {
		return heatmapViewSettings[heatmapViewHealth]
	}
	return heatmapViewSettings[v]
}

// parseHeatmapView accepts the saved key values and the menu names, ignoring
// case and surrounding spaces. Anything else falls back to health, so a stale
// or hand-edited top.conf cannot select a view that is not there.
func parseHeatmapView(name string) heatmapView {
	v := strings.TrimSpace(name)
	for _, view := range heatmapViews {
		if strings.EqualFold(v, view.setting()) || strings.EqualFold(v, view.String()) {
			return view
		}
	}
	return heatmapViewHealth
}

// activeHeatmapView reports the view the panel is drawing right now. Linked
// maps win over the IPv6 layer, as they already did on key x; the probe
// coverage view sits between them and the health grid.
func (m *topModel) activeHeatmapView() heatmapView {
	switch {
	case m.proxyHeatmapLinked:
		return heatmapViewLinked
	case m.proxyHeatmapProbeCoverage:
		return heatmapViewProbeCoverage
	case m.proxyHeatmapIPv6:
		return heatmapViewIPv6
	}
	return heatmapViewHealth
}

// setHeatmapView makes one view active. The session keys h and x still toggle
// their own layer without saving; only the menu writes proxy.heatmap_view.
func (m *topModel) setHeatmapView(v heatmapView) {
	m.proxyHeatmapLinked = v == heatmapViewLinked
	m.proxyHeatmapProbeCoverage = v == heatmapViewProbeCoverage
	m.proxyHeatmapIPv6 = v == heatmapViewIPv6
	m.proxyPopup = false
	if v != heatmapViewLinked {
		m.proxyLinkedState = linkedMapsState{}
	}
	if v == heatmapViewIPv6 || v == heatmapViewLinked || v == heatmapViewProbeCoverage {
		m.proxyLayerFetch = true
	}
}
