package urnettools

import "github.com/urnetwork/connect/internal/tui"

// drawProxyHeatmap selects the heatmap renderer for the Proxies panel.
func (m *topModel) drawProxyHeatmap(b *tui.Buffer) {
	m.proxyHeatmapHits = nil
	if m.scanRunning() {
		m.drawSonar(b, m.snap.Proxies.Scan)
		return
	}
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

func (m *topModel) scanRunning() bool {
	return m.snap != nil && m.snap.Proxies.Scan != nil && m.snap.Proxies.Scan.Running
}

// wantScanView reports whether the scan view takes the whole screen. A lost
// provider leaves its last snapshot saying "running", so the link must be up.
func (m *topModel) wantScanView() bool {
	if !m.scanRunning() || m.conn != topConnected || len(m.proxyCells) == 0 {
		return false
	}
	return !m.scanHidden || !m.scanHiddenStart.Equal(m.snap.Proxies.Scan.Started)
}

// drawScanView draws the scan view over the whole screen. It records no click
// regions, so nothing of the hidden dashboard can be hit.
func (m *topModel) drawScanView(b *tui.Buffer) {
	m.scanViewShown = true
	m.proxyPopup, m.hover, m.extTipY = false, "", 0
	m.extRect, m.extCuts = tui.Rect{}, nil
	m.drawSonar(b, m.snap.Proxies.Scan)
}
