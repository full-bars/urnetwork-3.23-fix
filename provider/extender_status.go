package main

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/extender"
)

// extender_status.go is the one place that answers "is the extender working?".
// The health line, the control socket's `extender` command, and through it
// `urnet-tools extender status`, `status` and `top` all read the same
// extenderControlReading, so they can never disagree.

// What one address family is doing, in a word.
const (
	// the platform listed this host on this family
	extenderFamilyActivated = "activated"
	// the platform answered and said no
	extenderFamilyRefused = "refused"
	// the request failed (network, no public address, tcp not answering...)
	extenderFamilyFailed = "failed"
	// activation cannot be tried because tcp 443 is not bound
	extenderFamilyHeld = "held"
	// nothing tried yet: the direct slot has not signed in, or the first try is due
	extenderFamilyWaiting = "waiting"
)

// extenderPortReading is one carrier port: tcp 443, udp 443 (quic), dns 4053.
type extenderPortReading struct {
	Name     string `json:"name"`
	Up       bool   `json:"up"`
	Error    string `json:"error,omitempty"`
	Disabled bool   `json:"disabled,omitempty"`
	// Reason says why a port that is not up is down: address_in_use,
	// permission_denied, unknown or not_requested. Absent when the port is up,
	// disabled or the reason is not known. Older readers ignore it.
	Reason string `json:"reason,omitempty"`
}

// extenderFamilyPortReading reports listing state for a bound carrier.
type extenderFamilyPortReading struct {
	Name  string `json:"name"`
	State string `json:"state"`
}

// extenderFamilyReading is one address family's activation state.
type extenderFamilyReading struct {
	IpVersion int    `json:"ip_version"`
	State     string `json:"state"`
	Ip        string `json:"ip,omitempty"`
	// why it is not active, in the platform's or the system's words
	Detail            string                      `json:"detail,omitempty"`
	Ports             []extenderFamilyPortReading `json:"ports,omitempty"`
	LastAttemptUnixMs int64                       `json:"last_attempt_unix_ms,omitempty"`
	NextAttemptUnixMs int64                       `json:"next_attempt_unix_ms,omitempty"`
	ExpireUnixMs      int64                       `json:"expire_unix_ms,omitempty"`
}

// extenderCarrierReading holds cumulative served and refused counts for one carrier.
type extenderCarrierReading struct {
	Carrier         string            `json:"carrier"`
	Served          uint64            `json:"served"`
	Refused         uint64            `json:"refused"`
	RefusalsByStage map[string]uint64 `json:"refusals_by_stage,omitempty"`
}

// extenderCarrierBytesReading is the relayed traffic of one carrier: the bytes
// this extender relayed on it, the rate now, the connections open now and
// opened since start, and the last 30 one minute buckets of ingress plus
// egress as whole KiB.
type extenderCarrierBytesReading struct {
	Carrier        string   `json:"carrier"`
	IngressBytes   uint64   `json:"ingress_bytes"`
	EgressBytes    uint64   `json:"egress_bytes"`
	RateInBps      uint64   `json:"rate_in_bps,omitempty"`
	RateOutBps     uint64   `json:"rate_out_bps,omitempty"`
	LiveConns      uint64   `json:"live_conns"`
	ConnsTotal     uint64   `json:"conns_total"`
	Minutes        []uint32 `json:"minutes,omitempty"`
	IngressBytesV4 uint64   `json:"ingress_bytes_v4,omitempty"`
	IngressBytesV6 uint64   `json:"ingress_bytes_v6,omitempty"`
	EgressBytesV4  uint64   `json:"egress_bytes_v4,omitempty"`
	EgressBytesV6  uint64   `json:"egress_bytes_v6,omitempty"`
	LiveConnsV4    uint64   `json:"live_conns_v4,omitempty"`
	LiveConnsV6    uint64   `json:"live_conns_v6,omitempty"`
	ConnsTotalV4   uint64   `json:"conns_total_v4,omitempty"`
	ConnsTotalV6   uint64   `json:"conns_total_v6,omitempty"`
	// What this carrier has relayed over the provider's lifetime, kept across
	// restarts (extender_bytes_tally.go). The reading's CarrierBytesSinceUnixMs
	// says when that count began.
	LifetimeIngressBytes   uint64 `json:"lifetime_ingress_bytes,omitempty"`
	LifetimeEgressBytes    uint64 `json:"lifetime_egress_bytes,omitempty"`
	LifetimeIngressBytesV4 uint64 `json:"lifetime_ingress_bytes_v4,omitempty"`
	LifetimeIngressBytesV6 uint64 `json:"lifetime_ingress_bytes_v6,omitempty"`
	LifetimeEgressBytesV4  uint64 `json:"lifetime_egress_bytes_v4,omitempty"`
	LifetimeEgressBytesV6  uint64 `json:"lifetime_egress_bytes_v6,omitempty"`
}

