package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/docopt/docopt-go"
	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/portmap"
)

// extender_portmap.go asks the router to forward the extender role's ports.
//
// A provider behind a home or mobile router has no public IPv4 address, so a
// client or the platform's probe cannot reach tcp 443 even though the role
// holds it. With the mapping on, the role asks the router by PCP, NAT-PMP or
// UPnP IGD (connect/portmap) to forward tcp 443, udp 443 and udp 4053 to this
// host, and the activation then offers the ports the router gives. A host with
// a public IPv4 address maps nothing. The mapping is on by default and
// URNETWORK_PORT_MAPPING=0 or `provider provide --no-port-mapping` turns it
// off. It only runs with the role, which is the direct slot's.
//
// It asks for the carriers that bound and never for a port the role does not
// hold, since the router would forward that one to whatever else does. It never
// asks for udp 53. The activation waits for the router's first answer, at most
// extenderPortMapWaitTimeout, so a router that does not answer delays the first
// post by that and nothing else. An ipv4 post offers the router's ports and an
// ipv6 post the bound ones, once the platform's answer says it keeps each
// address's ports. A mapping that lands or moves after a post is posted at once.

const (
	// portMappingEnv turns the router port mapping off with 0, false, off or no.
	portMappingEnv = "URNETWORK_PORT_MAPPING"
	// extenderPortMapWaitTimeout is the longest the first activation waits for
	// the router's first answer. The mapper bounds its own attempt at 10 seconds,
	// so this is only the backstop of that bound.
	extenderPortMapWaitTimeout = 15 * time.Second

	// the states of extenderPortMappingReading
	extenderPortMappingOff       = "off"
	extenderPortMappingNotNeeded = "not_needed"
	extenderPortMappingMapping   = "mapping"
	extenderPortMappingMapped    = "mapped"
	extenderPortMappingFailed    = "failed"
)

// portMappingEnabled reports whether this run asks the router to forward the
// extender's ports: on unless URNETWORK_PORT_MAPPING says off.
func portMappingEnabled(environ func(string) string) bool {
	switch strings.ToLower(strings.TrimSpace(environ(portMappingEnv))) {
	case "0", "false", "off", "no":
		return false
	}
	return true
}

// applyNoPortMappingFlag turns the mapping off for this process, and for the
// provide children that inherit its environment, when the operator passed
// --no-port-mapping.
func applyNoPortMappingFlag(opts docopt.Opts) {
	if noPortMapping, _ := opts.Bool("--no-port-mapping"); noPortMapping {
		os.Setenv(portMappingEnv, "0")
	}
}

// extenderPortMappingReading is the port mapping as `extender` status reports
// it. The ports are the external ones the router forwards to the role's tcp
// 443, udp 443 and udp 4053.
type extenderPortMappingReading struct {
	Enabled bool   `json:"enabled"`
	State   string `json:"state,omitempty"`
	Method  string `json:"method,omitempty"`
	TcpPort int    `json:"tcp_port,omitempty"`
	UdpPort int    `json:"udp_port,omitempty"`
	DnsPort int    `json:"dns_port,omitempty"`
	Error   string `json:"error,omitempty"`
	// Text is the reading in words, so a reader needs no copy of the wording
	Text string `json:"text,omitempty"`
}

// text is the reading in words, for the health line and `urnet-tools`.
func (r *extenderPortMappingReading) text() string {
	if r == nil {
		return ""
	}
	if !r.Enabled {
		return "off (" + portMappingEnv + "=0 or --no-port-mapping)"
	}
	switch r.State {
	case "":
		return "on, waiting for the extender"
	case extenderPortMappingNotNeeded:
		return "not needed: this device has a public IPv4 address"
	case extenderPortMappingMapping:
		return "asking the router"
	case extenderPortMappingMapped:
		parts := []string{}
		for _, port := range []struct {
			label    string
			internal int
			external int
		}{
			{label: "TCP", internal: connect.ExtenderTcpPort, external: r.TcpPort},
			{label: "UDP", internal: connect.ExtenderQuicPort, external: r.UdpPort},
			{label: "UDP", internal: connect.ExtenderDnsPort, external: r.DnsPort},
		} {
			switch {
			case port.external == 0:
			case port.external == port.internal:
				parts = append(parts, fmt.Sprintf("%s %d", port.label, port.internal))
			default:
				parts = append(parts, fmt.Sprintf("%s %d to %d", port.label, port.external, port.internal))
			}
		}
		text := "the router forwards " + strings.Join(parts, ", ")
		if r.Method != "" {
			text += " (" + r.Method + ")"
		}
		return text
	case extenderPortMappingFailed:
		reason, _, _ := strings.Cut(strings.TrimSpace(r.Error), "\n")
		if reason == "" {
			reason = "no answer"
		}
		return "the router did not open the extender's ports: " + reason
	default:
		return "off"
	}
}

