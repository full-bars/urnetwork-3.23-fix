package main

import (
	"context"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/urnetwork/connect"
)

// extender_probe_attestation.go wires provider-side B5 extender latency probe
// attestation and reporting across the provider process lifetime.
//
// One process-wide ExtenderNetworkClient measures and maintains the extender
// window over the shared ExtenderDirectory on the host's direct dial path.
// Each authenticated provider slot installs its own ExtenderProbeAttestor
// (signed with its client key) and ExtenderPingReporter (posting under its live
// client JWT):
//   - Direct slots attest on the process ExtenderNetworkClient (AddProbeAttestor),
//     where the first attests in the probe pass and any additional direct slot
//     attests through the client's paced runner.
//   - Proxied slots attest through their own ExtenderProbeAttestation runner
//     over the shared directory and their own proxy ClientStrategy, so their
//     pings measure their own proxy path and never ride the direct path.

type extenderProbeSlotInputs struct {
	ctx            context.Context
	slotKey        string
	direct         bool
	clientId       connect.Id
	sign           func(data []byte) []byte
	apiUrl         string
	byJwt          func() string
	clientStrategy *connect.ClientStrategy
	// names the slot in log lines, with no credential
	label string
	// what the platform said of this slot's token, never another slot's
	tokenRefusal *connect.ExtenderTokenRefusal
	// the slot's client, which the direct slot's webrtc extender dials
	// signal through
	webRtcManager *connect.WebRtcManager
}

type attachedProviderProbe struct {
	slotKey  string
	direct   bool
	attestor *connect.ExtenderProbeAttestor
	reporter *connect.ExtenderPingReporter
	// runner is non-nil only for non-direct (proxied) slots.
	runner *connect.ExtenderProbeAttestation
	// set on the direct slot, whose client webrtc dials signal through
	webRtcManager *connect.WebRtcManager

	detachedOnce sync.Once
	detached     chan struct{}
}

func (p *attachedProviderProbe) markDetached() {
	p.detachedOnce.Do(func() {
		close(p.detached)
	})
}

// extenderProbeManager owns the process-lifetime ExtenderNetworkClient and all
// attached provider attestor/reporter pairs.
type extenderProbeManager struct {
	// opMu serializes Attach, Detach, and Close so slot replacement and
	// shutdown never interleave or leave leaked clients, runners, or reporters.
	// Taken before mu, never inside it.
	opMu sync.Mutex

	mu              sync.Mutex
	closed          bool
	ctx             context.Context
	cancel          context.CancelFunc
	clientStrategy  *connect.ClientStrategy
	networkClient   *connect.ExtenderNetworkClient
	networkSettings *connect.ExtenderNetworkClientSettings
	slots           map[string]*attachedProviderProbe
	// the dial side of the webrtc extender carrier on the direct network
	// client, nil when off
	webRtcDial    *connect.WebRtcExtenderDialSignaling
	webRtcCarrier *connect.WebRtcExtenderCarrier
	wg            sync.WaitGroup

	// Test seams; nil in production.
	configureNetworkClient    func(*connect.ExtenderNetworkClientSettings)
	configurePingReporter     func(*extenderProbeSlotInputs, *connect.ExtenderPingReporterSettings)
	configureProbeAttestation func(*extenderProbeSlotInputs, *connect.ExtenderProbeAttestationSettings)
	newDirectStrategy         func(context.Context) *connect.ClientStrategy
}

func newExtenderProbeManager() *extenderProbeManager {
	return &extenderProbeManager{
		slots: map[string]*attachedProviderProbe{},
	}
}

// servesFeed says the extender role will serve this directory to other clients.
// The directory then keeps the platform's post-quantum proofs from its load on,
// so a restart still serves the ones it stored.
func newProviderExtenderDirectory(ctx context.Context, apiUrl string, servesFeed bool) (*connect.ExtenderDirectory, string) {
	settings := connect.DefaultExtenderDirectorySettings()
	settings.KeepPostQuantumProofs = servesFeed
	networkHost := ""
	if apiHost, err := connect.ExtenderApiHostName(apiUrl); err == nil && net.ParseIP(apiHost) == nil {
		networkHost = connect.ExtenderNetworkHostName(apiHost)
		settings.NetworkHosts = []string{networkHost}
	}
	if path, err := providerStatePath(extenderDirectoryFileName); err != nil {
		tlog("🌉⚠️ [extender] the platform's records will not survive a restart: no state directory: %v\n", err)
	} else {
		settings.Store = extenderDirectoryFileStore{path: path}
	}
	return connect.NewExtenderDirectory(ctx, settings), networkHost
}

