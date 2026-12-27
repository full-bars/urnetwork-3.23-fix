package urnettools

import (
	"fmt"
	"time"

	"github.com/urnetwork/connect/internal/tui"
)

// Pages for billable and total traffic split by direction. upload is tx, the
// bytes the provider sent away from the client, and it is drawn above the
// center line. download is rx, the bytes it received toward the client, drawn
// below it. Both layers count them that way: the packet path in ip.go and the
// socket path in net.go. The two pages reuse the Remote renderer, so they get
// its legends, corner averages and peak labels unchanged.
//
// The billable page adds the billable packet rate as a pink series per half,
// in a scale group of its own so each curve reaches its own peak. The renderer
// takes a list of series per half, so the packet series needs no other change
// here. Total traffic has no packet counters, so that page draws bytes only.

// directionAvailable reports whether the provider sends the per-direction
// block. A provider that predates it leaves Traffic.Directions nil, which is
// what keeps the pages out of the strip.
func (m *topModel) directionAvailable() bool {
	return m.snap != nil && m.snap.Traffic != nil && m.snap.Traffic.Directions != nil
}

// directionGroups names the two scale groups of a page. Each half eases on its
// own peak: upload is a fraction of download on most links, and one shared
// height would flatten the smaller curve to nothing.
func directionGroups(page string) (up, down string) {
	return page + " upload", page + " download"
}

// directionData is what a direction page draws: the upload and download
// histories for one quantity, the time of the newest sample and its spacing.
// It also returns the packet histories (packet rates) for billable traffic;
// nil when the provider does not report them. ok is false for a provider that
// predates the block.
func (m *topModel) directionData(billable bool) (up, down []float64, pUp, pDown []float64, newest time.Time, interval time.Duration, ok bool) {
	if !m.directionAvailable() {
		return nil, nil, nil, nil, time.Time{}, 0, false
	}
	interval = time.Second
	if m.snap.Rate.HistoryIntervalSeconds > 0 {
		interval = time.Duration(m.snap.Rate.HistoryIntervalSeconds * float64(time.Second))
	}
	d := m.snap.Traffic.Directions
	if billable {
		up, down = d.BillableTx.HistoryBps, d.BillableRx.HistoryBps
	} else {
		up, down = d.TotalTx.HistoryBps, d.TotalRx.HistoryBps
	}
	// Pull the billable packet histories from the provider's Traffic.Packets
	// block. Packets exist only for billable traffic, so the total page gets
	// none and the packet series is nil there.
	if m.snap.Traffic != nil && m.snap.Traffic.Packets != nil && billable {
		pp := m.snap.Traffic.Packets
		pUp, pDown = pp.BillableTx.HistoryPps, pp.BillableRx.HistoryPps
	}
	return up, down, pUp, pDown, m.historyNewest(interval), interval, true
}

// billablePageAvailable offers the billable direction page when the provider
// reports the block, or when blend style has combined history to draw.
func (m *topModel) billablePageAvailable(tui.Rect) bool {
	return m.directionAvailable() || (m.isBlendStyle() && m.blendTrafficAvailable())
}

// totalPageAvailable offers the total direction page on the same condition.
func (m *topModel) totalPageAvailable(tui.Rect) bool {
	return m.directionAvailable() || (m.isBlendStyle() && m.blendTrafficAvailable())
}

// wireRatioMinBps is the billable rate below which the wire ratio is not shown:
// on a nearly idle provider it is mostly handshakes and pings.
const wireRatioMinBps = 1024

// wireRatio is the bytes the provider moved for each billable byte, both
// directions together, over the samples the graph window holds.
func (m *topModel) wireRatio() (float64, bool) {
	if !m.directionAvailable() {
		return 0, false
	}
	_, _, _, _, _, interval, ok := m.directionData(false)
	if !ok || interval <= 0 {
		return 0, false
	}
	n := int(m.remoteWindow() / interval)
	d := m.snap.Traffic.Directions
	sum := func(h []float64) (total float64) {
		for _, v := range h[max(0, len(h)-n):] {
			total += v
		}
		return total
	}
	billable := sum(d.BillableTx.HistoryBps) + sum(d.BillableRx.HistoryBps)
	samples := min(n, len(d.BillableTx.HistoryBps))
	if samples == 0 || billable < wireRatioMinBps*float64(samples) {
		return 0, false
	}
	return (sum(d.TotalTx.HistoryBps) + sum(d.TotalRx.HistoryBps)) / billable, true
}

// withWireRatio adds the wire ratio to a Total panel title when the whole of it
// fits in a box of the given width, so it is never cut into a wrong number.
func (m *topModel) withWireRatio(title string, width int) string {
	r, ok := m.wireRatio()
	if !ok {
		return title
	}
	sep, times := " · ", "×"
	if m.theme.ASCII {
		sep, times = " - ", "x"
	}
	out := fmt.Sprintf("%s%swire %.1f%s billable", title, sep, r, times)
	if len([]rune(out))+4 > width {
		return title
	}
	return out
}