// portMappingEnabled is whether this role asks the router to forward its
// carriers, as the role started.
func (r *extenderRole) portMappingEnabled() bool {
	return r.config.portMapping
}

// portMappingNonceKey derives the secret behind the PCP nonces from the
// provider's own key. A provider that was killed, or replaced in place, then
// asks for its ports with the nonces the router still holds and is not refused
// until the old lease ends. It is nil without a provider key, which leaves the
// nonces random.
func portMappingNonceKey() []byte {
	seed, err := readProviderClientKeySeed()
	if err != nil || len(seed) == 0 {
		return nil
	}
	mac := hmac.New(sha256.New, seed)
	mac.Write([]byte("extender port mapping nonce v1"))
	return mac.Sum(nil)
}

// reconcilePortMapping asks the router for the carriers that are bound, unless
// the mapping is off or this host has a public IPv4 address. It runs after each
// start of a server and does nothing while the set is the one already asked for.
// A changed set closes the mapper, which removes its mappings, and starts
// another. The tcp carrier comes first, the one the platform requires, and
// without it nothing changes: a later start tries again. Only the role's
// supervisor calls it.
func (r *extenderRole) reconcilePortMapping() {
	if !r.portMappingEnabled() {
		return
	}
	r.mu.Lock()
	if r.portMapNotNeeded || r.ctx.Err() != nil || !r.carriers[connect.ExtenderCarrierTcp] {
		r.mu.Unlock()
		return
	}
	requests := []portmap.PortMapRequest{{Protocol: portmap.ProtocolTcp, InternalPort: connect.ExtenderTcpPort}}
	if r.carriers[connect.ExtenderCarrierQuic] {
		requests = append(requests, portmap.PortMapRequest{Protocol: portmap.ProtocolUdp, InternalPort: connect.ExtenderQuicPort})
	}
	if r.carriers[connect.ExtenderCarrierDns] && slices.Contains(r.dnsPorts, connect.ExtenderDnsPort) {
		requests = append(requests, portmap.PortMapRequest{Protocol: portmap.ProtocolUdp, InternalPort: connect.ExtenderDnsPort})
	}
	if slices.Equal(requests, r.portMapRequests) {
		r.mu.Unlock()
		return
	}
	r.portMapRequests = requests
	// cleared before the close, which is how its watcher knows to end
	previous := r.portMapper
	r.portMapper = nil
	r.mu.Unlock()
	if previous != nil {
		previous.Close()
	}

	public := r.config.portMappingPublicAddress
	if public == nil {
		public = func() bool { return connect.FamilyPublic(4) }
	}
	if public() {
		importantLogf("🌉 [extender] port mapping is not needed: this host has a public IPv4 address.\n")
		r.mu.Lock()
		r.portMapNotNeeded = true
		r.mu.Unlock()
		r.publishStatus("port mapping not needed")
		return
	}

	settings := portmap.DefaultPortMapperSettings()
	settings.Log = extenderActivatorLogger{}
	settings.PcpNonceKey = portMappingNonceKey()
	if r.config.configurePortMapper != nil {
		r.config.configurePortMapper(settings)
	}
	mapper := portmap.NewPortMapper(r.ctx, requests, settings)
	r.mu.Lock()
	r.portMapper = mapper
	r.mu.Unlock()
	importantLogf("🌉 [extender] port mapping asks the router for %v.\n", requests)
	go connect.HandleError(func() { r.watchPortMapping(mapper) }, r.cancel)
}

