package urnettools

import (
	"fmt"
	"strings"
	"time"

	"github.com/urnetwork/connect/internal/tui"
)

// top_extender.go is the Extender box of `urnet-tools top`: whether the role is
// on, which ports are up, what each address family is doing, and whom it is
// helping right now and over time. It reads the same control-socket reading as
// `status`, fetched off the UI loop like the traffic counters, and is left out
// for a provider that cannot report it, so an older build shows no empty box.

// topExtenderSource is the optional source of the extender reading.
type topExtenderSource interface {
	FetchExtender(p Provider) ExtenderReading
}

func (socketTopSource) FetchExtender(p Provider) ExtenderReading {
	return ReadExtenderStatus(p)
}

// topExtenderRow is one line of the box.
type topExtenderRow struct {
	key   string
	value string
	level topLevel
}

// extenderBoxRows is the content of the box, with a level per row so a blocked
// port reads bad and a working family reads good. Empty when the provider could
// not report the extender.
func extenderBoxRows(r ExtenderReading, now time.Time) []topExtenderRow {
	return extenderBoxRowsFor(r, now, false)
}

// extenderBoxRowsFor is extenderBoxRows with the traffic rows drawn for an ASCII only
// theme when ascii is true.
func extenderBoxRowsFor(r ExtenderReading, now time.Time, ascii bool) []topExtenderRow {
	return extenderBoxRowsForHeight(r, now, ascii, -1)
}

// extenderBoxRowsForHeight is extenderBoxRowsFor for a box that can show maxRows
// rows; a negative maxRows sizes the list to its content. The ipv4 and ipv6 rows
// under a carrier are optional, and one row is kept for every carrier's total
// before any pair is drawn: a clipped pair hides the split of a carrier that is
// still named, while a clipped total hides the carrier.
func extenderBoxRowsForHeight(r ExtenderReading, now time.Time, ascii bool, maxRows int) []topExtenderRow {
	if r.Source != SourceControlSocket {
		return nil
	}
	if r.Stale {
		return []topExtenderRow{{"status", "provider not answering (last reading stale)", topWarn}}
	}
	if !r.Running {
		rows := []topExtenderRow{{"state", "OFF", topWarn}}
		rows = append(rows, topExtenderRow{"turn on", "urnet-tools extender on", topInfo})
		if r.Served.Lifetime > 0 {
			rows = append(rows, topExtenderRow{"served", extenderServedText(r.Served), topInfo})
		}
		return rows
	}

	state, level := strings.ReplaceAll(r.RoleState, "_", " "), topGood
	switch r.RoleState {
	case "tcp_unavailable":
		state, level = "tcp 443 blocked: NOT listed", topBad
	case "unavailable", "error":
		level = topBad
	case "starting":
		level = topInfo
	}
	rows := []topExtenderRow{{"state", state, level}}
	if d := r.Discovery; d != nil {
		level := topInfo
		switch d.State {
		case "running":
			level = topGood
			if d.Peers == 0 {
				level = topWarn
			}
		case "failed":
			level = topBad
		case "waiting":
			level = topWarn
		}
		value := d.State
		if d.State == "running" {
			value = fmt.Sprintf("%s %d peers %d feeds", d.State, d.Peers, d.FeedSubscribers)
			if d.MessagesAccepted != nil {
				value += fmt.Sprintf(" %d msgs", *d.MessagesAccepted)
			}
		}
		if d.State == "failed" && d.Failure != "" {
			value += ": " + d.Failure
		}
		rows = append(rows, topExtenderRow{"gossip", value, level})
	}

	// Keep each port on its own row: a single concatenated row is clipped in
	// the side panel, and discarding the port number makes both DNS ports alike.
	seen53 := false
	for _, port := range r.Ports {
		if port.Name == "dns 53" || port.Name == "udp 53" {
			seen53 = true
		}
		value, level := "bound", topGood
		if port.Disabled {
			value, level = "off by setting", topInfo
		} else if !port.Up {
			value, level = "DOWN", topWarn
			if strings.HasPrefix(port.Name, "tcp") {
				level = topBad
			}
			if text, informational := extenderPortReasonText(port.Reason); text != "" {
				if informational {
					value, level = text, topInfo
				} else {
					value = "DOWN: " + text
				}
			}
		}
		rows = append(rows, topExtenderRow{port.Name, value, level})
	}
	if !seen53 {
		// Older providers omit 53 when it is not bound; omission does not tell
		// us whether it was disabled, failed to bind, or is not supported.
		rows = append(rows, topExtenderRow{"dns 53", "not reported", topInfo})
	}

	for _, f := range r.Families {
		key := strings.ToLower(extenderFamilyName(f.IpVersion))
		switch f.State {
		case "activated":
			value := "ACTIVE"
			if f.Ip != "" {
				value += " " + f.Ip
			}
			rows = append(rows, topExtenderRow{key, value, topGood})
		case "held":
			rows = append(rows, topExtenderRow{key, "held: needs tcp 443", topBad})
		case "waiting":
			rows = append(rows, topExtenderRow{key, "waiting" + extenderNextTry(f, now), topInfo})
		default:
			value := "not active"
			if f.Detail != "" {
				value += ": " + f.Detail
			}
			rows = append(rows, topExtenderRow{key, value + extenderNextTry(f, now), topWarn})
		}
		for _, port := range f.Ports {
			level := topInfo
			// "left out" is the wording of older providers.
			if strings.Contains(port.State, "probe failed") || strings.Contains(port.State, "left out") {
				level = topWarn
			}
			rows = append(rows, topExtenderRow{key, port.Name + ": " + port.State, level})
		}
	}
	rows = append(rows, topExtenderRow{"clients", fmt.Sprintf("%d now", r.LiveClients), topInfo})
	// The traffic this extender relayed, one row per carrier that has carried any:
	// the bytes in from clients and out to them since the provider started.
	down, up := "↓", "↑"
	if ascii {
		down, up = "v", "^"
	}
	carriers := make([]ExtenderCarrierBytes, 0, len(r.CarrierBytes))
	for _, c := range r.CarrierBytes {
		if c.IngressBytes == 0 && c.EgressBytes == 0 && c.LiveConns == 0 {
			continue
		}
		carriers = append(carriers, c)
	}
	for i, c := range carriers {
		rows = append(rows, topExtenderRow{strings.ReplaceAll(c.Carrier, "-", ""),
			down + tui.Bytes(float64(c.IngressBytes)) + " " + up + tui.Bytes(float64(c.EgressBytes)), topInfo})
		if c.IngressBytesV4 == 0 && c.EgressBytesV4 == 0 && c.LiveConnsV4 == 0 &&
			c.IngressBytesV6 == 0 && c.EgressBytesV6 == 0 && c.LiveConnsV6 == 0 {
			continue
		}
		// The pair is optional: it is drawn only while the rows left still hold
		// one row for every carrier after this one.
		if 0 <= maxRows && len(rows)+2+len(carriers)-i-1 > maxRows {
			continue
		}
		rows = append(rows, topExtenderRow{"  ipv4",
			down + tui.Bytes(float64(c.IngressBytesV4)) + " " + up + tui.Bytes(float64(c.EgressBytesV4)), topInfo})
		rows = append(rows, topExtenderRow{"  ipv6",
			down + tui.Bytes(float64(c.IngressBytesV6)) + " " + up + tui.Bytes(float64(c.EgressBytesV6)), topInfo})
	}
	rows = append(rows, topExtenderRow{"served", extenderServedText(r.Served), topInfo})
	return rows
}

