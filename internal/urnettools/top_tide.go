package urnettools

import (
	"fmt"
	"math"
	"time"

	"github.com/urnetwork/connect/internal/tui"
)

// Both panels share a clock edge, even if painting crosses a second.
func (m *topModel) drawTidePair(b *tui.Buffer) int {
	now := m.now()
	rows := tui.SplitRows(b.Rect(), tui.Flex(1), tui.Flex(1))
	m.drawTide(b.Sub(rows[0]), "Billable", true, now)
	m.drawTide(b.Sub(rows[1]), "Total", false, now)
	return rows[1].Y
}

// Bucket boundaries stay fixed in time. A burst survives compression and
// advances exactly one cell when the clock enters the next bucket.
func tideBuckets(values []float64, newest, now time.Time, interval, step time.Duration, width int) ([]float64, float64) {
	cols := make([]float64, width)
	edge := now.UnixNano() / int64(step)
	peak := 0.0
	for i := len(values) - 1; i >= 0; i-- {
		x := width - 1 - int(edge-newest.UnixNano()/int64(step))
		if x < 0 {
			break
		}
		v := values[i]
		if x < width && v > cols[x] && !math.IsInf(v, 0) {
			cols[x] = v
			peak = max(peak, v)
		}
		newest = newest.Add(-interval)
	}
	return cols, peak
}

func (m *topModel) drawTide(b *tui.Buffer, title string, billable bool, now time.Time) {
	th := m.theme
	up, down, _, _, newest, interval, _ := m.directionData(billable)
	w, h := b.Width()-2, b.Height()-2
	if w < 40 || h < 2 || len(up)+len(down) == 0 {
		box := tui.DrawBox(b, title, th.Frame, th.Border, th.Accent, th.ASCII)
		m.drawDirectionChart(box, title, billable, true)
		return
	}
	window := m.remoteWindow()
	n := min(w, int(window/time.Second))
	step := (window + time.Duration(n) - 1) / time.Duration(n)
	left := (w - n) / 2
	box := tui.DrawBox(b, title, th.Frame, th.Border, m.hoverStyle("title:graph", th.Accent), th.ASCII)
	d := m.snap.Traffic.Directions
	tx, rx := d.TotalTx.NowBps, d.TotalRx.NowBps
	if billable {
		tx, rx = d.BillableTx.NowBps, d.BillableRx.NowBps
	}
	upper, lower := remotePalette(th)
	if th.Name == "default" && !th.ASCII {
		upper = tui.Style{FG: tui.Xterm(80)}
		lower = tui.Style{FG: tui.Xterm(215)}
	}
	a, c := "↑", "↓"
	if th.ASCII {
		a, c = "^", "v"
	}
	label := func(y int, key, u, v string) {
		first := " " + a + " " + u + "  "
		last := c + " " + v + " "
		x := w - tui.StringWidth(first+last)
		b.Put(" "+key, x-len(key)-1, y, th.Accent)
		b.Put(first, x, y, upper)
		b.Put(last, x+tui.StringWidth(first), y, lower)
	}
	rate := func(v float64) string { return tui.CompactRate(v, true) + "/s" }
	// Give indexed samples permanent coordinates. Poll jitter adjusts
	// the clock edge only, never the bucket containing an old burst.
	if seq := m.snap.Rate.HistorySeq; seq != 0 {
		origin := time.Unix(0, int64(seq)*int64(interval))
		now = origin.Add(now.Sub(newest))
		newest = origin
	}
	top, p := tideBuckets(up, newest, now, interval, step, n)
	bottom, q := tideBuckets(down, newest, now, interval, step, n)
	peak := func(v, live float64) string {
		if rate(v) == rate(live) {
			return "="
		}
		return rate(v)
	}
	wide := left >= 24 && h >= 8
	if !wide {
		label(0, "live", rate(tx), rate(rx))
		label(h+1, "peak", peak(p, tx), peak(q, rx))
	}
	span := fmt.Sprintf(" %ds ", int(window/time.Second))
	if w >= 48 {
		span = " history" + span
	}
	b.Put(span, 1, h+1, th.Dim)
	if wide {
		b.Put(" 1 second per column ", w-21, h+1, th.Dim)
	}
	// Even heights use the seam between rows as zero.
	half := h / 2
	if h%2 == 1 {
		box.Fill(tui.Rect{X: left, Y: half, W: n, H: 1}, th.Frame.H, th.Border)
	}
	for j, cols := range [][]float64{top, bottom} {
		style, scale, marks := upper, p, []rune("⣀⣤⣶⣿")
		y, dy := half-1, -1
		if j == 1 {
			style, scale, marks = lower, q, []rune("⠉⠛⠿⣿")
			y, dy = h-half, 1
		}
		if th.ASCII {
			marks = []rune(".:+#")
		}
		if left >= 12 {
			name := "Upload"
			if j == 1 {
				name = "Download"
			}
			if wide {
				mid := y + dy*(half/2)
				live := tx
				if j == 1 {
					live = rx
				}
				x := (left - 16) / 2
				box.Put(" "+name, x, mid-1, style)
				box.Put(" live "+rate(live), x, mid, th.Accent)
				box.Put(" peak "+peak(scale, live), x+n+left, mid+1, style)
				if scale > 0 {
					for k := len(cols) - 1; k >= 0; k-- {
						if cols[k] == scale {
							box.Put(fmt.Sprintf(" %ds ago", len(cols)-1-k), x+n+left, mid, th.Dim)
							break
						}
					}
				}
			} else {
				box.Put(name, left-11, y+dy*(half/2), style)
			}
			if !wide {
				box.Put("0", left+n+2, y, th.Dim)
				if half > 2 {
					box.Put("100%", left+n+2, y+dy*(half-1), th.Dim)
				}
			}
		}
		if scale == 0 {
			continue
		}
		fill := remoteDimStyle(style)
		for x, v := range cols {
			units := int(math.Ceil(v / scale * float64(half*4)))
			for k := 0; k < half && units > 0; k++ {
				cell := tui.Cell{Rune: marks[min(4, units)-1], Style: style}
				if units > 4 {
					cell.Style = fill
					if th.ASCII {
						cell.Rune = ':'
					} else {
						cell.Rune = '⣿'
					}
				}
				box.Set(left+x, y+dy*k, cell)
				units -= 4
			}
		}
	}
}
