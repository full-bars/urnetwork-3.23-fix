package main

import (
	"context"
	"net"
	"strings"

	"github.com/urnetwork/connect"
)

// The extender role's peer-to-peer webrtc carrier (connect
// net_extender_webrtc.go). A host behind nat has no public inbound address;
// this carrier reaches it by ice hole punching, with the offer and answer
// relayed by the platform to the direct slot's client. Nothing is bound for
// it. It is served and listed only while the direct slot's client is
// attached, since nothing else can receive an offer.

// extenderWebRtcEnv turns the carrier off, serving and dialing, when it is
// off/0/false/no. It is on by default, as upstream.
const extenderWebRtcEnv = "URNETWORK_EXTENDER_WEBRTC"

func extenderWebRtcEnabled(environ func(string) string) bool {
	switch strings.ToLower(strings.TrimSpace(environ(extenderWebRtcEnv))) {
	case "off", "0", "false", "no":
		return false
	}
	return true
}

// attachWebRtc makes manager, the direct slot's, the one whose offers this
// role answers. A nil manager, or the carrier turned off, changes nothing.
func (r *extenderRole) attachWebRtc(manager *connect.WebRtcManager) {
	if !r.config.webRtc || manager == nil {
		return
	}
	r.mu.Lock()
	if r.ctx.Err() != nil || r.webRtcManager == manager {
		r.mu.Unlock()
		return
	}
	if r.webRtcCarrier == nil {
		r.webRtcCarrier = connect.NewWebRtcExtenderCarrier(r.ctx, r.config.webRtcSettings, nil)
		r.webRtcAnswerer = r.webRtcCarrier.Answerer(r)
	}
	previous := r.webRtcManager
	r.webRtcManager = manager
	answerer := r.webRtcAnswerer
	r.mu.Unlock()
	if previous != nil {
		previous.RemoveExtenderCarrierAnswerer(answerer)
	}
	manager.SetExtenderCarrierAnswerer(answerer)
	// a role waiting out a held tcp 443 can start on the other carriers
	select {
	case r.webRtcAttachedC <- struct{}{}:
	default:
	}
	r.webRtcChanged()
}

// detachWebRtc drops manager when it is still the one attached.
func (r *extenderRole) detachWebRtc(manager *connect.WebRtcManager) {
	r.mu.Lock()
	if manager == nil || r.webRtcManager != manager {
		r.mu.Unlock()
		return
	}
	r.webRtcManager = nil
	answerer := r.webRtcAnswerer
	r.mu.Unlock()
	manager.RemoveExtenderCarrierAnswerer(answerer)
	r.webRtcChanged()
}

// The run loop re-reads the carrier set and tells the status and activation.
func (r *extenderRole) webRtcChanged() {
	r.observeCarriers()
	select {
	case r.carriersChangedC <- struct{}{}:
	default:
	}
}

// webRtcReady reports whether an offer can reach this role.
func (r *extenderRole) webRtcReady() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.webRtcManager != nil
}

func (r *extenderRole) closeWebRtc() {
	r.mu.Lock()
	manager := r.webRtcManager
	r.mu.Unlock()
	r.detachWebRtc(manager)
	r.mu.Lock()
	carrier := r.webRtcCarrier
	r.mu.Unlock()
	if carrier != nil {
		carrier.Close()
	}
}

// HandleWebRtcExtenderStream serves an accepted carrier stream on the role's
// primary server (connect.WebRtcExtenderStreamHandler).
func (r *extenderRole) HandleWebRtcExtenderStream(ctx context.Context, conn net.Conn) {
	r.mu.Lock()
	if len(r.servers) == 0 {
		r.mu.Unlock()
		conn.Close()
		return
	}
	server := r.servers[0]
	r.mu.Unlock()
	server.HandleWebRtcExtenderStream(ctx, conn)
}
