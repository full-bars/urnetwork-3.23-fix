package urnettools

import (
	"time"

	"github.com/urnetwork/connect/internal/tui"
)

// The Remote panel is the mirrored transfer chart, wired to the same provider
// history the throughput graphs draw. Billable traffic goes above the center
// line and total traffic below it, which is what the provider reports today:
// there is no separate upload and download counter and no packet counter, so
// the pink packet curve and the two halves per direction are left out rather
// than filled with made-up data. The renderer already takes a list of series
// per half, so those slot in unchanged once the provider reports them.
//
// The panel shares the graph band instead of taking a band of its own, so the
// layout of the rest of the screen is untouched. Key r shows and hides it.

const (
	// topRemoteRows is the box height the Remote panel asks for: a frame plus
	// eleven rows, which is enough for the legends, both plots and both peak
	// labels with a few rows of curve each.
	topRemoteRows = 13
	// topRemoteMinBand is the shortest graph band that holds the Remote panel
	// and still leaves the two throughput graphs their own minimum, so turning
	// the panel on never costs a graph.
	topRemoteMinBand = topRemoteRows + topTwoGraphsMinRows
)

// remoteSplit takes the Remote panel off the bottom of the graph band. With the
// panel hidden, or a band too short for both, the graphs keep the whole band.
func (m *topModel) remoteSplit(r tui.Rect) (graphs, remote tui.Rect, ok bool) {
	if !m.remote || r.H < topRemoteMinBand {
		return r, tui.Rect{}, false
	}
	rows := tui.SplitRows(r, tui.Flex(1), tui.Fixed(topRemoteRows))
	return rows[0], rows[1], true
}

// remotePalette derives the byte and packet curve styles from the active theme
// so every graph follows the selected theme rather than hard-coded indices.
func remotePalette(th tui.Theme) (bytes, packets tui.Style) {
	if th.ASCII {
		return tui.Style{}, tui.Style{}
	}
	bytes = th.BillableGraph.History
	if bytes == (tui.Style{}) {
		if th.SeriesBytesFG != (tui.Color{}) {
			bytes = tui.Style{FG: th.SeriesBytesFG}
		} else {
			bytes = th.Graph
		}
	}
	switch {
	case th.SeriesPacketsFG != (tui.Color{}):
		packets = tui.Style{FG: th.SeriesPacketsFG}
	default:
		packets = th.Warn
	}
	return bytes, packets
}

// remoteData is what the panel draws this frame: the two halves, the time of
// the newest sample and the spacing between samples.
func (m *topModel) remoteData() (up, down []float64, newest time.Time, interval time.Duration, ok bool) {
	s := m.snap
	if s == nil {
		return nil, nil, time.Time{}, 0, false
	}
	interval = time.Second
	if s.Rate.HistoryIntervalSeconds > 0 {
		interval = time.Duration(s.Rate.HistoryIntervalSeconds * float64(time.Second))
	}
	// At the default poll of one second or slower, a provider that numbers its
	// history samples gives every sample one fixed
	// time on the sample clock, so the graph scrolls smoothly and never steps
	// back. The client's own ring cannot do that: it adds a column per poll but
	// is dated by the wall second, and the two only agree by luck.
	if t, ok := m.sampleClock.at(s.Rate.HistorySeq); ok && len(s.Rate.HistoryBps) > 0 && m.interval >= time.Second &&
		m.now().Sub(t) < m.remoteWindow() {
		up = s.Rate.HistoryBps
		if s.Traffic != nil {
			down = s.Traffic.TotalHistoryBps
		}
		return up, down, t, interval, true
	}
	// The client-side ring carries one slot per second and marks missed
	// seconds as gaps; the provider's own ring is the fallback before the
	// first traffic poll lands.
	if len(m.trafficHistory.billable) > 0 {
		down = m.trafficHistory.total
		if s.Traffic == nil {
			down = nil
		}
		return m.trafficHistory.billable, down, m.now().Truncate(time.Second), time.Second, true
	}
	up = s.Rate.HistoryBps
	if len(up) == 0 {
		return nil, nil, time.Time{}, 0, false
	}
	if s.Traffic != nil {
		down = s.Traffic.TotalHistoryBps
	}
	return up, down, m.historyNewest(interval), interval, true
}

// drawRemote draws the Remote panel from the model alone.
func (m *topModel) drawRemote(b *tui.Buffer) {
	th := m.theme
	up, down, newest, interval, ok := m.remoteData()
	if !ok {
		msg := "waiting for the provider"
		if m.conn == topDisconnected {
			msg = "no data: " + m.lastErr
		}
		m.drawWatermark(b, 1)
		b.Put(tui.Truncate(msg, b.Width(), th.ASCII), 0, 0, th.Dim)
		return
	}
	if m.remoteScales == nil {
		m.remoteScales = map[string]*remoteScale{}
	}
	billStyle, _ := remotePalette(th)
	totalStyle := billStyle
	if !th.ASCII && th.TotalGraph.History != (tui.Style{}) {
		totalStyle = th.TotalGraph.History
	}
	chart := remoteChart{
		Up:       []remoteSeries{{Label: "billable", Style: billStyle, Colors: th.BillableGraph, Group: "billable", Values: up}},
		Now:      m.now(),
		Newest:   newest,
		Interval: interval,
		Window:   m.remoteWindow(),
		Scales:   m.remoteScales,
		ASCII:    th.ASCII,
		Symbols:  m.graph,
		Dim:      th.Dim,
		Text:     th.Accent,
		Peak:     th.BillableGraph.Peak,
		Zero:     th.BillableGraph.Zero,
	}
	if len(down) > 0 {
		// Its own scale group: total traffic is billable plus everything else,
		// so one shared height would flatten the billable curve to nothing.
		chart.Down = []remoteSeries{{Label: "total", Style: totalStyle, Colors: th.TotalGraph, Group: "total", Values: down}}
	}
	drawRemoteChart(b, chart)
}