func (pm *extenderProbeManager) ensureNetworkClientLocked(
	processCtx context.Context,
	apiUrl string,
	directory *connect.ExtenderDirectory,
) (*connect.ExtenderNetworkClient, *connect.ExtenderNetworkClientSettings) {
	pm.mu.Lock()
	if pm.closed {
		pm.mu.Unlock()
		return nil, nil
	}
	if pm.networkClient != nil {
		client, settings := pm.networkClient, pm.networkSettings
		pm.mu.Unlock()
		return client, settings
	}
	pm.mu.Unlock()

	if processCtx == nil || processCtx.Err() != nil || directory == nil {
		return nil, nil
	}
	trimmedApiUrl := strings.TrimSpace(apiUrl)
	if trimmedApiUrl == "" && pm.configureNetworkClient == nil {
		return nil, nil
	}

	settings := connect.DefaultExtenderNetworkClientSettings()
	settings.Log = extenderActivatorLogger{}
	settings.ApiUrl = trimmedApiUrl
	settings.ExtenderDnsName = connect.ExtenderServiceHostName(trimmedApiUrl, "extender")
	settings.Subscribe = true
	if pm.configureNetworkClient != nil {
		pm.configureNetworkClient(settings)
	}

	clientCtx, clientCancel := context.WithCancel(processCtx)
	var strategy *connect.ClientStrategy
	var webRtcDial *connect.WebRtcExtenderDialSignaling
	var webRtcCarrier *connect.WebRtcExtenderCarrier
	if pm.newDirectStrategy != nil {
		strategy = pm.newDirectStrategy(clientCtx)
	} else {
		strategySettings := providerClientStrategySettings(trimmedApiUrl)
		// on the settings before the strategy copies them; the direct slot's
		// client, once attached, is what opens the directory's webrtc gate
		if extenderWebRtcEnabled(os.Getenv) {
			webRtcDial = connect.NewWebRtcExtenderDialSignaling(directory)
			webRtcCarrier = connect.NewWebRtcExtenderCarrier(clientCtx, nil, webRtcDial.Resolve)
			strategySettings.ConnectSettings.WebRtcExtenderCarrier = webRtcCarrier
		}
		strategy = connect.NewClientStrategy(clientCtx, strategySettings)
	}
	client := connect.NewExtenderNetworkClient(clientCtx, strategy, directory, settings)

	pm.mu.Lock()
	if pm.closed {
		pm.mu.Unlock()
		clientCancel()
		client.Close()
		if strategy != nil {
			strategy.Close()
		}
		return nil, nil
	}
	pm.ctx = clientCtx
	pm.cancel = clientCancel
	pm.clientStrategy = strategy
	pm.webRtcDial = webRtcDial
	pm.webRtcCarrier = webRtcCarrier
	pm.networkClient = client
	pm.networkSettings = settings
	pm.mu.Unlock()

	// Wake proxied runners whenever the host's network client measures a new
	// probe window, so proxied providers do not wait out AttestorWindowTimeout.
	statusMonitor := client.StatusMonitor()
	pm.wg.Add(1)
	go connect.HandleError(func() {
		defer pm.wg.Done()
		var lastProbeTime time.Time
		for {
			status, notify := statusMonitor.Get()
			if !status.LastProbeTime.IsZero() && !status.LastProbeTime.Equal(lastProbeTime) {
				lastProbeTime = status.LastProbeTime
				pm.wakeProxiedRunners()
			}
			select {
			case <-clientCtx.Done():
				return
			case <-notify:
			}
		}
	})

	return client, settings
}

func (pm *extenderProbeManager) wakeProxiedRunners() {
	pm.mu.Lock()
	runners := make([]*connect.ExtenderProbeAttestation, 0, len(pm.slots))
	for _, entry := range pm.slots {
		if entry.runner != nil {
			runners = append(runners, entry.runner)
		}
	}
	pm.mu.Unlock()
	for _, runner := range runners {
		runner.Wake()
	}
}

