package urnettools

import (
	"fmt"
	"io"
	"time"

	"github.com/urnetwork/connect/internal/tui"
)

// ExtenderServiceBytes is what one extender service moved: the bytes on
// connections clients made to this host, the bytes on connections the extender
// opened itself, and the lifetime total of both. In is received by this host and
// out is sent by it, on both kinds of connection.
type ExtenderServiceBytes struct {
	Service              string `json:"service"`
	IngressBytes         uint64 `json:"ingress_bytes"`
	EgressBytes          uint64 `json:"egress_bytes"`
	OutboundIngressBytes uint64 `json:"outbound_ingress_bytes,omitempty"`
	OutboundEgressBytes  uint64 `json:"outbound_egress_bytes,omitempty"`
	LifetimeIngressBytes uint64 `json:"lifetime_ingress_bytes,omitempty"`
	LifetimeEgressBytes  uint64 `json:"lifetime_egress_bytes,omitempty"`
}

// extenderForwardService is the service that relays client traffic. Every other
// service is the extender's own work.
const extenderForwardService = "forward"

// byteFlow is a pair of byte counts seen from this host.
type byteFlow struct {
	in, out uint64
}

func (f byteFlow) add(o byteFlow) byteFlow { return byteFlow{f.in + o.in, f.out + o.out} }

func (f byteFlow) total() uint64 { return f.in + f.out }

func (s ExtenderServiceBytes) flow(lifetime bool) byteFlow {
	if lifetime {
		return byteFlow{s.LifetimeIngressBytes, s.LifetimeEgressBytes}
	}
	return byteFlow{s.IngressBytes + s.OutboundIngressBytes, s.EgressBytes + s.OutboundEgressBytes}
}

// extenderServiceFlows splits everything the extender moved into the relayed
// traffic and the extender's own services. The two add up to the total.
func extenderServiceFlows(services []ExtenderServiceBytes, lifetime bool) (relayed, own byteFlow) {
	for _, s := range services {
		if s.Service == extenderForwardService {
			relayed = relayed.add(s.flow(lifetime))
		} else {
			own = own.add(s.flow(lifetime))
		}
	}
	return relayed, own
}

func extenderServiceName(service string) string {
	if service == "other" {
		return "handshakes, other"
	}
	return service
}

// formatExtenderServiceBytes renders everything the extender moved. Its relayed
// row is larger than the Traffic table, which counts only the client side.
func formatExtenderServiceBytes(w io.Writer, r ExtenderReading) {
	if len(r.ServiceBytes) == 0 {
		return
	}
	row := func(name string, f byteFlow) {
		fmt.Fprintf(w, "    %-21s %10s %10s\n", name, formatBytes(float64(f.in)), formatBytes(float64(f.out)))
	}
	relayed, own := extenderServiceFlows(r.ServiceBytes, false)
	fmt.Fprintln(w, "  All extender traffic (client side plus the connections the extender opens):")
	fmt.Fprintf(w, "    %-21s %10s %10s\n", "", "received", "sent")
	row("relayed:", relayed)
	row("extender services:", own)
	for _, s := range r.ServiceBytes {
		if f := s.flow(false); s.Service != extenderForwardService && f.total() > 0 {
			row("  "+extenderServiceName(s.Service)+":", f)
		}
	}
	row("total:", relayed.add(own))
	if relayed, own := extenderServiceFlows(r.ServiceBytes, true); relayed.total()+own.total() > 0 {
		row("lifetime total:", relayed.add(own))
		if ms := r.ServiceBytesSinceUnixMs; ms > 0 {
			fmt.Fprintf(w, "    The lifetime total counts since %s.\n", time.UnixMilli(ms).UTC().Format("2006-01-02"))
		}
	}
}

// extenderServiceRows is the same split as three rows of the Extender box.
func extenderServiceRows(services []ExtenderServiceBytes, down, up string) []topExtenderRow {
	if len(services) == 0 {
		return nil
	}
	relayed, own := extenderServiceFlows(services, false)
	row := func(key string, f byteFlow) topExtenderRow {
		return topExtenderRow{key, down + tui.Bytes(float64(f.in)) + " " + up + tui.Bytes(float64(f.out)), topInfo}
	}
	return []topExtenderRow{row("relayed", relayed), row("services", own), row("total", relayed.add(own))}
}

// extenderServiceLine is the split for the Bytes page in the period it shows.
// It is empty when the provider sends no counts for that period.
func extenderServiceLine(r ExtenderReading, lifetime bool) string {
	relayed, own := extenderServiceFlows(r.ServiceBytes, lifetime)
	total := relayed.total() + own.total()
	if len(r.ServiceBytes) == 0 || (lifetime && total == 0) {
		return ""
	}
	line := fmt.Sprintf("both sides: relayed %s  extender services %s  total %s",
		tui.Bytes(float64(relayed.total())), tui.Bytes(float64(own.total())), tui.Bytes(float64(total)))
	if ms := r.ServiceBytesSinceUnixMs; lifetime && ms > 0 {
		line += "  since " + time.UnixMilli(ms).UTC().Format("2006-01-02")
	}
	return line
}