func extenderServedText(s ExtenderServed) string {
	return fmt.Sprintf("%d 24h %d 7d %d all", s.Last24h, s.Last7d, s.Lifetime)
}

func (m *topModel) hasExtender() bool {
	return m.extender.Source == SourceControlSocket
}

// extenderRows is the box height: every row plus the frame.
func (m *topModel) extenderRows() int {
	return len(extenderBoxRowsFor(m.extender, m.now(), m.theme.ASCII)) + 2
}

// wantExtender reports whether an extender reading should be fetched now and,
// if so, marks one in flight. It reads at the snapshot cadence at most: the
// state changes on the order of minutes, so asking faster gains nothing.
func (m *topModel) wantExtender(now time.Time) (gen int, p Provider, ok bool) {
	if m.extenderBusy || len(m.providers) == 0 {
		return 0, Provider{}, false
	}
	if !m.lastExtender.IsZero() && now.Sub(m.lastExtender) < max(m.interval, topSnapshotEvery) {
		return 0, Provider{}, false
	}
	m.extenderBusy = true
	m.lastExtender = now
	return m.gen, m.provider(), true
}

// retainExtenderReading keeps the last socket reading until the provider answers
// again. A provider that never answered remains hidden for old builds.
func retainExtenderReading(previous, next ExtenderReading) ExtenderReading {
	if next.Source != SourceControlSocket && previous.Source == SourceControlSocket {
		previous.Stale = true
		return previous
	}
	next.Stale = false
	return next
}

// applyExtender stores one reading. A reading fetched for an earlier provider
// selection is dropped.
func (m *topModel) applyExtender(gen int, reading ExtenderReading) {
	if gen != m.gen {
		return
	}
	m.extenderBusy = false
	for _, c := range reading.Carriers {
		m.carriers.push(m.now(), c.Carrier, c.Served)
	}
	reading = retainExtenderReading(m.extender, reading)
	m.extender = reading
	if m.cur < len(m.providerExt) {
		m.providerExt[m.cur] = reading
	}
}

func (m *topModel) drawExtender(b *tui.Buffer) {
	th := m.theme
	rows := extenderBoxRowsForHeight(m.extender, m.now(), th.ASCII, b.Height())
	if len(rows) == 0 {
		b.Put("no data", 0, 0, th.Dim)
		return
	}
	for y, row := range rows {
		if y >= b.Height() {
			return
		}
		col := 8
		if len(row.key) >= col {
			col = len(row.key) + 1
		}
		m.kvAt(b, col, y, row.key, row.value, m.style(row.level))
	}
}