// extenderControlReading is the whole extender picture, and the JSON the
// control socket returns for `extender`.
type extenderControlReading struct {
	// Known is false for a provider too old to answer; urnet-tools reads it to
	// tell "off" from "this build has no extender status"
	Known         bool   `json:"known"`
	Setting       string `json:"setting"` // on or off, what the operator asked for
	SettingSource string `json:"setting_source,omitempty"`
	Running       bool   `json:"running"`
	RoleState     string `json:"role_state,omitempty"`
	OffReason     string `json:"off_reason,omitempty"`
	Note          string `json:"note,omitempty"`
	// Private is true when the running extender requires a shared secret.
	// SecretCount and SecretSource describe the configuration and never
	// carry a secret value.
	Private      bool   `json:"private,omitempty"`
	SecretCount  int    `json:"secret_count,omitempty"`
	SecretSource string `json:"secret_source,omitempty"`
	// PrivateExtenders are the operator's client-side private extender
	// overrides (addresses only; the secrets stay in memory and on disk).
	PrivateExtenders       []string `json:"private_extenders,omitempty"`
	PrivateExtendersSource string   `json:"private_extenders_source,omitempty"`
	PrivateExtendersError  string   `json:"private_extenders_error,omitempty"`
	// Activating is whether the direct slot has attached the activation loop
	Activating bool                  `json:"activating"`
	Ports      []extenderPortReading `json:"ports,omitempty"`
	DnsPorts   []int                 `json:"dns_ports,omitempty"`
	TcpRetries int64                 `json:"tcp_retries,omitempty"`
	// TcpBlockedSinceMs is when tcp 443 first failed to bind and has not bound
	// since (unix ms, 0 while it is bound). TcpHolder names the process that
	// held it when known.
	TcpBlockedSinceMs int64                   `json:"tcp_blocked_since_ms,omitempty"`
	TcpHolder         string                  `json:"tcp_holder,omitempty"`
	Families          []extenderFamilyReading `json:"families,omitempty"`
	// LiveClients is the connections open over every carrier right now
	LiveClients int `json:"live_clients"`
	// Served is requests served for clients (see extender_tally.go)
	Served          extenderTallyWindows     `json:"served"`
	RelayBytesIn    int64                    `json:"relay_bytes_in,omitempty"`
	RelayBytesOut   int64                    `json:"relay_bytes_out,omitempty"`
	RefusalsByStage map[string]uint64        `json:"refusals_by_stage,omitempty"`
	Carriers        []extenderCarrierReading `json:"carriers,omitempty"`
	// per-carrier relayed bytes, rates and minute history
	CarrierBytes []extenderCarrierBytesReading `json:"carrier_bytes,omitempty"`
	// CarrierBytesSinceUnixMs is when the saved lifetime byte totals began, 0
	// when the tally has not seen the extender yet.
	CarrierBytesSinceUnixMs int64 `json:"carrier_bytes_since_unix_ms,omitempty"`
	// ServiceBytes is every byte the extender moved, by service, and
	// ServiceBytesSinceUnixMs when its saved lifetime totals began.
	ServiceBytes            []extenderServiceBytesReading `json:"service_bytes,omitempty"`
	ServiceBytesSinceUnixMs int64                         `json:"service_bytes_since_unix_ms,omitempty"`
	Discovery               extenderDiscoverySnapshot     `json:"discovery"`
	// the router port mapping, nil when no role runs
	PortMapping *extenderPortMappingReading `json:"port_mapping,omitempty"`
}

