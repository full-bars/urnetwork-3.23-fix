package main

import (
	"fmt"
	"strings"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/extender"
)

// extender_service_bytes.go shows every byte the extender moved, by service:
// the counts of extender/extender_byte_count.go as metrics and in the control
// reading. They stand beside the relayed bytes, which are unchanged, and none of
// them is a billable figure: the platform counts contracts, not these bytes.

type extenderServiceByteCounts map[extender.ExtenderByteKey]extender.ExtenderByteCount

func (c extenderServiceByteCounts) add(other extenderServiceByteCounts) {
	for key, count := range other {
		c[key] = c[key].Add(count)
	}
}

// byService sums the carriers and outbound of each service.
func (c extenderServiceByteCounts) byService() map[string]extender.ExtenderByteCount {
	services := map[string]extender.ExtenderByteCount{}
	for key, count := range c {
		services[key.Service] = services[key.Service].Add(count)
	}
	return services
}

// extenderServiceBytesReading is what one service moved: with the clients and
// peers that connected here, and on the connections the extender opened itself.
// In is what this host received and out what it sent.
type extenderServiceBytesReading struct {
	Service              string `json:"service"`
	IngressBytes         uint64 `json:"ingress_bytes"`
	EgressBytes          uint64 `json:"egress_bytes"`
	OutboundIngressBytes uint64 `json:"outbound_ingress_bytes,omitempty"`
	OutboundEgressBytes  uint64 `json:"outbound_egress_bytes,omitempty"`
	// everything the service moved, outbound included, across restarts
	LifetimeIngressBytes uint64 `json:"lifetime_ingress_bytes,omitempty"`
	LifetimeEgressBytes  uint64 `json:"lifetime_egress_bytes,omitempty"`
}

// serviceBytesReadings has a row for every service that moved anything, now or
// in the saved totals, in report order.
func serviceBytesReadings(live extenderServiceByteCounts, saved map[string]extenderBytesLifetime) []extenderServiceBytesReading {
	var out []extenderServiceBytesReading
	for _, service := range extender.ExtenderByteServices() {
		row := extenderServiceBytesReading{Service: service}
		for key, count := range live {
			switch {
			case key.Service != service:
			case key.Carrier == extender.ExtenderByteOutbound:
				row.OutboundIngressBytes += count.IngressBytes
				row.OutboundEgressBytes += count.EgressBytes
			default:
				row.IngressBytes += count.IngressBytes
				row.EgressBytes += count.EgressBytes
			}
		}
		row.LifetimeIngressBytes = saved[service].IngressBytes
		row.LifetimeEgressBytes = saved[service].EgressBytes
		if row != (extenderServiceBytesReading{Service: service}) {
			out = append(out, row)
		}
	}
	return out
}

func writeExtenderServiceByteMetrics(b *strings.Builder, counts extenderServiceByteCounts) {
	fmt.Fprintf(b, "# HELP urnet_extender_service_bytes_total Bytes the extender moved by service and carrier. Ingress was received by this host and egress sent. Carrier outbound is the connections the extender opened itself.\n")
	fmt.Fprintf(b, "# TYPE urnet_extender_service_bytes_total counter\n")
	var total extender.ExtenderByteCount
	for _, service := range extender.ExtenderByteServices() {
		for _, carrier := range extender.ExtenderByteCarriers() {
			count := counts[extender.ExtenderByteKey{Service: service, Carrier: carrier}]
			total = total.Add(count)
			labels := fmt.Sprintf("service=%s,carrier=%s", connect.PrometheusLabelValue(service), connect.PrometheusLabelValue(carrier))
			fmt.Fprintf(b, "urnet_extender_service_bytes_total{%s,direction=\"ingress\"} %d\n", labels, count.IngressBytes)
			fmt.Fprintf(b, "urnet_extender_service_bytes_total{%s,direction=\"egress\"} %d\n", labels, count.EgressBytes)
		}
	}
	fmt.Fprintf(b, "# HELP urnet_extender_all_bytes_total Every byte the extender moved, all services and carriers and its own outbound connections. Not a billable figure.\n")
	fmt.Fprintf(b, "# TYPE urnet_extender_all_bytes_total counter\n")
	fmt.Fprintf(b, "urnet_extender_all_bytes_total{direction=\"ingress\"} %d\n", total.IngressBytes)
	fmt.Fprintf(b, "urnet_extender_all_bytes_total{direction=\"egress\"} %d\n", total.EgressBytes)
}

// extenderTrafficLogInterval is how often the log records what the extender
// moved, so there is a history to read without a metrics collector.
const extenderTrafficLogInterval = 15 * time.Minute

type extenderTrafficLogState struct {
	at   time.Time
	last map[string]extenderBytesLifetime
}

// line returns the log line for the period since the last one, or "" when it is
// not due or nothing moved. The totals are the saved ones, so they carry across
// a replaced role.
func (s *extenderTrafficLogState) line(now time.Time, totals map[string]extenderBytesLifetime) string {
	if !s.at.IsZero() && now.Sub(s.at) < extenderTrafficLogInterval {
		return ""
	}
	first := s.at.IsZero()
	period := now.Sub(s.at)
	last := s.last
	s.at, s.last = now, totals
	if first {
		return ""
	}
	var relayed, own extenderBytesLifetime
	var parts []string
	for _, service := range extender.ExtenderByteServices() {
		moved := totals[service].minus(last[service])
		if moved.zero() {
			continue
		}
		if service == extender.ExtenderByteServiceForward {
			relayed = relayed.plus(moved)
			continue
		}
		own = own.plus(moved)
		parts = append(parts, fmt.Sprintf("%s %s", service, formatBytes(moved.IngressBytes+moved.EgressBytes)))
	}
	total := relayed.plus(own)
	if total.zero() {
		return ""
	}
	services := formatBytes(own.IngressBytes + own.EgressBytes)
	if len(parts) > 0 {
		services += " (" + strings.Join(parts, ", ") + ")"
	}
	return fmt.Sprintf("🌉 [extender] traffic last %s, all of it, not billable figures: relayed %s, services %s, total %s (received %s, sent %s)",
		period.Round(time.Minute), formatBytes(relayed.IngressBytes+relayed.EgressBytes), services,
		formatBytes(total.IngressBytes+total.EgressBytes), formatBytes(total.IngressBytes), formatBytes(total.EgressBytes))
}

// logExtenderTraffic is called on the manager tick, after the tally sample.
func (m *extenderManager) logExtenderTraffic(now time.Time) {
	_, totals := m.serviceBytesLifetime()
	if line := m.trafficLog.line(now, totals); line != "" {
		tlog("%s\n", line)
	}
}
