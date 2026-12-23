package main

import (
	"context"
	"fmt"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/extender"
)

// extender_camouflage.go wires connect's tcp carrier camouflage
// (EXTENDER.md P, extender/extender_camouflage_role.go) into the extender role,
// the way upstream's connectctl and sdk roles do. The server recognizes the
// authenticated hello, the role verifies the borrowed names, and the
// activation posts the camouflage key while at least one name is verified.
// The splice (phase b) stays off.
//
// The camouflage belongs to the server that holds tcp 443, so a role that
// rebinds tcp on a new server builds a new camouflage for it.

// extenderCamouflageControlKey turns the camouflage off:
// `urnet-tools set extender-camouflage off`. Unset is on. A change replaces the
// running role.
const extenderCamouflageControlKey = "extender_camouflage"

// When set, adjusts the camouflage role's settings before each role builds it.
// Tests install a clock and a verification through it; production leaves it
// nil.
var configureExtenderCamouflageRole func(settings *extender.ExtenderCamouflageRoleSettings)

func newProviderExtenderCamouflage(keySeed []byte) (*extender.ExtenderCamouflageRole, error) {
	settings := extender.DefaultExtenderCamouflageRoleSettings()
	if configureExtenderCamouflageRole != nil {
		configureExtenderCamouflageRole(settings)
	}
	return extender.NewExtenderCamouflageRole(keySeed, settings)
}

// startCamouflage starts the camouflage of a server that is listening on tcp
// and retires the one of the server it replaces. A nil camouflage, which is a
// server without tcp or a role with the camouflage off, does nothing.
func (r *extenderRole) startCamouflage(server *extender.ExtenderServer, camouflage *extender.ExtenderCamouflageRole) {
	if camouflage == nil {
		return
	}
	camouflage.Start(r.ctx, server)
	r.mu.Lock()
	previous := r.camouflage
	r.camouflage = camouflage
	r.camouflageServer = server
	activator := r.activator
	r.mu.Unlock()
	if previous != nil {
		previous.Close()
	} else {
		settings := extender.DefaultExtenderCamouflageRoleSettings()
		tlog("🌉 [extender] camouflage: on, splice %t, revalidating borrowed names every %s\n",
			settings.Splice, settings.RevalidationInterval)
	}
	if activator != nil {
		camouflage.SetReactivate(activator.Reactivate)
	}
}

// stopCamouflage ends the camouflage of server, or whichever runs when server
// is nil. It joins the verification passes, so it is never called under r.mu.
func (r *extenderRole) stopCamouflage(server *extender.ExtenderServer) {
	r.mu.Lock()
	camouflage := r.camouflage
	if camouflage == nil || (server != nil && r.camouflageServer != server) {
		r.mu.Unlock()
		return
	}
	r.camouflage = nil
	r.camouflageServer = nil
	r.mu.Unlock()
	camouflage.Close()
}

// currentCamouflage is nil while no server holds one.
func (r *extenderRole) currentCamouflage() *extender.ExtenderCamouflageRole {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.camouflage
}

// configureCamouflageActivation has the activation post the camouflage key and
// report its records to the splice gate.
func (r *extenderRole) configureCamouflageActivation(ctx context.Context, settings *connect.ExtenderActivatorSettings) {
	if !r.config.camouflage {
		return
	}
	// read at each post, on the activator's own loop: the first post waits for
	// the first verification pass, so a restart does not post once without the
	// key and again with it
	settings.PublishedRealityPublicKey = func() []byte {
		camouflage := r.currentCamouflage()
		if camouflage == nil {
			return nil
		}
		camouflage.WaitFirstVerification(ctx)
		return camouflage.PublishedRealityPublicKey()
	}
	directory := settings.Directory
	settings.OnActivated = func(_ int, result *connect.ExtenderActivateResult) {
		if camouflage := r.currentCamouflage(); camouflage != nil && directory != nil {
			camouflage.ObserveActivation(result, directory.RootKeys())
		}
	}
}

// logCamouflageStatus logs the camouflage's standing when it changed. The
// counts follow what clients and probers do, so they alone do not log a line.
// Called from the manager's periodic tick only.
func (r *extenderRole) logCamouflageStatus() {
	r.mu.Lock()
	server := r.camouflageServer
	r.mu.Unlock()
	if server == nil {
		return
	}
	status := server.CamouflageStatus()
	standing := fmt.Sprintf("%s %s %d", status.Phase, status.DegradedReason, status.VerifiedTargetCount)
	if standing == r.camouflageStanding {
		return
	}
	r.camouflageStanding = standing
	tlog("🌉 [extender] camouflage: %s\n", extender.ExtenderCamouflageStatusLine(status, server.CamouflageStats()))
}