func unixMs(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

// Reading gathers the current picture. Cheap enough for a status call and the
// health tick: it reads in-memory state and one small file at most.
func (m *extenderManager) Reading() extenderControlReading {
	on, source := extenderSetting(m.environ)
	reading := extenderControlReading{Known: true, Setting: "off", SettingSource: source, Discovery: extenderDiscoverySnapshot{Requested: extenderDiscoveryOn, State: extenderDiscoveryStateOff}}
	if mode, ok := globalControlState.get("extender_discovery"); ok && validExtenderDiscoveryMode(mode) {
		reading.Discovery.Requested = normalizeExtenderDiscoveryMode(mode)
	}
	if on {
		reading.Setting = "on"
	}
	if addrs, source := globalPrivateExtenders.Summary(); len(addrs) > 0 {
		reading.PrivateExtenders = addrs
		reading.PrivateExtendersSource = source
	}
	if errText := globalPrivateExtenders.LastError(); errText != "" {
		reading.PrivateExtendersError = errText
	}
	role := m.Role()
	if role == nil {
		reading.RoleState = extenderStateOff
		reading.OffReason = m.OffReason()
		reading.Served = m.tallyWindows()
		return reading
	}
	m.sampleTally()
	reading.Discovery = role.discoverySnapshot()
	snapshot := role.snapshot()
	reading.Running = true
	reading.RoleState = snapshot.State
	reading.Note = snapshot.Note
	reading.Private = snapshot.Private
	reading.SecretCount = snapshot.SecretCount
	reading.SecretSource = snapshot.SecretSource
	reading.TcpRetries = snapshot.TcpRetries
	reading.TcpBlockedSinceMs = unixMs(snapshot.TcpBlockedSince)
	reading.TcpHolder = snapshot.TcpHolder
	reading.DnsPorts = snapshot.DnsPorts
	reading.PortMapping = snapshot.PortMapping
	reading.LiveClients = snapshot.Connections
	reading.RelayBytesIn = snapshot.Stats.IngressByteCount
	reading.RelayBytesOut = snapshot.Stats.EgressByteCount
	if len(snapshot.RefusalCounts) != 0 {
		reading.RefusalsByStage = snapshot.RefusalCounts
	}
	for _, carrier := range extender.ExtenderCarrierPorts() {
		served := snapshot.CarrierServedCounts[carrier]
		var refused uint64
		stages := snapshot.CarrierRefusalCounts[carrier]
		for _, count := range stages {
			refused += count
		}
		var byStage map[string]uint64
		if len(stages) > 0 {
			byStage = stages
		}
		reading.Carriers = append(reading.Carriers, extenderCarrierReading{
			Carrier:         carrier,
			Served:          served,
			Refused:         refused,
			RefusalsByStage: byStage,
		})
	}
	bytesSince, bytesLifetime := m.bytesLifetime()
	if !bytesSince.IsZero() {
		reading.CarrierBytesSinceUnixMs = bytesSince.UnixMilli()
	}
	reading.CarrierBytes = carrierBytesReadings(snapshot.CarrierBytes, bytesLifetime)
	servicesSince, servicesLifetime := m.serviceBytesLifetime()
	reading.ServiceBytesSinceUnixMs = unixMs(servicesSince)
	reading.ServiceBytes = serviceBytesReadings(snapshot.ServiceBytes, servicesLifetime)
	reading.Served = m.tallyWindows()

	portUp := func(carrier string) (bool, string) {
		for _, up := range snapshot.Carriers {
			if up == carrier {
				return true, ""
			}
		}
		return false, snapshot.ListenErrors[carrier]
	}
	for _, port := range []struct{ name, carrier string }{
		{fmt.Sprintf("tcp %d", connect.ExtenderTcpPort), connect.ExtenderCarrierTcp},
		{fmt.Sprintf("udp %d", connect.ExtenderTcpPort), connect.ExtenderCarrierQuic},
		{fmt.Sprintf("dns %d", connect.ExtenderDnsPort), connect.ExtenderCarrierDns},
	} {
		up, listenError := portUp(port.carrier)
		if port.carrier == connect.ExtenderCarrierDns {
			up = slices.Contains(snapshot.DnsPorts, connect.ExtenderDnsPort)
		}
		disabled := role.config.disabledCarriers[port.name]
		if disabled {
			up, listenError = false, ""
		}
		reading.Ports = append(reading.Ports, extenderPortReading{Name: port.name, Up: up, Error: listenError, Disabled: disabled})
	}
	// no port: a row only while the carrier is offered
	webRtcUp, _ := portUp(connect.ExtenderCarrierWebRtc)
	if webRtcUp {
		reading.Ports = append(reading.Ports, extenderPortReading{Name: connect.ExtenderCarrierWebRtc, Up: true})
	}
	// dns 53 always has a row, so an operator can tell a disabled, a bound, a
	// failed and a never requested port apart.
	switch state := dns53State(snapshot); state {
	case "disabled":
		reading.Ports = append(reading.Ports, extenderPortReading{Name: "dns 53", Disabled: true})
	case "bound":
		reading.Ports = append(reading.Ports, extenderPortReading{Name: "dns 53", Up: true})
	case "pending":
		// nothing is known until the role finishes binding
	default:
		reading.Ports = append(reading.Ports, extenderPortReading{Name: "dns 53", Reason: state})
	}
	for _, dnsPort := range snapshot.DnsPorts {
		if dnsPort != connect.ExtenderDnsPort && dnsPort != connect.DefaultDnsPort {
			reading.Ports = append(reading.Ports, extenderPortReading{Name: fmt.Sprintf("dns %d", dnsPort), Up: true})
		}
	}
	tcpUp, _ := portUp(connect.ExtenderCarrierTcp)
	tcpDisabled := role.config.disabledCarriers[fmt.Sprintf("tcp %d", connect.ExtenderTcpPort)]

	activator := role.currentActivator()
	reading.Activating = activator != nil
	var families map[int]*connect.ExtenderFamilyActivationStatus
	if activator != nil {
		families = map[int]*connect.ExtenderFamilyActivationStatus{}
		for _, family := range activator.Status().Families {
			families[family.IpVersion] = family
		}
	}
	for _, ipVersion := range []int{4, 6} {
		family := families[ipVersion]
		if family == nil {
			// With no per-family api host (an IP-literal or single-label api
			// url) the activator posts once a cycle to the plain url and tracks
			// the outcome under family 0, until an answer names a family. That
			// one post covers both rows, so show its outcome on both.
			family = families[0]
		}
		familyReading := extenderFamilyReadingOf(ipVersion, family, activator != nil, tcpUp || webRtcUp, tcpDisabled, time.Now())
		familyReading.Ports = extenderFamilyPorts(reading.Ports, family, familyReading.State == extenderFamilyActivated)
		reading.Families = append(reading.Families, familyReading)
	}
	return reading
}

func extenderFamilyPorts(ports []extenderPortReading, family *connect.ExtenderFamilyActivationStatus, active bool) []extenderFamilyPortReading {
	var out []extenderFamilyPortReading
	for _, port := range ports {
		state := "not bound"
		if port.Disabled {
			state = "disabled by setting"
		} else if port.Up {
			state = "bound, not confirmed"
			fields := strings.Fields(port.Name)
			// webrtc is the one carrier with no port number
			webRtc := port.Name == connect.ExtenderCarrierWebRtc
			if active && family != nil && (len(fields) == 2 || webRtc) {
				if !extenderFamilyAnswerKnown(family) {
					// a family restored from a pacing record written before the
					// platform's answer was stored: the port is bound, and the
					// platform's view of it has not been checked since the restart
					state = "bound, not checked since restart"
				} else {
					number, carrier := 0, connect.ExtenderCarrierWebRtc
					if !webRtc {
						number, _ = strconv.Atoi(fields[1])
						carrier = map[string]string{"tcp": connect.ExtenderCarrierTcp, "udp": connect.ExtenderCarrierQuic, "dns": connect.ExtenderCarrierDns}[fields[0]]
					}
					accepted := slices.Contains(family.Carriers, carrier)
					if carrier == connect.ExtenderCarrierDns {
						accepted = accepted && slices.Contains(family.DnsPorts, number)
					}
					if accepted {
						state = "bound, accepted"
					}
					for _, refused := range family.RefusedCarriers {
						if refused.Carrier == carrier && refused.Port == number {
							state = "bound, probe failed"
						}
					}
				}
			}
		}
		out = append(out, extenderFamilyPortReading{Name: port.Name, State: state})
	}
	return out
}

// Whether the platform's answer about this family's carriers and ports is known:
// true after an answer in this process, and true when a stored pacing record
// carried it. False only for a family restored from an older pacing record,
// whose ports say they have not been checked since the restart.
func extenderFamilyAnswerKnown(family *connect.ExtenderFamilyActivationStatus) bool {
	return family.PortsKnown ||
		len(family.Carriers) != 0 ||
		len(family.DnsPorts) != 0 ||
		len(family.RefusedCarriers) != 0
}

func extenderFamilyReadingOf(ipVersion int, family *connect.ExtenderFamilyActivationStatus, attached bool, tcpUp bool, tcpDisabled bool, now time.Time) extenderFamilyReading {
	reading := extenderFamilyReading{IpVersion: ipVersion, State: extenderFamilyWaiting}
	if !attached {
		reading.Detail = "waiting for the direct slot to sign in"
		return reading
	}
	if family != nil {
		reading.LastAttemptUnixMs = unixMs(family.LastAttemptTime)
		reading.NextAttemptUnixMs = unixMs(family.NextAttemptTime)
		reading.ExpireUnixMs = unixMs(extenderListingExpiry(family))
	}
	switch {
	case family != nil && family.Activated && extenderListingExpired(family, now):
		// The activation flag stays set until a later failure clears it, but the
		// platform's signed listing has an expiry. Past it, this host is no longer
		// listed, so never show it as active.
		reading.State = extenderFamilyFailed
		reading.Detail = "the platform's listing of this host expired at " + clockLabel(extenderListingExpiry(family)) + " and has not been renewed"
	case family != nil && family.Activated:
		reading.State = extenderFamilyActivated
		if family.Ip.IsValid() {
			reading.Ip = family.Ip.String()
		}
	case !tcpUp && tcpDisabled:
		reading.State = extenderFamilyHeld
		reading.Detail = "tcp 443 is disabled by setting, so the platform cannot verify this host"
	case !tcpUp:
		reading.State = extenderFamilyHeld
		reading.Detail = "tcp 443 is not bound, so the platform cannot verify this host"
	case family != nil && family.LastRefused:
		reading.State = extenderFamilyRefused
		reading.Detail = family.LastError
	case family != nil && family.LastError != "":
		reading.State = extenderFamilyFailed
		reading.Detail = family.LastError
	}
	return reading
}

// extenderReadingWebRtcOffering reports whether the reading shows the webrtc
// carrier offering this host: it binds no port, but it can list and serve the
// host without tcp 443.
func extenderReadingWebRtcOffering(reading extenderControlReading) bool {
	for _, port := range reading.Ports {
		if port.Name == connect.ExtenderCarrierWebRtc && port.Up {
			return true
		}
	}
	return false
}

// formatExtenderHealthLine is the single line written with the periodic
// [health] lines.
func formatExtenderHealthLine(reading extenderControlReading, now time.Time) string {
	const tag = "🌉❤️ [health][extender]"
	if !reading.Known {
		return tag + " unavailable"
	}
	if !reading.Running {
		reason := reading.OffReason
		if reason == "" {
			reason = "not running"
		}
		return fmt.Sprintf("%s OFF: %s | served 24h %d, 7d %d, lifetime %d requests",
			tag, reason, reading.Served.Last24h, reading.Served.Last7d, reading.Served.Lifetime)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "%s %s", tag, strings.ReplaceAll(reading.RoleState, "_", " "))
	if reading.Private {
		fmt.Fprintf(&b, " (private mode, %d shared secret(s))", reading.SecretCount)
	}

	var ports []string
	tcpDown := false
	tcpDisabled := false
	webRtcUp := false
	for _, port := range reading.Ports {
		switch {
		case port.Disabled:
			ports = append(ports, port.Name+" disabled by setting")
		case port.Name == connect.ExtenderCarrierWebRtc && port.Up:
			// webrtc binds no port; it offers the host over the direct slot
			ports = append(ports, port.Name+" active")
		case port.Up:
			ports = append(ports, port.Name+" bound")
		case port.Error != "":
			ports = append(ports, fmt.Sprintf("%s DOWN (%s)", port.Name, port.Error))
		default:
			ports = append(ports, port.Name+" DOWN")
		}
		if port.Name == connect.ExtenderCarrierWebRtc && port.Up {
			webRtcUp = true
		}
		if strings.HasPrefix(port.Name, "tcp") && !port.Up {
			if port.Disabled {
				tcpDisabled = true
			} else {
				tcpDown = true
			}
		}
	}
	if len(ports) != 0 {
		b.WriteString(" | " + strings.Join(ports, ", "))
	}
	if tcpDown {
		if webRtcUp {
			b.WriteString(" | tcp 443 is down, but webrtc is offering this host and gets clients")
		} else {
			b.WriteString(" | tcp 443 is down, so this host is NOT listed and gets no clients")
		}
	} else if tcpDisabled {
		if webRtcUp {
			b.WriteString(" | tcp 443 is disabled by setting, but webrtc is offering this host")
		} else {
			b.WriteString(" | tcp 443 is disabled by setting, so this host is NOT listed")
		}
	}
	// the mapping is named only while it is on: an off mapping is the operator's choice
	if mapping := reading.PortMapping; mapping != nil && mapping.Enabled && mapping.State != "" {
		b.WriteString(" | port mapping: " + mapping.text())
	}

	for _, family := range reading.Families {
		name := extenderFamilyLabel(family.IpVersion)
		b.WriteString(" | ")
		switch family.State {
		case extenderFamilyActivated:
			fmt.Fprintf(&b, "%s ACTIVE", name)
			if family.Ip != "" {
				b.WriteString(" " + family.Ip)
			}
		case extenderFamilyHeld:
			if tcpDisabled {
				fmt.Fprintf(&b, "%s not active (held: tcp 443 disabled by setting)", name)
			} else {
				fmt.Fprintf(&b, "%s not active (held until tcp 443 is bound)", name)
			}
		case extenderFamilyWaiting:
			fmt.Fprintf(&b, "%s waiting", name)
			if family.Detail != "" {
				b.WriteString(" (" + family.Detail + ")")
			}
			b.WriteString(nextTryText(family, now))
		default:
			fmt.Fprintf(&b, "%s not active (%s)", name, family.State)
			if family.Detail != "" {
				b.WriteString(": " + family.Detail)
			}
			b.WriteString(nextTryText(family, now))
		}
		for _, port := range family.Ports {
			fmt.Fprintf(&b, "; %s %s", port.Name, port.State)
		}
	}

	fmt.Fprintf(&b, " | connections now %d, requests served 24h %d, 7d %d, lifetime %d",
		reading.LiveClients, reading.Served.Last24h, reading.Served.Last7d, reading.Served.Lifetime)
	return b.String()
}

func nextTryText(family extenderFamilyReading, now time.Time) string {
	if family.NextAttemptUnixMs == 0 {
		return ""
	}
	next := time.UnixMilli(family.NextAttemptUnixMs)
	if !next.After(now) {
		return ", next try due now"
	}
	return ", next try " + clockLabel(next)
}

// extenderListingExpiry is when the platform's signed listing of this family ends:
// the activation's expiry, else the record's. Zero when neither is reported (an
// older operator), in which case the activation flag is trusted.
func extenderListingExpiry(family *connect.ExtenderFamilyActivationStatus) time.Time {
	if !family.ExpireTime.IsZero() {
		return family.ExpireTime
	}
	return family.RecordExpireTime
}

func extenderListingExpired(family *connect.ExtenderFamilyActivationStatus, now time.Time) bool {
	expiry := extenderListingExpiry(family)
	return !expiry.IsZero() && !expiry.After(now)
}

// dns53Reason names why dns 53 is not up. A recorded bind failure gives its
// class. With no failure recorded, a port the role was never asked to bind is
// "not_requested". Otherwise the role has not finished binding and the reason
// is empty.
func dns53Reason(snapshot extenderRoleSnapshot) string {
	if reason := snapshot.UdpPortReasons[connect.DefaultDnsPort]; reason != "" {
		return reason
	}
	if !snapshot.Dns53Requested && len(snapshot.Carriers) > 0 {
		return "not_requested"
	}
	return ""
}

// dns53States are the values of the dns 53 state gauge. The set is fixed, so
// the metric never grows labels.
var dns53States = []string{
	"bound", "disabled", "address_in_use", "permission_denied", "unknown", "not_requested", "pending",
}

// dns53State is the one state dns port 53 is in right now. "pending" means the
// role has not finished binding, so nothing is known yet.
func dns53State(snapshot extenderRoleSnapshot) string {
	switch {
	case snapshot.Dns53Disabled:
		return "disabled"
	case slices.Contains(snapshot.DnsPorts, connect.DefaultDnsPort):
		return "bound"
	}
	if reason := dns53Reason(snapshot); reason != "" {
		return reason
	}
	return "pending"
}

// carrierBytesReadings is the per-carrier byte reading: one row for every
// carrier with a live server, and one for every carrier that has saved lifetime
// totals but no live server, sorted by name.
func carrierBytesReadings(live map[string]extender.ExtenderCarrierByteStats, saved map[string]extenderBytesLifetime) []extenderCarrierBytesReading {
	var out []extenderCarrierBytesReading
	for carrier, byteStats := range live {
		lifetime := saved[carrier]
		out = append(out, extenderCarrierBytesReading{
			Carrier:        carrier,
			IngressBytes:   byteStats.IngressBytes,
			EgressBytes:    byteStats.EgressBytes,
			RateInBps:      byteStats.RateInBps,
			RateOutBps:     byteStats.RateOutBps,
			LiveConns:      byteStats.LiveConns,
			ConnsTotal:     byteStats.ConnsTotal,
			Minutes:        byteStats.Minutes,
			IngressBytesV4: byteStats.IngressBytesV4,
			IngressBytesV6: byteStats.IngressBytesV6,
			EgressBytesV4:  byteStats.EgressBytesV4,
			EgressBytesV6:  byteStats.EgressBytesV6,
			LiveConnsV4:    byteStats.LiveConnsV4,
			LiveConnsV6:    byteStats.LiveConnsV6,
			ConnsTotalV4:   byteStats.ConnsTotalV4,
			ConnsTotalV6:   byteStats.ConnsTotalV6,

			LifetimeIngressBytes:   lifetime.IngressBytes,
			LifetimeEgressBytes:    lifetime.EgressBytes,
			LifetimeIngressBytesV4: lifetime.IngressBytesV4,
			LifetimeIngressBytesV6: lifetime.IngressBytesV6,
			LifetimeEgressBytesV4:  lifetime.EgressBytesV4,
			LifetimeEgressBytesV6:  lifetime.EgressBytesV6,
		})
	}
	// A carrier with saved totals keeps its row when it has no live server, for
	// example while it is switched off, so the start date never shows without
	// the totals it belongs to.
	for carrier, lifetime := range saved {
		if _, ok := live[carrier]; ok {
			continue
		}
		out = append(out, extenderCarrierBytesReading{
			Carrier:                carrier,
			LifetimeIngressBytes:   lifetime.IngressBytes,
			LifetimeEgressBytes:    lifetime.EgressBytes,
			LifetimeIngressBytesV4: lifetime.IngressBytesV4,
			LifetimeIngressBytesV6: lifetime.IngressBytesV6,
			LifetimeEgressBytesV4:  lifetime.EgressBytesV4,
			LifetimeEgressBytesV6:  lifetime.EgressBytesV6,
		})
	}
	slices.SortFunc(out, func(a extenderCarrierBytesReading, b extenderCarrierBytesReading) int {
		return strings.Compare(a.Carrier, b.Carrier)
	})
	return out
}
