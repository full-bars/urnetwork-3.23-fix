package urnettools

import (
	"fmt"
	"time"

	"github.com/urnetwork/connect/internal/tui"
)

func (m *topModel) systemPageAvailable(_ tui.Rect) bool {
	if m.snap == nil {
		return false
	}
	r := m.snap.Resources
	return r.Host != nil || r.CPUSeconds != nil || r.RSSBytes != nil
}

func (m *topModel) drawSystemPage(b *tui.Buffer, content tui.Rect) {
	th := m.theme
	in := b.Sub(content)
	if in.Width() >= 3 && in.Height() >= 4 {
		in = tui.DrawBox(in, "System", th.Frame, th.Border, th.Accent, th.ASCII)
	}
	m.record("box:system", content)
	if !m.systemPageAvailable(content) {
		m.systemText(in, 0, "Waiting for resource readings", th.Dim)
		return
	}

	r := m.snap.Resources
	if r.Host == nil {
		m.systemText(in, 0, "Host readings unavailable", th.Dim)
		if in.Height() > 1 {
			m.drawSystemProcess(systemRows(in, 1, in.Height()-1))
		}
		return
	}

	if in.Width() >= 64 && in.Height() >= 3 {
		left := (in.Width() - 2) / 2
		m.drawSystemHost(in.Sub(tui.Rect{W: left, H: in.Height()}))
		m.drawSystemProcess(in.Sub(tui.Rect{X: left + 2, W: in.Width() - left - 2, H: in.Height()}))
		return
	}

	// Keep the CPU and process readings visible before giving space to trends.
	graphRows := min(in.Height(), max(in.Height()-8, 3))
	cpuRows := graphRows / 3
	processRows := graphRows - cpuRows
	m.drawSystemHostCPU(systemRows(in, 0, cpuRows))
	m.drawSystemProcess(systemRows(in, cpuRows, processRows))
	m.drawSystemMemory(systemRows(in, cpuRows+processRows, in.Height()-cpuRows-processRows))
}

func systemRows(b *tui.Buffer, y, h int) *tui.Buffer {
	return b.Sub(tui.Rect{Y: y, W: b.Width(), H: h})
}

func (m *topModel) drawSystemHost(b *tui.Buffer) {
	cpuRows := max(b.Height()-12, 1)
	m.drawSystemHostCPU(systemRows(b, 0, cpuRows))
	m.drawSystemMemory(systemRows(b, cpuRows, b.Height()-cpuRows))
}

func (m *topModel) drawSystemHostCPU(b *tui.Buffer) {
	label := "Host CPU"
	if cores := m.snap.Resources.Host.CPUCores; cores != nil {
		label = fmt.Sprintf("Host CPU (%d cores)", *cores)
	}
	m.drawSystemTrend(b, label, m.host.cpu, m.host.cpuAt, 1, systemPercent, m.theme.OK)
}

func (m *topModel) drawSystemProcess(b *tui.Buffer) {
	r := m.snap.Resources
	cpu := m.cpu.hist
	if r.CPUSeconds == nil {
		cpu = nil
	}
	rss, rssAt := m.rssHist, m.rssAt
	if r.RSSBytes == nil {
		rss, rssAt = nil, nil
	}
	th := m.theme
	if r.CPUSeconds == nil && r.RSSBytes == nil {
		m.systemText(b, 0, "Provider CPU and RSS unavailable", th.Dim)
		return
	}
	if r.CPUSeconds == nil {
		m.drawSystemTrend(b, "Provider RSS", rss, rssAt, 1, tui.Bytes, th.Graph)
		return
	}
	if r.RSSBytes == nil {
		m.drawSystemTrend(b, "Provider CPU", cpu, m.cpu.histAt, 1, systemPercent, th.OK)
		return
	}
	cpuRows := (b.Height() + 1) / 2
	m.drawSystemTrend(systemRows(b, 0, cpuRows), "Provider CPU", cpu, m.cpu.histAt, 1, systemPercent, th.OK)
	m.drawSystemTrend(systemRows(b, cpuRows, b.Height()-cpuRows), "Provider RSS", rss, rssAt, 1, tui.Bytes, th.Graph)
}

func systemPercent(f float64) string { return fmt.Sprintf("%.0f%%", f*100) }

func (m *topModel) systemText(b *tui.Buffer, row int, text string, style tui.Style) {
	b.Put(tui.Truncate(text, b.Width(), m.theme.ASCII), 0, row, style)
}

