package urnettools

import (
	"github.com/urnetwork/connect/internal/tui"
)

func (m *topModel) drawBytesPage(b *tui.Buffer, content tui.Rect) {
	th := m.theme
	box := tui.DrawBox(b.Sub(content), "Bytes", th.Frame, th.Border, th.Accent, th.ASCII)
	m.record("box:bytes", content)
	if !m.hasTraffic() {
		box.Put("waiting for traffic", 0, 0, th.Dim)
		return
	}
	tr := m.snap.Traffic
	put := func(y int, label, value string) {
		box.Put(tui.Truncate(label, box.Width(), th.ASCII), 0, y, th.Dim)
		if box.Width() > 20 {
			box.Put(tui.Truncate(value, box.Width()-20, th.ASCII), 20, y, tui.Style{})
		}
	}
	value := func(v *uint64) string {
		if v == nil {
			return "-"
		}
		return tui.Bytes(float64(*v))
	}
	put(0, "session billable", tui.Bytes(float64(tr.BillableBytes)))
	put(1, "session moved", tui.Bytes(float64(tr.TotalBytes)))
	put(2, "lifetime billable", value(tr.LifetimeBillableBytes))
	put(3, "lifetime moved", value(tr.LifetimeTotalBytes))
	if since := tr.LifetimeTrafficSince; since != nil && !since.IsZero() {
		box.Put(tui.Truncate("lifetime moved since "+since.UTC().Format("2006-01-02"), box.Width(), th.ASCII), 0, 4, th.Dim)
	}
	box.Put(tui.Truncate("proxy counter sums, restored history included", box.Width(), th.ASCII), 0, 5, th.Dim)
	fb := m.liveFamilyBytes
	if !fb.ok {
		box.Put("unavailable", 0, 6, th.Dim)
		m.drawBytesExtender(box, 8)
		return
	}
	m.familyBarRow(box, 6, "billable", fb.billableV4, fb.billableV6)
	m.familyBarRow(box, 7, "moved", fb.totalV4, fb.totalV6)
	box.Put(tui.Truncate("moved counts every socket byte, so it exceeds billable", box.Width(), th.ASCII), 0, 8, th.Dim)
	m.drawBytesExtender(box, 10)
}
