package urnettools

import (
	"fmt"
	"strings"

	"github.com/urnetwork/connect/internal/tui"
)

func (m *topModel) drawFlowPage(b *tui.Buffer, content tui.Rect) {
	th := m.theme
	in := tui.DrawBox(b.Sub(content), "Flow", th.Frame, th.Border, th.Accent, th.ASCII)
	m.record("box:flow", content)
	w := in.Width()
	left := w * 35 / 100
	middle := w * 26 / 100
	midX := left + 1
	rightX := midX + middle + 1
	in.Put("Tunnel side", 1, 1, th.Dim)
	in.Put("Provider", midX+max((middle-8)/2, 0), 1, th.Dim)
	in.Put("Exit side", max(rightX, w-10), 1, th.Dim)
	core := tui.DrawBox(in.Sub(tui.Rect{X: midX, Y: 3, W: middle, H: 7}), "RELAY CORE", th.Frame, th.Border, th.Accent, th.ASCII)
	ext := tui.DrawBox(in.Sub(tui.Rect{X: midX, Y: 12, W: middle, H: 5}), "EXTENDER", th.Frame, th.Border, th.Accent, th.ASCII)
	up, down, _, _, _, _, ok := m.directionData(true)
	billUp, billDown := "-", "-"
	if ok && len(up) > 0 {
		billUp = tui.Rate(remoteAverage(up))
	}
	if ok && len(down) > 0 {
		billDown = tui.Rate(remoteAverage(down))
	}
	core.Put("upload  "+billUp, 0, 0, th.OK)
	core.Put("download  "+billDown, 0, 1, th.OK)
	if ok && len(up) > 0 && len(down) > 0 {
		marker, label := flowBalance(remoteAverage(up), remoteAverage(down))
		core.Put(fmt.Sprintf("[%s]", marker), 0, 3, th.Accent)
		core.Put(label, 0, 4, th.Dim)
	}
	ports := make([]string, 0, len(m.extender.Ports))
	for _, port := range m.extender.Ports {
		ports = append(ports, port.Name)
	}
	portLine := "ports: unavailable"
	if len(ports) > 0 {
		portLine = "ports: " + strings.Join(ports, ", ")
	}
	ext.Put(tui.Truncate(portLine, ext.Width(), th.ASCII), 0, 0, th.Dim)
	ext.Put("relayed by extender,", 0, 1, th.Warn)
	ext.Put("bytes only", 0, 2, th.Warn)
	extIn, extOut := "-", "-"
	if m.hasExtender() && len(m.extender.CarrierBytes) > 0 {
		var inRate, outRate float64
		for _, c := range m.extender.CarrierBytes {
			inRate += float64(c.RateInBps)
			outRate += float64(c.RateOutBps)
		}
		extIn, extOut = tui.Rate(inRate), tui.Rate(outRate)
	}
	rows := []struct {
		label, value string
		y            int
		right        bool
		style        tui.Style
	}{
		{"Billable toward exit", billUp, 3, true, th.OK},
		{"Billable toward tunnel", billDown, 7, false, th.OK},
		{"Extender from clients", extIn, 12, true, th.Warn},
		{"Extender to clients", extOut, 15, false, th.Warn},
	}
	for _, row := range rows {
		in.Put(tui.Truncate(row.label+"  "+row.value, max(left-1, 0), th.ASCII), 1, row.y, row.style)
		arrow := strings.Repeat("·", max(left-3, 0))
		if th.ASCII {
			arrow = strings.Repeat(".", max(left-3, 0))
		}
		if row.right {
			arrow += ">"
		} else {
			arrow = "<" + arrow
		}
		in.Put(arrow, 1, row.y+1, row.style)
		if row.y < 10 {
			n := max(w-rightX-2, 0)
			line := strings.Repeat("·", n)
			if th.ASCII {
				line = strings.Repeat(".", n)
			}
			if row.right {
				line += ">"
			} else {
				line = "<" + line
			}
			in.Put(line, rightX, row.y+1, row.style)
		}
	}
}

func flowBalance(up, down float64) (string, string) {
	pos := 5
	if up+down > 0 {
		pos = int(10*up/(up+down) + 0.5)
	}
	pos = max(0, min(10, pos))
	label := "balanced"
	if pos < 4 {
		label = "mostly download"
	} else if pos > 6 {
		label = "mostly upload"
	}
	return strings.Repeat("-", pos) + "|" + strings.Repeat("-", 10-pos), label
}