// waitPortMapping waits for the router's first answer, at most the wait
// timeout, so the first post offers what the router gave. It is false when the
// role or `ctx` ended first.
func (r *extenderRole) waitPortMapping(done <-chan struct{}) bool {
	mapper := r.currentPortMapper()
	if mapper == nil {
		return r.ctx.Err() == nil
	}
	timeout := r.config.portMapWaitTimeout
	if timeout <= 0 {
		timeout = extenderPortMapWaitTimeout
	}
	select {
	case <-mapper.Ready():
	case <-r.ctx.Done():
		return false
	case <-done:
		return false
	case <-time.After(timeout):
		importantLogf("🌉 [extender] the router did not answer the port mapping within %s, activating without it.\n", timeout)
	}
	return r.ctx.Err() == nil
}

// watchPortMapping follows the mapper until the role ends or replaces it. A
// mapping that lands or moves after a post is posted at once, so the record
// names the ports the router forwards. A lost one posts nothing: the bound ports
// reach nothing behind the router either.
func (r *extenderRole) watchPortMapping(mapper *portmap.PortMapper) {
	// nothing is mapped yet, so the first mapping is posted even when the router
	// answered before this read
	offered := [3]int{connect.ExtenderTcpPort, connect.ExtenderQuicPort, connect.ExtenderDnsPort}
	mapped := false
	logged := ""
	for {
		// subscribe before the reads below, so a change in between is carried
		// by the channel rather than lost
		_, update := mapper.ChangeMonitor().Get()
		if r.currentPortMapper() != mapper {
			return
		}
		status := mapper.Status()
		if line := extenderPortMappingLogLine(status); line != "" && line != logged {
			logged = line
			importantLogf("🌉 [extender] port mapping %s\n", line)
		}
		currentOffered, currentMapped := r.offeredPortsArray(), r.portMapped()
		if currentOffered != offered || currentMapped != mapped {
			if currentMapped {
				if activator := r.currentActivator(); activator != nil {
					importantLogf("🌉 [extender] the router forwards tcp %d, udp %d and udp %d, posting them.\n",
						currentOffered[0], currentOffered[1], currentOffered[2])
					activator.Reactivate()
				}
			}
			offered, mapped = currentOffered, currentMapped
		}
		select {
		case <-r.ctx.Done():
			return
		case <-update:
		}
	}
}

// extenderPortMappingLogLine is the one line that says what the router
// answered, empty while it has not answered.
func extenderPortMappingLogLine(status *portmap.PortMapperStatus) string {
	switch status.State {
	case portmap.StateMapped:
		parts := []string{}
		for _, mapping := range status.Mappings {
			parts = append(parts, fmt.Sprintf("%s %d -> %d", mapping.Protocol, mapping.InternalPort, mapping.ExternalPort))
		}
		return fmt.Sprintf("by %s: %s.", status.Method, strings.Join(parts, ", "))
	case portmap.StateFailed:
		return fmt.Sprintf("failed = %s", status.Error)
	}
	return ""
}

func (r *extenderRole) currentPortMapper() *portmap.PortMapper {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.portMapper
}

// portMapperStatus is the mapper's status, nil while the role maps nothing.
func (r *extenderRole) portMapperStatus() *portmap.PortMapperStatus {
	if mapper := r.currentPortMapper(); mapper != nil {
		return mapper.Status()
	}
	return nil
}

// portMapped reports whether the router forwards the tcp carrier.
func (r *extenderRole) portMapped() bool {
	status := r.portMapperStatus()
	return status != nil &&
		status.State == portmap.StateMapped &&
		status.Mapping(portmap.ProtocolTcp, connect.ExtenderTcpPort) != nil
}

