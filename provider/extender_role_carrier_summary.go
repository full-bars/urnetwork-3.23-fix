package main

import (
	"slices"

	"github.com/urnetwork/connect"
)

// observeCarriers gives the carrier summary the role's carriers as they are
// now. It reads the servers and not r.carriers, which the run loop refreshes
// later and can miss a carrier that was lost and bound again in between.
// Never call it with r.mu held.
func (r *extenderRole) observeCarriers() {
	r.carrierSummary.observe(r.readCarriers)
}

func (r *extenderRole) readCarriers() (map[string]bool, map[string]bool, bool) {
	// a server that ends because the role is stopping lost nothing
	if r.ctx.Err() != nil {
		return nil, nil, false
	}
	r.mu.Lock()
	servers := slices.Clone(r.servers)
	webRtc := r.webRtcManager != nil
	carrierErrors := map[string]bool{}
	for carrier := range r.listenErrors {
		carrierErrors[carrier] = true
	}
	portErrors := map[int]bool{}
	for port := range r.udpPortReasons {
		portErrors[port] = true
	}
	r.mu.Unlock()

	up := map[string]bool{}
	for _, server := range servers {
		for _, carrier := range server.Carriers() {
			switch carrier {
			case connect.ExtenderCarrierTcp:
				up["tcp 443"] = true
			case connect.ExtenderCarrierQuic:
				up["udp 443"] = true
			case connect.ExtenderCarrierWebRtc:
				up["webrtc"] = webRtc
			}
		}
		for _, port := range server.DnsPorts() {
			switch port {
			case connect.ExtenderDnsPort:
				up["udp 4053"] = true
			case connect.DefaultDnsPort:
				up["udp 53"] = true
			}
		}
		for carrier := range server.ListenErrors() {
			carrierErrors[carrier] = true
		}
		for port := range server.UdpPortListenErrors() {
			portErrors[port] = true
		}
	}
	failed := map[string]bool{
		"tcp 443":  carrierErrors[connect.ExtenderCarrierTcp],
		"udp 443":  carrierErrors[connect.ExtenderCarrierQuic] || portErrors[connect.ExtenderTcpPort],
		"udp 4053": portErrors[connect.ExtenderDnsPort],
		"udp 53":   portErrors[connect.DefaultDnsPort],
	}
	return up, failed, true
}

// flushExtenderCarrierSummary writes the pending carrier counts, for an exit
// that does not stop the role.
func flushExtenderCarrierSummary() {
	if role := globalExtenderRole.Load(); role != nil {
		role.carrierSummary.flush()
	}
}
