package urnettools

import "github.com/urnetwork/connect/internal/tui"

// drawProxyHeatmap selects the heatmap renderer for the Proxies panel.
func (m *topModel) drawProxyHeatmap(b *tui.Buffer) {
	m.proxyHeatmapHits = nil
	// A running proxy scan does not change the style: the operator's chosen
	// heatmap stays on screen and the scan result shows in the status text.
	switch m.proxyHeatmapStyle {
	case heatmapAurora:
		m.drawProxyAurora(b)
		return
	case heatmapSonar:
		m.drawProxySonar(b)
		return
	case heatmapLocality:
		m.drawProxyLocality(b)
		return
	case heatmapBlocks:
		m.drawProxyBlocks(b)
		return
	case heatmapTimeline:
		m.drawProxyTimeline(b)
		return
	}
	m.drawProxyGrid(b)
}
