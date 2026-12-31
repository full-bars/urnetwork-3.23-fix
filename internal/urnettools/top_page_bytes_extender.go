package urnettools

import (
	"fmt"
	"math"
	"time"

	"github.com/urnetwork/connect/internal/tui"
)

// The extender block of the Bytes page. One bar per port shows how much that port has
// relayed, scaled to the busiest port and split into IPv4 and IPv6 by color. A
// headline above them gives the total and the rate now, and one stacked bar for
// all ports gives the overall IPv4 and IPv6 share. e switches the counts between
// the provider's lifetime totals and what it has relayed since it started.

// carrierFlow is one port's bytes in the counting period shown.
type carrierFlow struct {
	in, out, in4, in6, out4, out6 uint64
}

func (f carrierFlow) total() uint64 { return f.in + f.out }

func (f carrierFlow) add(o carrierFlow) carrierFlow {
	return carrierFlow{f.in + o.in, f.out + o.out, f.in4 + o.in4, f.in6 + o.in6, f.out4 + o.out4, f.out6 + o.out6}
}

// v4Share is the IPv4 part of the bytes whose family is known, 0 to 1. ok is
// false when no byte has a family.
func (f carrierFlow) v4Share() (share float64, ok bool) {
	v4, v6 := f.in4+f.out4, f.in6+f.out6
	if v4+v6 == 0 {
		return 0, false
	}
	return float64(v4) / float64(v4+v6), true
}

// parts is the IPv4 and IPv6 parts of all the bytes, each 0 to 1. A connection
// with no known family counts only in the total, so the two can add up to
// less than 1. The rest is unclassified.
func (f carrierFlow) parts() (v4, v6 float64) {
	t := f.total()
	if t == 0 {
		return 0, 0
	}
	v4 = min(float64(f.in4+f.out4)/float64(t), 1)
	v6 = min(float64(f.in6+f.out6)/float64(t), 1-v4)
	return v4, v6
}

// bytesLifetimeAvailable reports whether the provider sends saved lifetime
// totals for its carriers.
func (m *topModel) bytesLifetimeAvailable() bool {
	if m.extender.CarrierBytesSinceUnixMs > 0 {
		return true
	}
	for _, c := range m.extender.CarrierBytes {
		if c.LifetimeIngressBytes+c.LifetimeEgressBytes > 0 {
			return true
		}
	}
	return false
}

// bytesShowsLifetime is the counting period the page draws: the lifetime totals
// unless the operator pressed e or the provider sends none.
func (m *topModel) bytesShowsLifetime() bool {
	return !m.bytesSinceStart && m.bytesLifetimeAvailable()
}

// carrierFlowOf is a carrier's bytes for the period the page shows.
func carrierFlowOf(c ExtenderCarrierBytes, lifetime bool) carrierFlow {
	if lifetime {
		return carrierFlow{c.LifetimeIngressBytes, c.LifetimeEgressBytes,
			c.LifetimeIngressBytesV4, c.LifetimeIngressBytesV6, c.LifetimeEgressBytesV4, c.LifetimeEgressBytesV6}
	}
	return carrierFlow{c.IngressBytes, c.EgressBytes, c.IngressBytesV4, c.IngressBytesV6, c.EgressBytesV4, c.EgressBytesV6}
}

// stackedBar draws a bar of width cells that is frac full, its filled part split
// into IPv4 (first), IPv6 and the rest, whose family is not known, by the parts
// v4 and v6 (each 0 to 1). A bar that is not empty always shows at least one
// filled cell.
func (m *topModel) stackedBar(box *tui.Buffer, x, y, width int, frac, v4, v6 float64) {
	if width <= 0 {
		return
	}
	th := m.theme
	full, v6c, unknown, empty := '█', '▓', '▒', '░'
	if th.ASCII {
		full, v6c, unknown, empty = '#', '=', ':', '.'
	}
	v4Style := tui.Style{FG: th.SeriesBytesFG}
	v6Style := tui.Style{FG: th.SeriesV6FG}
	filled := int(math.Round(float64(width) * min(max(frac, 0), 1)))
	if frac > 0 && filled == 0 {
		filled = 1
	}
	n4 := min(int(math.Round(float64(filled)*v4)), filled)
	n6 := min(int(math.Round(float64(filled)*v6)), filled-n4)
	for i := 0; i < width; i++ {
		switch {
		case i < n4:
			box.Set(x+i, y, tui.Cell{Rune: full, Style: v4Style})
		case i < n4+n6:
			box.Set(x+i, y, tui.Cell{Rune: v6c, Style: v6Style})
		case i < filled:
			box.Set(x+i, y, tui.Cell{Rune: unknown, Style: th.Dim})
		default:
			box.Set(x+i, y, tui.Cell{Rune: empty, Style: th.Dim})
		}
	}
}

