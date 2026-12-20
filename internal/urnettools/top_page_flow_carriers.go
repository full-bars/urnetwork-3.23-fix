package urnettools

import (
	"fmt"
	"sort"
	"strings"

	"github.com/urnetwork/connect/internal/tui"
)

// flowMaxCarrierPairs is how many carrier lane pairs the wide page draws
// before it says "+N more".
const flowMaxCarrierPairs = 4

type flowCarrier struct {
	name    string
	in, out float64
}

// flowCarrierName turns a carrier id such as "tcp-443" into plain words such
// as "tcp 443". An unknown name stays as it is.
func flowCarrierName(name string) string {
	switch name {
	case "tcp-443", "udp-443", "udp-4053", "udp-53":
		return strings.ReplaceAll(name, "-", " ")
	}
	return name
}

// flowCarriers lists the carriers that have data, busiest first.
func (m *topModel) flowCarriers() []flowCarrier {
	if !m.hasExtender() || m.extender.Stale {
		return nil
	}
	var out []flowCarrier
	for _, c := range m.extender.CarrierBytes {
		if c.RateInBps == 0 && c.RateOutBps == 0 && c.LiveConns == 0 && c.ConnsTotal == 0 && c.IngressBytes == 0 && c.EgressBytes == 0 {
			continue
		}
		out = append(out, flowCarrier{name: flowCarrierName(c.Carrier), in: float64(c.RateInBps), out: float64(c.RateOutBps)})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].in+out[i].out > out[j].in+out[j].out })
	return out
}

// drawFlowGold draws the extender lanes below the balance bar: a CLIENTS box
// on the left, a URNETWORK box on the right and one gold lane pair per
// carrier between them. It returns the row after the last row it used.
func (m *topModel) drawFlowGold(in *tui.Buffer, g flowGeo, top int, r flowReading) int {
	th := m.theme
	carriers := m.flowCarriers()
	shown := min(len(carriers), flowMaxCarrierPairs)
	h := max(5, 2+2*shown)
	m.flowEndpoint(in, 0, top, g.lw, h, "CLIENTS", []string{"in filtered", "networks"}, th.Warn)
	m.flowEndpoint(in, g.rx, top, g.lw, h, "URNETWORK", []string{"platform"}, th.Warn)
	rightW := max(g.rx-g.hx-g.hw-3, 0)
	rightX := g.hx + g.hw + 2
	in.Put(tui.Truncate("relayed by extender,", rightW, th.ASCII), rightX, top, th.Warn)
	in.Put(tui.Truncate("bytes only", rightW, th.ASCII), rightX, top+h-1, th.Dim)
	if shown == 0 {
		in.Put("unavailable", g.lw+2, top+1, th.Dim)
		return top + h
	}
	rate := func(v float64) string { return flowRate(v, r.connStale) }
	labels := make([]string, 0, 2*shown)
	for _, c := range carriers[:shown] {
		labels = append(labels, c.name+" IN "+rate(c.in), c.name+" OUT "+rate(c.out))
	}
	for i, c := range carriers[:shown] {
		y := top + 1 + 2*i
		for k, rate := range []float64{c.in, c.out} {
			label := labels[2*i+k]
			dir := 1 - 2*k
			in.Put(label, g.lw+2, y+k, th.Warn)
			m.flowLane(in, g.lw+2+tui.StringWidth(label)+1, g.rx-1, y+k, rate, r.connStale, dir, th.Warn)
		}
	}
	if extra := len(carriers) - shown; extra > 0 {
		in.Put(fmt.Sprintf("+%d more", extra), g.lw+2, top+h-1, th.Dim)
	}
	return top + h
}

// drawFlowGoldCompact is the narrow form: one aggregate lane pair with the
// summed carrier rates, or "unavailable".
func (m *topModel) drawFlowGoldCompact(in *tui.Buffer, y int, r flowReading) {
	th := m.theme
	w := in.Width()
	// The long heading ends at column 18 and URNETWORK starts at w-10, so the
	// two share a row only from width 29. A narrower page drops the note.
	heading := "CLIENTS (filtered)"
	if w < 29 {
		heading = "CLIENTS"
	}
	in.Put(heading, 1, y, th.Warn)
	in.Put("URNETWORK", max(w-10, 1), y, th.Warn)
	carriers := m.flowCarriers()
	if len(carriers) == 0 {
		in.Put("Extender unavailable", 1, y+1, th.Dim)
		return
	}
	var inRate, outRate float64
	for _, c := range carriers {
		inRate += c.in
		outRate += c.out
	}
	m.flowLane(in, 1, w-2, y+1, inRate, r.connStale, 1, th.Warn)
	m.flowLane(in, 1, w-2, y+2, outRate, r.connStale, -1, th.Warn)
	in.Put(tui.Truncate("EXT IN "+flowRate(inRate, r.connStale)+"  OUT "+flowRate(outRate, r.connStale)+"  relayed by extender, bytes only", w-2, th.ASCII), 1, y+3, th.Warn)
}