func (pm *extenderProbeManager) attach(
	processCtx context.Context,
	apiUrl string,
	directory *connect.ExtenderDirectory,
	inputs *extenderProbeSlotInputs,
) func() {
	noop := func() {}
	if inputs == nil || inputs.ctx == nil || inputs.ctx.Err() != nil {
		return noop
	}
	if inputs.clientId == (connect.Id{}) || inputs.sign == nil || inputs.byJwt == nil || inputs.clientStrategy == nil {
		return noop
	}
	slotKey := inputs.slotKey
	if slotKey == "" {
		slotKey = inputs.clientId.String()
	}
	effectiveApiUrl := strings.TrimSpace(inputs.apiUrl)
	if effectiveApiUrl == "" {
		effectiveApiUrl = strings.TrimSpace(apiUrl)
	}

	pm.opMu.Lock()
	defer pm.opMu.Unlock()

	if inputs.ctx.Err() != nil {
		return noop
	}
	client, netSettings := pm.ensureNetworkClientLocked(processCtx, effectiveApiUrl, directory)
	if client == nil || netSettings == nil {
		return noop
	}

	// Replace any previous attachment for the same slot key cleanly before
	// installing the new one so hot swaps never leave duplicate reporters.
	pm.mu.Lock()
	if pm.closed {
		pm.mu.Unlock()
		return noop
	}
	previous := pm.slots[slotKey]
	if previous != nil {
		delete(pm.slots, slotKey)
	}
	pm.mu.Unlock()
	if previous != nil {
		pm.teardownEntryLocked(previous, client)
	}

	reporterSettings := connect.DefaultExtenderPingReporterSettings()
	reporterSettings.Log = extenderActivatorLogger{}
	reporterSettings.ApiUrl = effectiveApiUrl
	reporterSettings.ByJwt = inputs.byJwt
	reporterSettings.Label = inputs.label
	reporterSettings.TokenRefusal = inputs.tokenRefusal
	reporterSettings.ClientStrategy = inputs.clientStrategy
	if pm.configurePingReporter != nil {
		pm.configurePingReporter(inputs, reporterSettings)
	}
	reporter := connect.NewExtenderPingReporter(inputs.ctx, reporterSettings)
	attestor := connect.NewExtenderProbeProviderAttestor(inputs.clientId, inputs.sign)

	entry := &attachedProviderProbe{
		slotKey:  slotKey,
		direct:   inputs.direct,
		attestor: attestor,
		reporter: reporter,
		detached: make(chan struct{}),
	}

	if inputs.direct {
		if !client.AddProbeAttestor(attestor, reporter) {
			reporter.Close()
			entry.markDetached()
			return noop
		}
	} else {
		attSettings := connect.ExtenderProbeAttestationSettingsFor(netSettings)
		if pm.configureProbeAttestation != nil {
			pm.configureProbeAttestation(inputs, attSettings)
		}
		runner := connect.NewExtenderProbeAttestation(
			inputs.ctx,
			directory,
			inputs.clientStrategy.ConnectSettings(),
			attSettings,
		)
		if !runner.Add(attestor, reporter) {
			runner.Close()
			reporter.Close()
			entry.markDetached()
			return noop
		}
		entry.runner = runner
	}

	pm.mu.Lock()
	if pm.closed || inputs.ctx.Err() != nil {
		pm.mu.Unlock()
		pm.teardownEntryLocked(entry, client)
		return noop
	}
	pm.slots[slotKey] = entry
	webRtcDial := pm.webRtcDial
	pm.mu.Unlock()

	if inputs.direct && webRtcDial != nil && inputs.webRtcManager != nil {
		entry.webRtcManager = inputs.webRtcManager
		webRtcDial.SetClient(inputs.webRtcManager, inputs.clientId)
	}

	go func() {
		select {
		case <-inputs.ctx.Done():
			pm.detachEntry(slotKey, entry)
		case <-entry.detached:
		}
	}()

	return func() {
		pm.detachEntry(slotKey, entry)
	}
}

func (pm *extenderProbeManager) detachEntry(slotKey string, entry *attachedProviderProbe) {
	pm.opMu.Lock()
	defer pm.opMu.Unlock()

	pm.mu.Lock()
	current := pm.slots[slotKey]
	if current != entry {
		pm.mu.Unlock()
		return
	}
	delete(pm.slots, slotKey)
	client := pm.networkClient
	pm.mu.Unlock()

	pm.teardownEntryLocked(entry, client)
}

func (pm *extenderProbeManager) teardownEntryLocked(entry *attachedProviderProbe, client *connect.ExtenderNetworkClient) {
	entry.markDetached()
	if entry.webRtcManager != nil && pm.webRtcDial != nil {
		pm.webRtcDial.ClearClient(entry.webRtcManager)
	}
	if entry.direct && client != nil {
		client.RemoveProbeAttestor(entry.attestor)
	}
	if entry.runner != nil {
		entry.runner.Close()
	}
	if entry.reporter != nil {
		entry.reporter.Close()
	}
}

func (pm *extenderProbeManager) NetworkClient() *connect.ExtenderNetworkClient {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	return pm.networkClient
}

func (pm *extenderProbeManager) SlotCount() int {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	return len(pm.slots)
}

// Close detaches every active provider, joins the ExtenderNetworkClient and
// all proxied runners, closes every reporter, and closes the direct strategy.
func (pm *extenderProbeManager) Close() {
	pm.opMu.Lock()
	defer pm.opMu.Unlock()

	pm.mu.Lock()
	if pm.closed {
		pm.mu.Unlock()
		return
	}
	pm.closed = true
	entries := make([]*attachedProviderProbe, 0, len(pm.slots))
	for _, entry := range pm.slots {
		entries = append(entries, entry)
	}
	pm.slots = map[string]*attachedProviderProbe{}
	client := pm.networkClient
	pm.networkClient = nil
	strategy := pm.clientStrategy
	pm.clientStrategy = nil
	cancel := pm.cancel
	pm.cancel = nil
	webRtcCarrier := pm.webRtcCarrier
	pm.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	// joins any webrtc dial in flight ahead of the client that runs it
	if webRtcCarrier != nil {
		webRtcCarrier.Close()
	}
	for _, entry := range entries {
		entry.markDetached()
		if entry.direct && client != nil {
			client.RemoveProbeAttestor(entry.attestor)
		}
		if entry.runner != nil {
			entry.runner.Close()
		}
	}
	if client != nil {
		client.Close()
	}
	pm.wg.Wait()
	for _, entry := range entries {
		if entry.reporter != nil {
			entry.reporter.Close()
		}
	}
	if strategy != nil {
		strategy.Close()
	}
}