// drawBytesExtender draws the extender block from row y down: the headline, the
// bar of all ports and one row per port. Every port gets a row, including the
// ones that have moved nothing. Nothing is drawn when the extender is off or its
// reading is missing. It returns the first row below the block.
func (m *topModel) drawBytesExtender(box *tui.Buffer, y int) int {
	r := m.extender
	if !m.hasExtender() || !r.Running || len(r.CarrierBytes) == 0 {
		return y
	}
	th := m.theme
	w, h := box.Width(), box.Height()
	if y >= h || w < 20 {
		return y
	}
	lifetime := m.bytesShowsLifetime()
	flows := make([]carrierFlow, len(r.CarrierBytes))
	var all carrierFlow
	var rate, busiest uint64
	for i, c := range r.CarrierBytes {
		flows[i] = carrierFlowOf(c, lifetime)
		all = all.add(flows[i])
		rate += c.RateInBps + c.RateOutBps
		busiest = max(busiest, flows[i].total())
	}

	period := "since start"
	if lifetime {
		period = "lifetime"
	}
	// Headline: what the extender has relayed and how fast it moves now.
	box.Put(tui.Truncate("Extender "+period, w, th.ASCII), 0, y, th.Accent)
	x := len("Extender "+period) + 2
	if head := tui.Bytes(float64(all.total())) + " relayed"; x < w {
		box.Put(tui.Truncate(head, w-x, th.ASCII), x, y, tui.Style{})
		x += len(head) + 2
	}
	if now := "now " + tui.Rate(float64(rate)); x < w {
		box.Put(tui.Truncate(now, w-x, th.ASCII), x, y, tui.Style{})
	}
	y++
	// Rows go to the ports first. The notes and the all-ports bar are drawn only
	// while every port still has its row after them.
	n := len(r.CarrierBytes)
	showNote := h-y >= n+1
	showAll := h-y >= n+5
	if showNote {
		note := "counted since the provider started"
		if lifetime {
			note = "saved across restarts"
			if ms := r.CarrierBytesSinceUnixMs; ms > 0 {
				note += ", counting since " + time.UnixMilli(ms).UTC().Format("2006-01-02")
			}
		}
		if m.bytesLifetimeAvailable() {
			if lifetime {
				note += "   e: since start"
			} else {
				note += "   e: lifetime"
			}
		}
		box.Put(tui.Truncate(note, w, th.ASCII), 0, y, th.Dim)
		y++
	}
	if showAll {
		y++
	}

	// One bar for every port together: the IPv4 and IPv6 share of what moved.
	nameW := len("all ports")
	for _, c := range r.CarrierBytes {
		nameW = max(nameW, tui.StringWidth(c.Carrier))
	}
	nameW = min(nameW, 12)
	if showAll {
		share, split := all.v4Share()
		box.Put(tui.Truncate("all ports", nameW, th.ASCII), 0, y, th.Dim)
		barW := min(w-nameW-1, 48)
		legend := ""
		if split {
			legend = familyLegend(share, th.ASCII)
		}
		if tui.StringWidth(legend) > w-nameW-1-10 {
			legend = ""
		}
		barW = min(barW, w-nameW-1-tui.StringWidth(legend))
		if all.total() > 0 {
			v4, v6 := all.parts()
			m.stackedBar(box, nameW+1, y, barW, 1, v4, v6)
		} else {
			m.stackedBar(box, nameW+1, y, barW, 0, 0, 0)
		}
		box.Put(legend, nameW+1+barW, y, th.Dim)
		y += 2
	}

	// One row per port: name, bar, total, rate, 30-minute trend, live count.
	const totalW, rateW, sparkW, liveW = 9, 11, 10, 8
	showSpark := w >= nameW+1+10+1+totalW+1+rateW+1+sparkW
	showLive := showSpark && w >= nameW+1+10+1+totalW+1+rateW+1+sparkW+1+liveW
	fixed := nameW + 1 + 1 + totalW + 1 + rateW
	if showSpark {
		fixed += 1 + sparkW
	}
	if showLive {
		fixed += 1 + liveW
	}
	barW := min(max(w-fixed, 6), 48)
	for i, c := range r.CarrierBytes {
		if y >= h {
			return y
		}
		f := flows[i]
		box.Put(tui.Truncate(c.Carrier, nameW, th.ASCII), 0, y, tui.Style{})
		frac := 0.0
		if busiest > 0 {
			frac = float64(f.total()) / float64(busiest)
		}
		v4, v6 := f.parts()
		m.stackedBar(box, nameW+1, y, barW, frac, v4, v6)
		x := nameW + 1 + barW + 1
		total := tui.Bytes(float64(f.total()))
		box.Put(total, x+totalW-tui.StringWidth(total), y, tui.Style{})
		x += totalW + 1
		rateStyle := th.Dim
		rateText := "idle"
		if bps := c.RateInBps + c.RateOutBps; bps > 0 {
			rateText, rateStyle = tui.Rate(float64(bps)), tui.Style{}
		}
		rateText = tui.Truncate(rateText, rateW, th.ASCII)
		box.Put(rateText, x+rateW-tui.StringWidth(rateText), y, rateStyle)
		x += rateW + 1
		if showSpark {
			if n := len(c.Minutes); n > 0 {
				vals := make([]uint64, 0, 30)
				for _, v := range c.Minutes[max(n-30, 0):] {
					vals = append(vals, uint64(v))
				}
				box.Put(tui.Spark(vals, sparkW, th.ASCII), x, y, th.Graph)
			}
			x += sparkW + 1
		}
		if showLive {
			box.Put(fmt.Sprintf("%d live", c.LiveConns), x, y, th.Dim)
		}
		y++
	}
	// The in and out split of the period, for the operator who wants it.
	if y+1 < h {
		box.Put(tui.Truncate(fmt.Sprintf("all ports: in %s  out %s", tui.Bytes(float64(all.in)), tui.Bytes(float64(all.out))), w, th.ASCII), 0, y+1, th.Dim)
		y += 2
		// Everything the extender moved. The bars above are the client side of the
		// relayed traffic only.
		if line := extenderServiceLine(r, lifetime); line != "" && y < h {
			box.Put(tui.Truncate(line, w, th.ASCII), 0, y, tui.Style{})
			y++
		}
	}
	return y
}