// drawBillablePage paints the billable direction page.
func (m *topModel) drawBillablePage(b *tui.Buffer, content tui.Rect) {
	m.drawDirectionPage(b, content, "billable", "Billable", true)
}

// drawTotalPage paints the total direction page.
func (m *topModel) drawTotalPage(b *tui.Buffer, content tui.Rect) {
	m.drawDirectionPage(b, content, "total", "Total", false)
}

// drawDirectionPage paints one direction page inside the content rectangle.
func (m *topModel) drawDirectionPage(b *tui.Buffer, content tui.Rect, id, title string, billable bool) {
	if m.isBlendStyle() {
		m.drawBlendDirectionPage(b, content, billable)
		return
	}
	th := m.theme
	if !billable {
		title = m.withWireRatio(title, content.W)
	}
	box := tui.DrawBox(b.Sub(content), title, th.Frame, th.Border, th.Accent, th.ASCII)
	m.record("box:"+id, content)
	m.drawDirectionChart(box, id, billable, false)
}

// drawDirectionChart draws the mirrored upload and download chart for one
// quantity into box, which the caller has framed. The Billable and Total pages
// use it, and so does the Overview. solid fills the area under the byte curves.
func (m *topModel) drawDirectionChart(box *tui.Buffer, id string, billable, solid bool) {
	th := m.theme
	up, down, pUp, pDown, newest, interval, ok := m.directionData(billable)
	if !ok {
		msg := "waiting for the provider"
		if m.conn == topDisconnected {
			msg = "no data: " + m.lastErr
		}
		m.drawWatermark(box, 1)
		box.Put(tui.Truncate(msg, box.Width(), th.ASCII), 0, 0, th.Dim)
		return
	}
	if len(up) == 0 && len(down) == 0 {
		// A new provider sends the block before its first sample. The chart's
		// own empty state names the Remote panel, so the page says its piece.
		m.drawWatermark(box, 1)
		box.Put(tui.Truncate("waiting for the first direction samples", box.Width(), th.ASCII), 0, 0, th.Dim)
		return
	}
	if m.directionScales == nil {
		m.directionScales = map[string]*remoteScale{}
	}
	bytesStyle, packetStyle := remotePalette(th)
	upGroup, downGroup := directionGroups(id)
	chart := remoteChart{
		Up: []remoteSeries{
			{Label: "upload", Style: bytesStyle, Group: upGroup, Values: up},
		},
		Down: []remoteSeries{
			{Label: "download", Style: bytesStyle, Group: downGroup, Values: down},
		},
		Now:      m.now(),
		Newest:   newest,
		Interval: interval,
		Window:   m.remoteWindow(),
		Scales:   m.directionScales,
		Solid:    solid,
		ASCII:    th.ASCII,
		Dim:      th.Dim,
		Text:     th.Accent,
	}
	// Add the pink packet series on billable pages only, and only when the
	// provider reports them (nil Packets means no pink and no packet figure).
	if billable && m.snap.Traffic != nil && m.snap.Traffic.Packets != nil {
		chart.Up = append(chart.Up, remoteSeries{
			Label:   "",
			Style:   packetStyle,
			Group:   upGroup + " packets",
			Glyph:   '+',
			Packets: true,
			Values:  pUp,
		})
		chart.Down = append(chart.Down, remoteSeries{
			Label:   "",
			Style:   packetStyle,
			Group:   downGroup + " packets",
			Glyph:   '+',
			Packets: true,
			Values:  pDown,
		})
	}
	drawRemoteChart(box, chart)
}

// drawOverviewDirection draws one Overview graph box: a frame titled with the
// window, and the mirrored upload and download chart filled solid inside it.
func (m *topModel) drawOverviewDirection(b *tui.Buffer, name, id string, billable bool, sr topSeries) {
	th := m.theme
	title := m.throughputTitle(name, sr)
	if !billable {
		title = m.withWireRatio(title, b.Width())
	}
	box := tui.DrawBox(b, title, th.Frame, th.Border, m.hoverStyle("title:graph", th.Accent), th.ASCII)
	m.drawDirectionChart(box, "overview "+id, billable, true)
}

// directionHasSamples reports whether the Overview can draw its graphs from the
// direction block: the block carries history, it is fresh enough to fill the
// window, and the zoom is the live one. The 1 hour and 24 hour zooms plot their
// own history, and a direction chart would show the last minutes under their
// title. A snapshot older than the window has nothing left to show, and the live
// traffic polls keep the old graph moving when snapshots stall.
func (m *topModel) directionHasSamples() bool {
	if !m.directionAvailable() || m.windowHours != 0 {
		return false
	}
	d := m.snap.Traffic.Directions
	if len(d.BillableTx.HistoryBps) == 0 && len(d.BillableRx.HistoryBps) == 0 {
		return false
	}
	// The newest sample is dated by the sample clock when the provider counts
	// its samples, and by the time the snapshot was accepted when it does not.
	newest, ok := m.sampleClock.at(m.snap.Rate.HistorySeq)
	if !ok {
		newest = m.snapAt
		if newest.IsZero() {
			newest = m.now()
		}
	}
	return m.now().Sub(newest) < m.remoteWindow()
}
