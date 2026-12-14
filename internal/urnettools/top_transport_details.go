package urnettools

import (
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/urnetwork/connect/internal/tui"
)

const transportRateWidth = 12

// addTransportColumns preserves the traffic-rate column's 12-cell minimum.
// As width decreases, drop DATAGRAM RX drops, oldest, next retry, last error,
// failures and attempts in that order. At 80 columns the caller keeps the
// original four-column layout. A wholly absent column costs no space.
func addTransportColumns(table *tui.Table, rows []TransportWindowShare, live, prev *LiveTransports, span time.Duration, width int) {
	type extraColumn struct {
		title string
		align tui.Align
		value func(cur, prev *LiveTransport) string
	}
	columns := []extraColumn{
		{"attempts", tui.AlignRight, func(cur, prev *LiveTransport) string {
			return transportCounter(cur.Attempts, prev.Attempts, span)
		}},
		{"failures", tui.AlignRight, func(cur, prev *LiveTransport) string {
			return transportCounter(cur.Failures, prev.Failures, span)
		}},
		{"last error", tui.AlignLeft, func(cur, _ *LiveTransport) string {
			if cur.LastErrorClass != "" && cur.LastErrorStage != "" {
				return cur.LastErrorStage + "/" + cur.LastErrorClass
			}
			return cur.LastErrorClass
		}},
		{"next retry", tui.AlignRight, func(cur, _ *LiveTransport) string {
			if cur.NextRetryMS != nil && *cur.NextRetryMS > 0 && *cur.NextRetryMS < 1000 {
				return "<1s"
			}
			return transportDuration(cur.NextRetryMS)
		}},
		{"oldest session", tui.AlignRight, func(cur, _ *LiveTransport) string {
			return transportDuration(cur.OldestSessionMS)
		}},
		{"datagram RX drops", tui.AlignRight, func(cur, prev *LiveTransport) string {
			return transportCounter(cur.DatagramDrops, prev.DatagramDrops, span)
		}},
	}
	remaining := width - transportRateWidth
	remaining -= len(table.Columns) - 1
	for _, col := range table.Columns {
		remaining -= col.Width
	}
	var absent LiveTransport
	for _, col := range columns {
		values := make([]string, len(rows))
		hasValue := false
		cells := len(col.title)
		for i, row := range rows {
			cur := liveTransport(row.Kind, live)
			previous := liveTransport(row.Kind, prev)
			if previous == nil {
				previous = &absent
			}
			values[i] = col.value(cur, previous)
			hasValue = hasValue || values[i] != ""
			cells = max(cells, min(32, tui.StringWidth(values[i])))
		}
		if !hasValue {
			continue
		}
		if cells+1 > remaining {
			break
		}
		remaining -= cells + 1
		table.Columns = append(table.Columns, tui.Column{Title: col.title, Width: cells, Align: col.align})
		for i, value := range values {
			table.Rows[i].Cells = append(table.Rows[i].Cells, value)
		}
	}
}

func transportCounter(cur, prev *uint64, span time.Duration) string {
	if cur == nil {
		return ""
	}
	if prev == nil || *cur < *prev || span <= 0 {
		return strconv.FormatUint(*cur, 10) + " since start"
	}
	rate := float64(*cur-*prev) * float64(time.Minute) / float64(span)
	if rate > 0 && rate < .01 {
		return "<0.01/min"
	}
	if rate >= 100 {
		// Fixed notation: 'g' with three digits turns 1000 into 1e+03.
		return strconv.FormatFloat(rate, 'f', 0, 64) + "/min"
	}
	return strconv.FormatFloat(rate, 'g', 3, 64) + "/min"
}

func transportDuration(ms *int64) string {
	if ms == nil || *ms < 0 {
		return ""
	}
	return tui.Duration(time.Duration(min(*ms, math.MaxInt64/int64(time.Millisecond))) * time.Millisecond)
}

func hasTransportDetails(live *LiveTransports) bool {
	for _, kind := range transportKindOrder {
		if t := kind.pick(live); t != nil && (t.Attempts != nil || t.Failures != nil || t.LastErrorClass != "" ||
			t.OldestSessionMS != nil || t.NextRetryMS != nil || t.DatagramDrops != nil) {
			return true
		}
	}
	return false
}

// drawTransportHandshake shows the provider's end-to-end session tracker.
// Attempts and TLS outcomes count epochs, including rekeys. A verification
// opens a session only on its first verified epoch.
func drawTransportHandshake(b *tui.Buffer, y int, h *SnapshotHandshake, th tui.Theme) {
	if h == nil || y >= b.Height() {
		return
	}
	type count struct {
		label string
		value *int64
	}
	lines := [][]count{
		{{"attempts", h.Attempts}, {"TLS ok", h.TLSOK}, {"TLS failed", h.TLSFailed}},
		{{"identity verified", h.Verified}, {"identity failed", h.IdentityFailed}},
		{{"PQE sessions", h.PQE}, {"no-PQE sessions", h.NoPQE}},
	}
	var curves []count
	for _, curve := range h.Curves {
		if curve.Curve == "" || curve.Count == nil {
			continue
		}
		label := curve.Curve
		if len(curves) == 0 {
			label = "TLS curves: " + label
		}
		curves = append(curves, count{label, curve.Count})
	}
	lines = append(lines, curves)
	heading := false
	for _, line := range lines {
		x := 0
		for _, entry := range line {
			if entry.value == nil {
				continue
			}
			if !heading {
				b.Put(tui.Truncate("E2E handshake since start", b.Width(), th.ASCII), 0, y, th.Accent)
				y++
				heading = true
			}
			item := fmt.Sprintf("%s %d", entry.label, *entry.value)
			if x > 0 && x+3+tui.StringWidth(item) > b.Width() {
				y++
				x = 0
			}
			if y >= b.Height() {
				return
			}
			if x > 0 {
				x += 3
			}
			x = b.Put(tui.Truncate(item, b.Width()-x, th.ASCII), x, y, th.Dim)
		}
		if x > 0 {
			y++
		}
	}
}