func (m *topModel) drawSystemTrend(b *tui.Buffer, label string, hist []float64, times []time.Time, floor float64, format func(float64) string, style tui.Style) {
	if b.Height() == 0 || b.Width() == 0 {
		return
	}
	if len(hist) == 0 {
		m.systemText(b, 0, label+"  -", style)
		return
	}

	// The shared renderer draws one upward half with its filled canvas. A
	// sample timestamps place host readings in the most recent minute.
	th := m.theme
	const window = time.Minute
	chart := remoteChart{
		Now: m.snapAt, Newest: m.snapAt, Interval: time.Second, Window: window, Times: times,
		Solid: true, ASCII: th.ASCII, noEase: true,
	}
	peak := remoteWindowPeak(chart, hist)
	current := label + "  " + format(hist[len(hist)-1])
	withPeak := current + "  peak " + format(peak)
	y := 1
	if tui.StringWidth(withPeak) <= b.Width() {
		m.systemText(b, 0, withPeak, style)
	} else {
		m.systemText(b, 0, current, style)
		if b.Height() >= 4 {
			m.systemText(b, y, "peak "+format(peak), th.Dim)
			y++
		}
	}

	rows := b.Height() - y
	if rows <= 0 || b.Width() < remoteMinWidth {
		return
	}
	scale := max(floor, peak)
	plotWidth := b.Width()
	top, middle, zero := format(scale), format(scale/2), format(0)
	// Label the same dot-space endpoints used by the canvas. At small heights
	// the top and zero labels take priority over the midpoint.
	if axis := 1 + max(tui.StringWidth(top), tui.StringWidth(middle), tui.StringWidth(zero)); rows >= 2 && plotWidth-axis >= remoteMinWidth {
		plotWidth -= axis
		b.Put(top, plotWidth+1, y, th.Dim)
		b.Put(zero, plotWidth+1, y+rows-1, th.Dim)
		if rows >= 4 {
			b.Put(middle, plotWidth+1, y+rows/2, th.Dim)
		}
	}
	chart.drawHalf(b.Sub(tui.Rect{W: plotWidth, H: b.Height()}),
		remoteChartLayout{upY: y, upRows: rows},
		[]remoteSeries{{Style: style, Values: hist}}, true, map[string]float64{"": scale})
}

func (m *topModel) drawSystemMemory(b *tui.Buffer) {
	host := m.snap.Resources.Host
	th := m.theme
	if host.MemTotalBytes == nil && host.MemAvailableBytes == nil && host.MemFreeBytes == nil &&
		host.CachedBytes == nil && host.BuffersBytes == nil && host.SwapTotalBytes == nil {
		m.systemText(b, 0, "Host memory unavailable", th.Dim)
		return
	}
	m.systemText(b, 0, "Host memory", th.Accent)
	rows := 1
	put := func(label string, value, total *uint64, text string) {
		if rows >= b.Height() {
			return
		}
		if text == "" {
			text = "-"
			if value != nil {
				text = tui.Bytes(float64(*value))
			}
		}
		if value == nil || total == nil || *total == 0 || b.Width() <= 11+tui.StringWidth(text) {
			m.systemText(b, rows, label+"  "+text, th.Dim)
		} else {
			tui.DrawBar(systemRows(b, rows, 1), tui.Bar{
				Label: label, Value: text, Frac: float64(*value) / float64(*total),
				LabelWidth: 9, LabelStyle: th.Dim, Fill: th.Graph, Empty: th.Dim,
			}, th.ASCII)
		}
		rows++
	}
	total := host.MemTotalBytes
	put("Total", total, total, "")
	put("Used", hostMemoryUsed(host), total, "")
	put("Available", host.MemAvailableBytes, total, "")
	put("Cached", host.CachedBytes, total, "")
	put("Free", host.MemFreeBytes, total, "")
	if host.BuffersBytes != nil {
		put("Buffers", host.BuffersBytes, total, "")
	}
	if host.SwapTotalBytes != nil && host.SwapFreeBytes != nil {
		// Swap used is configured swap minus free swap.
		maxSwap := *host.SwapTotalBytes
		used := maxSwap - min(maxSwap, *host.SwapFreeBytes)
		put("Swap", &used, &maxSwap, tui.Bytes(float64(used))+" / "+tui.Bytes(float64(maxSwap)))
	}
	if b.Height()-rows >= 3 && total != nil && host.MemAvailableBytes != nil {
		m.drawSystemTrend(systemRows(b, rows, b.Height()-rows), "Used history", m.host.used, m.host.usedAt, float64(*total), tui.Bytes, th.Graph)
	}
}
