package urnettools

import (
	"time"

	"github.com/urnetwork/connect/internal/tui"
)

// The Remote panel (Page 4 Traffic and the Overview `r` panel) draws the
// mirrored transfer chart. When the provider reports Traffic.Directions, it
// renders the unified upload-above / download-below chart with bright Billable,
// dim Total, and pink Billable packets (when Traffic.Packets is present). For
// older providers that predate Traffic.Directions, it falls back to billable
// above and total below from remoteData.
//
// On the Overview page, the panel shares the graph band instead of taking a
// band of its own, so the layout of the rest of the screen is untouched. Key r
// shows and hides it.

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

// remotePalette is the pair of curve colors: bytes in the client app's green
// and packets in its pink, or the theme's own two roles where the theme carries
// no fixed palette. The pink is one value for every packet curve, so a theme
// lane can swap it in one place.
func remotePalette(th tui.Theme) (bytes, packets tui.Style) {
	if th.ASCII {
		return tui.Style{}, tui.Style{}
	}
	if th.Name == "colorblind" {
		return th.OK, th.Warn
	}
	if th.Name == "neon" {
		return tui.Style{FG: th.SeriesBytesFG}, tui.Style{FG: th.SeriesPacketsFG}
	}
	return tui.Style{FG: tui.Xterm(120)}, tui.Style{FG: tui.Xterm(213)}
}

// remoteChartData is what the panel draws this frame: the two halves, the time
// of the newest sample, the spacing between samples, and optional per-sample
// arrival timestamps when samples are stored in the client-side ring.
func (m *topModel) remoteChartData() (up, down []float64, newest time.Time, interval time.Duration, times []time.Time, ok bool) {
	s := m.snap
	if s == nil {
		return nil, nil, time.Time{}, 0, nil, false
	}
	interval = time.Second
	if s.Rate.HistoryIntervalSeconds > 0 {
		interval = time.Duration(s.Rate.HistoryIntervalSeconds * float64(time.Second))
	}
	// At the default poll of one second or slower, a provider that numbers its
	// history samples gives every sample one fixed time on the sample clock,
	// so the graph scrolls smoothly and never steps back.
	if t, ok := m.sampleClock.at(s.Rate.HistorySeq); ok && len(s.Rate.HistoryBps) > 0 && m.interval >= time.Second &&
		m.now().Sub(t) < m.remoteWindow() {
		up = s.Rate.HistoryBps
		if s.Traffic != nil {
			down = s.Traffic.TotalHistoryBps
		}
		return up, down, t, interval, nil, true
	}
	// The client-side ring records one fixed arrival time per sample so samples
	// are never re-dated when the wall clock crosses a second boundary between
	// polls; the provider's own ring is the fallback before the first traffic
	// poll lands.
	if len(m.trafficHistory.billable) > 0 {
		down = m.trafficHistory.total
		if s.Traffic == nil {
			down = nil
		}
		if len(m.trafficHistory.times) == len(m.trafficHistory.billable) {
			times = m.trafficHistory.times
			return m.trafficHistory.billable, down, times[len(times)-1], time.Second, times, true
		}
		return m.trafficHistory.billable, down, m.historyNewest(time.Second), time.Second, nil, true
	}
	up = s.Rate.HistoryBps
	if len(up) == 0 {
		return nil, nil, time.Time{}, 0, nil, false
	}
	if s.Traffic != nil {
		down = s.Traffic.TotalHistoryBps
	}
	return up, down, m.historyNewest(interval), interval, nil, true
}

// remoteData is what the panel draws this frame: the two halves, the time of
// the newest sample and the spacing between samples.
func (m *topModel) remoteData() (up, down []float64, newest time.Time, interval time.Duration, ok bool) {
	up, down, newest, interval, _, ok = m.remoteChartData()
	return up, down, newest, interval, ok
}

// drawRemote draws the Remote panel (Page 4 Traffic and Overview r panel) from
// the model alone. Providers with Traffic.Directions get the unified mirrored
// upload/download chart with packets; older providers fall back to billable
// above and total below.
func (m *topModel) drawRemote(b *tui.Buffer) {
	if m.currentGraphMode() == topGraphModeTide && m.directionAvailable() && b.Height() >= 8 {
		m.drawTidePair(b)
		return
	}
	if m.directionAvailable() {
		m.drawUnifiedDirectionChart(b, "remote", false)
		return
	}
	th := m.theme
	up, down, newest, interval, times, ok := m.remoteChartData()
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
	bytesStyle, _ := remotePalette(th)
	chart := remoteChart{
		Up:       []remoteSeries{{Label: "billable", Style: bytesStyle, Group: "billable", Values: up}},
		Now:      m.now(),
		Newest:   newest,
		Interval: interval,
		Times:    times,
		Window:   m.remoteWindow(),
		Scales:   m.remoteScales,
		ASCII:    th.ASCII,
		Dim:      th.Dim,
		Text:     th.Accent,
	}
	if len(down) > 0 {
		// Its own scale group: total traffic is billable plus everything else,
		// so one shared height would flatten the billable curve to nothing.
		chart.Down = []remoteSeries{{Label: "total", Style: bytesStyle, Group: "total", Values: down}}
	}
	drawRemoteChart(b, chart)
}