// offeredPorts are the carrier ports the router forwards: the external port of
// each carrier it maps, else the bound port.
func (r *extenderRole) offeredPorts() (tcpPort int, udpPort int, dnsPort int) {
	tcpPort, udpPort, dnsPort = connect.ExtenderTcpPort, connect.ExtenderQuicPort, connect.ExtenderDnsPort
	status := r.portMapperStatus()
	if status == nil || status.State != portmap.StateMapped {
		return
	}
	if mapping := status.Mapping(portmap.ProtocolTcp, connect.ExtenderTcpPort); mapping != nil {
		tcpPort = mapping.ExternalPort
	}
	if mapping := status.Mapping(portmap.ProtocolUdp, connect.ExtenderQuicPort); mapping != nil {
		udpPort = mapping.ExternalPort
	}
	if mapping := status.Mapping(portmap.ProtocolUdp, connect.ExtenderDnsPort); mapping != nil {
		dnsPort = mapping.ExternalPort
	}
	return
}

func (r *extenderRole) offeredPortsArray() [3]int {
	tcpPort, udpPort, dnsPort := r.offeredPorts()
	return [3]int{tcpPort, udpPort, dnsPort}
}

// familyOfferedPorts are the carrier ports a post of the family offers, read at
// each post (ExtenderActivatorSettings.FamilyOfferedPorts): the router's for
// IPv4, the family its mapping forwards, and the bound ports for IPv6, which no
// mapping forwards. A post to the plain api url, family 0, offers the router's.
func (r *extenderRole) familyOfferedPorts(ipVersion int) (tcpPort int, udpPort int, dnsPort int) {
	if ipVersion == 6 {
		return connect.ExtenderTcpPort, connect.ExtenderQuicPort, connect.ExtenderDnsPort
	}
	return r.offeredPorts()
}

// familyOfferedDnsPorts are the dns ports a post of the family offers: the
// bound ports, with the dns carrier's own port as the router forwards it in an
// IPv4 post.
func (r *extenderRole) familyOfferedDnsPorts(ipVersion int) []int {
	dnsPorts := r.activationDnsPorts()
	if ipVersion == 6 {
		return dnsPorts
	}
	_, _, offeredDnsPort := r.offeredPorts()
	if offeredDnsPort == connect.ExtenderDnsPort {
		return dnsPorts
	}
	offeredDnsPorts := []int{}
	for _, dnsPort := range dnsPorts {
		if dnsPort == connect.ExtenderDnsPort {
			dnsPort = offeredDnsPort
		}
		if !slices.Contains(offeredDnsPorts, dnsPort) {
			offeredDnsPorts = append(offeredDnsPorts, dnsPort)
		}
	}
	return offeredDnsPorts
}

// portMappingReading is the mapping as the status reports it.
func (r *extenderRole) portMappingReading() *extenderPortMappingReading {
	reading := r.readPortMapping()
	reading.Text = reading.text()
	return reading
}

func (r *extenderRole) readPortMapping() *extenderPortMappingReading {
	reading := &extenderPortMappingReading{Enabled: r.portMappingEnabled()}
	if !reading.Enabled {
		reading.State = extenderPortMappingOff
		return reading
	}
	r.mu.Lock()
	notNeeded := r.portMapNotNeeded
	r.mu.Unlock()
	if notNeeded {
		reading.State = extenderPortMappingNotNeeded
		return reading
	}
	status := r.portMapperStatus()
	if status == nil {
		// the binds are settling
		return reading
	}
	switch status.State {
	case portmap.StateMapped:
		reading.State = extenderPortMappingMapped
	case portmap.StateFailed:
		reading.State = extenderPortMappingFailed
	default:
		reading.State = extenderPortMappingMapping
	}
	reading.Method = status.Method
	reading.Error = status.Error
	if mapping := status.Mapping(portmap.ProtocolTcp, connect.ExtenderTcpPort); mapping != nil {
		reading.TcpPort = mapping.ExternalPort
	}
	if mapping := status.Mapping(portmap.ProtocolUdp, connect.ExtenderQuicPort); mapping != nil {
		reading.UdpPort = mapping.ExternalPort
	}
	if mapping := status.Mapping(portmap.ProtocolUdp, connect.ExtenderDnsPort); mapping != nil {
		reading.DnsPort = mapping.ExternalPort
	}
	return reading
}