// familyLegend names the two colors of a stacked bar with their shares. A
// terminal without color or braille gets the glyph of each family too.
func familyLegend(v4Share float64, ascii bool) string {
	p4 := int(math.Round(v4Share * 100))
	if ascii {
		return fmt.Sprintf("  # ipv4 %d%%  = ipv6 %d%%", p4, 100-p4)
	}
	return fmt.Sprintf("  ipv4 %d%%  ipv6 %d%%", p4, 100-p4)
}

// familyBarRow draws a labelled stacked IPv4 and IPv6 bar of two byte counts at
// row y, then the counts and shares. The long form names both byte counts and
// is used while the bar keeps room, the short form gives the total and shares.
func (m *topModel) familyBarRow(box *tui.Buffer, y int, label string, v4, v6 uint64) {
	th := m.theme
	const labelW = 10
	w := box.Width()
	box.Put(tui.Truncate(label, labelW, th.ASCII), 0, y, th.Dim)
	share, split := familyShareOf(v4, v6)
	p4 := int(math.Round(share * 100))
	short := tui.Bytes(float64(v4 + v6))
	long := short
	if split {
		short += familyLegend(share, th.ASCII)
		mark4, mark6 := "ipv4 ", "ipv6 "
		if th.ASCII {
			mark4, mark6 = "# ipv4 ", "= ipv6 "
		}
		long = fmt.Sprintf("%s  %s%s (%d%%)  %s%s (%d%%)", tui.Bytes(float64(v4+v6)),
			mark4, tui.Bytes(float64(v4)), p4, mark6, tui.Bytes(float64(v6)), 100-p4)
	}
	text := long
	if w-labelW-1-tui.StringWidth(long)-1 < 12 {
		text = short
	}
	barW := min(w-labelW-1-tui.StringWidth(text)-1, 40)
	if barW < 6 {
		box.Put(tui.Truncate(text, w-labelW-1, th.ASCII), labelW+1, y, tui.Style{})
		return
	}
	frac := 1.0
	if v4+v6 == 0 {
		frac = 0 // nothing counted yet: an empty bar beside 0 B
	}
	v4Part, v6Part := 0.0, 0.0
	if split {
		v4Part, v6Part = share, 1-share
	}
	m.stackedBar(box, labelW+1, y, barW, frac, v4Part, v6Part)
	box.Put(text, labelW+1+barW+1, y, tui.Style{})
}

func familyShareOf(v4, v6 uint64) (share float64, ok bool) {
	if v4+v6 == 0 {
		return 0, false
	}
	return float64(v4) / float64(v4+v6), true
}
