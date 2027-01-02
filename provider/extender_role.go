package main

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/extender"
	"github.com/urnetwork/connect/portmap"
)

// The provider-side extender serving role (EXTENDER.md A1-A4, G2).
//
// One provider process may serve one extender role, and only from its direct
// slot: the role binds this host's carrier ports and the host's address is
// what a record would publish, while a proxied slot egresses through an
// address the host does not hold. The role is opt-in with
// URNETWORK_EXTENDER=on, starts no listener otherwise, and never aborts the
// provider when a carrier port is taken: it disables that carrier, logs one
// line with the reason, and retries the tcp carrier no faster than every
// three minutes.
//
// This file owns only the wiring. The serving core is connect/extender; this
// lane does not implement activation, the directory, gossip or probes.

const (
	// extenderEnv is the optional environment default for the role: off/0/false
	// turns it off. The control setting (urnet-tools extender) beats it.
	extenderEnv = "URNETWORK_EXTENDER"
	// extenderTcp443Env, extenderUdp443Env, extenderUdp4053Env and
	// extenderUdp53Env are the startup environment defaults for each extender
	// carrier (all on by default). A saved control setting overrides its
	// variable.
	extenderTcp443Env  = "URNETWORK_EXTENDER_TCP443"
	extenderUdp443Env  = "URNETWORK_EXTENDER_UDP443"
	extenderUdp4053Env = "URNETWORK_EXTENDER_UDP4053"
	extenderUdp53Env   = "URNETWORK_EXTENDER_UDP53"
	// extenderDns53Env is the legacy environment switch for UDP 53. When
	// neither extender_udp53 nor URNETWORK_EXTENDER_UDP53 is set, off/0/false
	// keeps DNS to 4053 (reported as not_requested). The bind is additive and
	// never required, so a provider that cannot bind 53 still serves 4053.
	extenderDns53Env = "URNETWORK_EXTENDER_DNS53"
	// extenderKeyFileName is the identity seed of the serving role, alongside
	// the provider's other state. The public half names the extender in every
	// record it signs, so this file must survive restarts unchanged.
	extenderKeyFileName = ".provider.extender.key"
	// extenderTcpRetryInterval is the least time between attempts to take
	// tcp 443 after a failure (G2). A port that is held is usually held for
	// the life of another process; probing faster only fills the log.
	extenderTcpRetryInterval = 3 * time.Minute
)

// Extender role states, as published on the status line and in the
// urnet_extender_state metric. "serving" means every configured carrier is
// listening, "tcp_unavailable" means tcp 443 cannot be bound, so nothing is open and it is
// being retried, and "unavailable" means no carrier bound.
const (
	extenderStateOff            = "off"
	extenderStateStarting       = "starting"
	extenderStateServing        = "serving"
	extenderStateTcpUnavailable = "tcp_unavailable"
	extenderStateUnavailable    = "unavailable"
	extenderStateError          = "error"
	extenderStateClosed         = "closed"
)

var extenderRoleStates = []string{
	extenderStateOff,
	extenderStateStarting,
	extenderStateServing,
	extenderStateTcpUnavailable,
	extenderStateUnavailable,
	extenderStateError,
	extenderStateClosed,
}

// globalExtenderRole is the role of this process, or nil when it was never
// started. It stays set after close so /metrics keeps reporting a stable
// state instead of dropping the series.
var globalExtenderRole atomic.Pointer[extenderRole]

// extenderCarrierEnvName maps a carrier control key to its environment
// variable, empty for non-carrier keys.
func extenderCarrierEnvName(key string) string {
	switch key {
	case "extender_tcp443":
		return extenderTcp443Env
	case "extender_udp443":
		return extenderUdp443Env
	case "extender_udp4053":
		return extenderUdp4053Env
	case "extender_udp53":
		return extenderUdp53Env
	}
	return ""
}

// extenderCarrierEnvEnabled reports the startup default of a carrier key from
// the environment: on unless its variable is off/0/false/no.
func extenderCarrierEnvEnabled(key string, environ func(string) string) bool {
	if envName := extenderCarrierEnvName(key); envName != "" {
		switch strings.ToLower(strings.TrimSpace(environ(envName))) {
		case "off", "0", "false", "no":
			return false
		case "on", "1", "true", "yes":
			return true
		}
	}
	if key == "extender_udp53" {
		return extenderDnsPrivilegedPortRequested(environ)
	}
	return true
}

// extenderCarrierDisabled reports whether a carrier is turned off by its
// control setting or its carrier environment variable (control wins).
func extenderCarrierDisabled(key string, environ func(string) string) (disabled bool, explicit bool) {
	if value, ok := globalControlState.get(key); ok {
		return strings.EqualFold(strings.TrimSpace(value), "off"), true
	}
	if envName := extenderCarrierEnvName(key); envName != "" {
		switch strings.ToLower(strings.TrimSpace(environ(envName))) {
		case "off", "0", "false", "no":
			return true, true
		case "on", "1", "true", "yes":
			return false, true
		}
	}
	return false, false
}

// extenderDnsPrivilegedPortRequested reports whether the dns carrier should
// also try 53: yes unless it is switched off. It is meaningful only when the
// role itself is on.
func extenderDnsPrivilegedPortRequested(environ func(string) string) bool {
	switch strings.ToLower(strings.TrimSpace(environ(extenderDns53Env))) {
	case "off", "0", "false", "no":
		return false
	}
	return true
}

// extenderRoleEligible reports whether a slot may hold the role. Only the
// direct slot qualifies: its egress is this host's own address, which is the
// address the role's carriers answer on. A proxied slot's traffic leaves
// through the proxy, so a listener here would advertise an address it cannot
// serve.
func extenderRoleEligible(proxySettings *connect.ProxySettings, directEnabled bool) bool {
	return directEnabled && proxySettings == nil
}

// extenderRoleConfig is the process-facing shape of the role. The defaults
// are the production ports; tests replace the listen seams and ports so they
// can bind loopback without a privileged port.
type extenderRoleConfig struct {
	keyPath           string
	ports             map[int][]connect.ExtenderConnectMode
	dnsPrivilegedPort bool
	// camouflage runs the tcp carrier camouflage (extender_camouflage.go),
	// captured for this role's lifetime.
	camouflage bool
	// disabledCarriers records settings captured for this role's lifetime.
	disabledCarriers map[string]bool
	// webRtc serves the peer-to-peer webrtc carrier (extender_webrtc.go).
	webRtc bool
	// webRtcSettings, when set, replaces the carrier's peer connection
	// settings (tests). Nil takes connect.DefaultWebRtcExtenderSettings.
	webRtcSettings *connect.WebRtcSettings
	retryInterval  time.Duration
	listen         func(network string, address string) (net.Listener, error)
	listenPacket   func(network string, address string) (net.PacketConn, error)
	forwardDialer  *net.Dialer
	// summaryAfter and summaryEmit, when set, replace the carrier summary's
	// timer and output (tests).
	summaryAfter func(time.Duration, func()) (stop func())
	summaryEmit  func(line string)
	// allowedHosts is the forward allow list. Empty refuses every forward
	// request, which is the server's default and upstream's network-space
	// behaviour; an open provider names its hosts here.
	allowedHosts []string
	// allowedSecrets, when non-empty, puts the extender in private mode:
	// every incoming request must carry a matching HMAC signature. Cleared
	// from config on start and kept only in extenderRole.allowedSecrets.
	allowedSecrets []string
	secretSource   string
	secretsErr     error
	// directory, when supplied by extenderManager, shares one process-wide
	// ExtenderDirectory with the provider's ExtenderNetworkClient instead of
	// creating a second directory over the same state file.
	directory *connect.ExtenderDirectory
	// configureActivator, when set, adjusts the activation settings before the
	// loop starts. Tests use it to pin the address families and shorten the
	// backoff; production leaves it nil.
	configureActivator func(*connect.ExtenderActivatorSettings)
	// fetchHello, when set, replaces the GET of the platform's /hello (tests)
	fetchHello func(ctx context.Context, inputs *extenderActivationInputs) ([]byte, error)
	// portMapping asks the router to forward the role's ports (extender_portmap.go).
	// Production sets it from the environment, and the zero value maps nothing.
	portMapping bool
	// portMappingPublicAddress, when set, replaces the check for a public IPv4
	// address, which needs no mapping (tests).
	portMappingPublicAddress func() bool
	// portMapWaitTimeout is how long the first activation waits for the router's
	// first answer, extenderPortMapWaitTimeout when zero (tests).
	portMapWaitTimeout time.Duration
	// configurePortMapper, when set, adjusts the mapper's settings before it is
	// built. Tests install fake routers and a clock through it.
	configurePortMapper func(*portmap.PortMapperSettings)
	// now, udpRetryLog and onCarriersChanged are optional test seams; nil uses
	// time.Now, tlog and no hook.
	now               func() time.Time
	udpRetryLog       func(line string)
	onCarriersChanged func()
}

// extenderAllowedHostsFromEnv reads the comma-separated forward allow list.
func extenderAllowedHostsFromEnv(getenv func(string) string) []string {
	var allowedHosts []string
	for _, host := range strings.Split(getenv("URNETWORK_EXTENDER_ALLOWED_HOSTS"), ",") {
		host = strings.TrimSpace(strings.ToLower(host))
		if host != "" {
			allowedHosts = append(allowedHosts, host)
		}
	}
	return allowedHosts
}

func defaultExtenderRoleConfig() extenderRoleConfig {
	allowedSecrets, secretSource, secretsErr := loadExtenderAllowedSecrets(os.Getenv, providerStatePath)
	config := extenderRoleConfig{
		ports: map[int][]connect.ExtenderConnectMode{
			connect.ExtenderTcpPort: {
				connect.ExtenderConnectModeTcpTls,
				connect.ExtenderConnectModeQuic,
			},
			connect.ExtenderDnsPort: {
				connect.ExtenderConnectModeDns,
			},
		},
		dnsPrivilegedPort: extenderDnsPrivilegedPortRequested(os.Getenv),
		portMapping:       portMappingEnabled(os.Getenv),
		webRtc:            extenderWebRtcEnabled(os.Getenv),
		allowedHosts:      extenderAllowedHostsFromEnv(os.Getenv),
		allowedSecrets:    allowedSecrets,
		secretSource:      secretSource,
		secretsErr:        secretsErr,
		retryInterval:     extenderTcpRetryInterval,
		listen:            net.Listen,
		listenPacket:      net.ListenPacket,
		// The forward egress is the direct slot's: a dialer with a bounded
		// connect and a keepalive, not the proxied client strategy.
		forwardDialer: &net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
			Control:   connect.ProviderDialControl,
		},
	}
	if value, ok := globalControlState.get(extenderCamouflageControlKey); !ok || !strings.EqualFold(value, "off") {
		config.camouflage = true
	}
	config.disabledCarriers = make(map[string]bool)
	udp53Explicit := false
	for _, item := range []struct{ key, name string }{
		{"extender_tcp443", "tcp 443"},
		{"extender_udp443", "udp 443"},
		{"extender_udp4053", "dns 4053"},
		{"extender_udp53", "dns 53"},
	} {
		disabled, explicit := extenderCarrierDisabled(item.key, os.Getenv)
		if disabled {
			config.disabledCarriers[item.name] = true
		}
		if item.key == "extender_udp53" && explicit {
			udp53Explicit = true
			config.dnsPrivilegedPort = !disabled
		}
	}
	if config.disabledCarriers["tcp 443"] || config.disabledCarriers["udp 443"] {
		var modes443 []connect.ExtenderConnectMode
		if !config.disabledCarriers["tcp 443"] {
			modes443 = append(modes443, connect.ExtenderConnectModeTcpTls)
		}
		if !config.disabledCarriers["udp 443"] {
			modes443 = append(modes443, connect.ExtenderConnectModeQuic)
		}
		if len(modes443) == 0 {
			delete(config.ports, connect.ExtenderTcpPort)
		} else {
			config.ports[connect.ExtenderTcpPort] = modes443
		}
	}
	if config.disabledCarriers["dns 4053"] {
		delete(config.ports, connect.ExtenderDnsPort)
	}
	if !udp53Explicit && config.disabledCarriers["dns 53"] {
		config.dnsPrivilegedPort = false
	}
	// An explicit 53 mode is needed when there is no 4053 mode to widen.
	if config.dnsPrivilegedPort && config.disabledCarriers["dns 4053"] {
		config.ports[connect.DefaultDnsPort] = []connect.ExtenderConnectMode{connect.ExtenderConnectModeDns}
	}
	return config
}

// loadOrCreateExtenderKeySeed loads the ed25519 seed from path, creating it
// on first use. A file that exists but does not hold exactly one seed is an
// error, never a reason to replace it: the public key is already the identity
// an activation and every signed record name, and silently rotating it would
// strand them.
func loadOrCreateExtenderKeySeed(path string) (seed []byte, created bool, returnErr error) {
	b, err := os.ReadFile(path)
	if err == nil {
		if len(b) != ed25519.SeedSize {
			return nil, false, fmt.Errorf(
				"%s holds %d bytes, want a %d-byte extender seed; refusing to replace it",
				path, len(b), ed25519.SeedSize,
			)
		}
		return b, false, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, false, err
	}
	seed, err = connect.NewExtenderKeySeed()
	if err != nil {
		return nil, false, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, false, err
	}
	if err := atomicWriteFile(path, seed, 0600); err != nil {
		return nil, false, err
	}
	// CreateTemp already creates 0600; the chmod makes the guarantee explicit
	// for a state directory whose umask or ACLs are unusual.
	if err := os.Chmod(path, 0600); err != nil {
		return nil, false, err
	}
	return seed, true, nil
}

// extenderKeyIdString is the short stable id of the identity public key, for
// a status line. It is a hint, not a secret.
func extenderKeyIdString(seed []byte) string {
	publicKey, err := connect.ExtenderPublicKeyFromSeed(seed)
	if err != nil {
		return ""
	}
	return hex.EncodeToString(connect.ExtenderKeyId(publicKey))
}

// extenderRole is one running serving role. Its goroutine owns the servers;
// every field read from /metrics or the status path is behind mu.
type extenderRole struct {
	// signalled, without blocking, when a server lost or regained a carrier
	carriersChangedC chan struct{}
	// signalled, without blocking, when a client that can receive webrtc
	// offers attached
	webRtcAttachedC chan struct{}

	ctx    context.Context
	cancel context.CancelFunc
	config extenderRoleConfig
	keyId  string

	mu sync.Mutex
	// the webrtc carrier, its answerer and the attached client's manager
	webRtcCarrier  *connect.WebRtcExtenderCarrier
	webRtcAnswerer connect.WebRtcExtenderOfferAnswerer
	webRtcManager  *connect.WebRtcManager

	lastStatusLine string
	lastStatusNote string
	readyLogged    bool
	keySeed        []byte
	allowedSecrets []string
	secretSource   string
	state          string
	note           string
	carriers       map[string]bool
	listenErrors   map[string]string
	dnsPorts       []int
	// bind failure class of each udp port that failed, by port
	udpPortReasons map[int]string
	servers        []*extender.ExtenderServer
	baseStats      extender.ExtenderStats
	// counts folded from retired servers, so the cumulative metrics do not
	// drop when a server leaves r.servers
	baseServiceCounts map[string]uint64
	baseServedCounts  map[string]uint64
	// tcpTried is set once tcp 443 has been attempted, so later failed attempts count as retries
	tcpTried bool
	// servers taken out of r.servers by shutdown whose counters are not yet folded
	closing                  []*extender.ExtenderServer
	baseRefusalCounts        map[string]uint64
	baseCarrierServedCounts  map[string]uint64
	baseCarrierRefusalCounts map[string]map[string]uint64
	// the cumulative per-carrier relayed bytes of retired servers, so the byte
	// totals survive when a server leaves the live set
	baseCarrierByteCounts map[string]extender.ExtenderCarrierByteStats
	baseServiceByteCounts extenderServiceByteCounts
	tcpRetries            int64
	// when tcp 443 first failed to bind and has not bound since (zero while it
	// is bound), and the process that held it when that was known. The main
	// health verdict and the status summary say so after 15 minutes.
	tcpBlockedSince time.Time
	tcpHolder       string

	// the activation loop, attached late by the direct slot (extender_activation.go)
	activator       *connect.ExtenderActivator
	activatorInputs *extenderActivationInputs
	// the tcp carrier camouflage and the server it feeds, both nil while off
	// (extender_camouflage.go)
	camouflage       *extender.ExtenderCamouflageRole
	camouflageServer *extender.ExtenderServer
	// the camouflage's standing as last logged, read and written by the
	// manager's tick alone
	camouflageStanding string
	// serializes attach, detach and replacement of the activation (extender_activation.go)
	activationMu sync.Mutex
	// directory holds the platform's root keys, which verify the signed record each
	// activation returns so renewals follow its lifetime. One per role, shared by
	// every slot's activation.
	probeVerify   func([]byte) bool
	probeRelease  func()
	probeClosed   bool
	directoryOnce sync.Once
	directory     *connect.ExtenderDirectory
	// discovery serves the directory feed and takes part in the gossip mesh
	// (extender_discovery.go). The directory and network host it needs are
	// set once the platform's keys are read, under mu.
	discovery            *extenderDiscovery
	discoveryDirectory   *connect.ExtenderDirectory
	discoveryNetworkHost string
	// the carrier set last reported to the activation, so a change is told to it once
	carrierSigKnown bool
	carrierSig      string
	// when the "tcp 443 is still held" reminder was last written
	lastTcpReminder time.Time
	// latest bind errors and reminder state for udp ports retried after start
	udpRetryErrors map[int]error
	udpRetryStates map[int]*extenderUdpRetryState
	// carrier losses and recoveries, logged once per window
	// (extender_carrier_summary.go)
	carrierSummary *extenderCarrierSummary
	// the router port mapping (extender_portmap.go): asked for the bound
	// carriers, asked again when they change, and closed with the role
	portMapRequests  []portmap.PortMapRequest
	portMapNotNeeded bool
	portMapper       *portmap.PortMapper

	ready     chan struct{}
	readyOnce sync.Once
	done      chan struct{}
}

// startExtenderRole loads the identity, starts the supervisor and returns
// once the role owns its state. Bind failures are reported asynchronously;
// only an identity or configuration error is returned here.
func startExtenderRole(ctx context.Context, config extenderRoleConfig) (*extenderRole, error) {
	if config.secretsErr != nil {
		return nil, config.secretsErr
	}
	allowedSecrets := slices.Clone(config.allowedSecrets)
	secretSource := config.secretSource
	// Keep secret values out of r.config (same rule as keySeed).
	config.allowedSecrets = nil
	keyPath := config.keyPath
	if keyPath == "" {
		p, err := providerStatePath(extenderKeyFileName)
		if err != nil {
			return nil, err
		}
		keyPath = p
	}
	seed, created, err := loadOrCreateExtenderKeySeed(keyPath)
	if err != nil {
		return nil, err
	}
	if config.retryInterval <= 0 {
		config.retryInterval = extenderTcpRetryInterval
	}
	if config.listen == nil {
		config.listen = net.Listen
	}
	if config.listenPacket == nil {
		config.listenPacket = net.ListenPacket
	}
	if len(config.allowedHosts) == 0 {
		tlog("🌉⚠️ [extender] no forward hosts configured (URNETWORK_EXTENDER_ALLOWED_HOSTS); every forward request will be refused\n")
	}
	if config.forwardDialer == nil {
		config.forwardDialer = &net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
			Control:   connect.ProviderDialControl,
		}
	}
	roleCtx, cancel := context.WithCancel(ctx)
	r := &extenderRole{
		ctx:                      roleCtx,
		cancel:                   cancel,
		config:                   config,
		carriersChangedC:         make(chan struct{}, 1),
		webRtcAttachedC:          make(chan struct{}, 1),
		keyId:                    extenderKeyIdString(seed),
		carrierSummary:           newExtenderCarrierSummary(config.summaryAfter, config.summaryEmit),
		state:                    extenderStateStarting,
		carriers:                 map[string]bool{},
		listenErrors:             map[string]string{},
		udpPortReasons:           map[int]string{},
		udpRetryErrors:           map[int]error{},
		udpRetryStates:           map[int]*extenderUdpRetryState{},
		baseServiceCounts:        map[string]uint64{},
		baseServedCounts:         map[string]uint64{},
		baseRefusalCounts:        map[string]uint64{},
		baseCarrierServedCounts:  map[string]uint64{},
		baseCarrierRefusalCounts: map[string]map[string]uint64{},
		baseCarrierByteCounts:    map[string]extender.ExtenderCarrierByteStats{},
		baseServiceByteCounts:    extenderServiceByteCounts{},
		ready:                    make(chan struct{}),
		done:                     make(chan struct{}),
	}
	r.setKeySeed(seed)
	r.setAllowedSecrets(allowedSecrets, secretSource)
	r.discovery = newExtenderDiscovery(roleCtx, func() { r.reconcileDiscovery() })
	if created {
		tlog("🌉 [extender] created identity key %s (0600)\n", keyPath)
	}
	globalExtenderRole.Store(r)
	go connect.HandleError(r.run, r.cancel)
	return r, nil
}

// setKeySeed keeps the identity out of the config struct, which the status
// and metrics paths must never be able to print.
func (r *extenderRole) setKeySeed(seed []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.keySeed = seed
}

func (r *extenderRole) setAllowedSecrets(secrets []string, source string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.allowedSecrets = slices.Clone(secrets)
	r.secretSource = source
}

func (r *extenderRole) allowedSecretsCopy() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.allowedSecrets)
}

func (r *extenderRole) isPrivate() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.allowedSecrets) > 0
}

func (r *extenderRole) secretCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.allowedSecrets)
}

func (r *extenderRole) secretSourceName() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.secretSource
}

// Ready closes once the first bind attempt has finished, whether it succeeded
// or not.
func (r *extenderRole) Ready() <-chan struct{} {
	return r.ready
}

// Done closes when the supervisor has stopped and every server is closed.
func (r *extenderRole) Done() <-chan struct{} {
	return r.done
}

// CloseAndWait cancels the role and joins its supervisor. Safe to call more
// than once and from the provider's shutdown path.
func (r *extenderRole) CloseAndWait() {
	r.cancel()
	<-r.done
}

func (r *extenderRole) tcpConfigured() bool {
	for _, modes := range r.config.ports {
		if slices.Contains(modes, connect.ExtenderConnectModeTcpTls) {
			return true
		}
	}
	return false
}

func (r *extenderRole) hasConfiguredCarriers() bool {
	for _, modes := range r.config.ports {
		if len(modes) > 0 {
			return true
		}
	}
	// webrtc binds no port; when it is on the role waits for the direct
	// slot's client even with every socket carrier turned off
	return r.config.webRtc
}

func (r *extenderRole) run() {
	defer close(r.done)
	defer globalExtenderRole.CompareAndSwap(r, nil)
	defer r.shutdown()

	if !r.hasConfiguredCarriers() {
		r.mu.Lock()
		r.carriers = map[string]bool{}
		r.dnsPorts = nil
		r.udpPortReasons = map[int]string{}
		r.state = extenderStateOff
		r.note = "all carriers disabled by setting"
		r.mu.Unlock()
		r.markReady()
		r.publishStatus("all carriers disabled by setting")
		<-r.ctx.Done()
		return
	}

	for {
		if r.ctx.Err() != nil {
			return
		}
		primary, primaryErr, err := r.startPrimary()
		if err != nil {
			r.setError(err)
			r.markReady()
			tlog("🌉❌ [extender] role failed: %v; retrying no faster than %s\n", err, r.config.retryInterval)
			if !r.waitRetry() {
				return
			}
			continue
		}
		if primary == nil {
			// No carrier bound. Nothing is left to watch, so wait out the
			// retry interval and try the whole role again.
			r.markReady()
			r.observeCarriers()
			timer := time.NewTimer(r.config.retryInterval)
			select {
			case <-r.ctx.Done():
				timer.Stop()
				return
			case <-r.webRtcAttachedC:
				timer.Stop()
			case <-timer.C:
			}
			continue
		}

		r.mu.Lock()
		r.servers = append(r.servers, primary)
		r.refreshLocked()
		r.mu.Unlock()
		r.reconcileDiscovery()
		r.markReady()
		// before the status, which tells the activation about the carriers: it
		// must not offer a port of a mapping about to be removed
		r.reconcilePortMapping()
		r.publishStatus("listening")

		// The primary server exists once tcp 443 was bound, or without it when
		// the webrtc carrier has a client or tcp is disabled. When tcp 443 is
		// configured and missing or lost while the role runs, retry it on its own
		// server so rebinding it never interrupts the udp carriers.
		tcpTimer := time.NewTimer(r.config.retryInterval)
		tcpRetryC := tcpTimer.C
		if !r.tcpConfigured() || r.tcpBound() {
			if !tcpTimer.Stop() {
				<-tcpTimer.C
			}
			tcpRetryC = nil
		}
		var tcpServer *extender.ExtenderServer
		var tcpErr chan error

		// Any configured, enabled udp port that failed to bind at start is
		// retried on the same interval on its own server, so rebinding it never
		// interrupts carriers already serving.
		configuredUdp := r.configuredUdpPorts()
		primaryOwnedUdp := r.recordPrimaryUdpState(primary, configuredUdp)
		udpServers := map[int]*extender.ExtenderServer{}
		udpServerDoneC := make(chan extenderUdpServerExit, len(configuredUdp)+1)
		udpTimer := time.NewTimer(r.config.retryInterval)
		udpRetryC := udpTimer.C
		if len(missingUdpPorts(configuredUdp, primaryOwnedUdp, udpServers)) == 0 {
			if !udpTimer.Stop() {
				<-udpTimer.C
			}
			udpRetryC = nil
		}

	inner:
		for {
			select {
			case <-r.ctx.Done():
				tcpTimer.Stop()
				udpTimer.Stop()
				return
			case <-r.carriersChangedC:
				r.mu.Lock()
				r.refreshLocked()
				r.mu.Unlock()
				r.reconcileDiscovery()
				r.reconcilePortMapping()
				r.publishStatus("carriers changed")
			case <-tcpRetryC:
				if !r.tcpBound() {
					var errCh chan error
					tcpServer, errCh = r.startTcpRetry()
					if tcpServer != nil {
						tcpErr = errCh
						r.mu.Lock()
						r.servers = append(r.servers, tcpServer)
						r.refreshLocked()
						r.mu.Unlock()
						r.reconcileDiscovery()
						r.reconcilePortMapping()
						r.publishStatus("tcp carrier recovered")
					}
				}
				tcpTimer.Reset(r.config.retryInterval)
			case <-udpRetryC:
				missing := missingUdpPorts(configuredUdp, primaryOwnedUdp, udpServers)
				recovered := false
				for _, spec := range missing {
					if r.ctx.Err() != nil {
						udpTimer.Stop()
						tcpTimer.Stop()
						return
					}
					srv := r.startUdpRetry(spec, udpServerDoneC)
					if srv != nil {
						udpServers[spec.port] = srv
						r.mu.Lock()
						delete(r.udpRetryErrors, spec.port)
						delete(r.udpRetryStates, spec.port)
						r.servers = append(r.servers, srv)
						r.refreshLocked()
						r.mu.Unlock()
						r.logUdpRetry(fmt.Sprintf("🌉✅ [extender] udp %d (%s) is bound again\n",
							spec.port, connect.ExtenderCarrierForConnectMode(spec.mode)))
						recovered = true
					}
				}
				if recovered {
					r.reconcileDiscovery()
					r.reconcilePortMapping()
					r.publishStatus("udp carrier recovered")
				}
				if len(missingUdpPorts(configuredUdp, primaryOwnedUdp, udpServers)) > 0 {
					udpTimer.Reset(r.config.retryInterval)
					udpRetryC = udpTimer.C
				} else {
					udpRetryC = nil
				}
			case exit := <-udpServerDoneC:
				if udpServers[exit.port] == exit.server {
					delete(udpServers, exit.port)
					r.retireServer(exit.server)
					r.reconcileDiscovery()
					r.reconcilePortMapping()
					r.publishStatus(fmt.Sprintf("udp %d carrier ended", exit.port))
					if udpRetryC == nil {
						udpTimer.Reset(r.config.retryInterval)
						udpRetryC = udpTimer.C
					}
				}
			case err := <-tcpErr:
				if tcpServer != nil {
					r.retireServer(tcpServer)
					tcpServer = nil
				}
				tcpErr = nil
				r.mu.Lock()
				r.note = fmt.Sprintf("tcp carrier ended: %v", err)
				r.mu.Unlock()
				r.publishStatus("tcp carrier ended")
				tcpTimer.Reset(r.config.retryInterval)
			case err := <-primaryErr:
				tcpTimer.Stop()
				udpTimer.Stop()
				r.retireServer(primary)
				// the recovered tcp carrier holds 443 too: retiring only the
				// primary would leave it orphaned and the restart in EADDRINUSE
				if tcpServer != nil {
					r.retireServer(tcpServer)
					tcpServer = nil
					tcpErr = nil
				}
				for port, srv := range udpServers {
					r.retireServer(srv)
					delete(udpServers, port)
				}
				r.mu.Lock()
				r.udpRetryErrors = map[int]error{}
				r.udpRetryStates = map[int]*extenderUdpRetryState{}
				r.note = fmt.Sprintf("primary serve ended: %v", err)
				r.mu.Unlock()
				r.publishStatus("primary ended")
				if !r.waitRetry() {
					return
				}
				break inner
			}
		}
	}
}

// startPrimary constructs and starts the server that owns every carrier. It
// binds tcp 443 first, the one port the platform requires (as upstream does),
// and hands the open listener to the core through its Listen seam. While that
// bind fails nothing else is bound: the host cannot be listed, so a udp or dns
// port would only be exposed for no client. It returns no server then, and the
// run loop tries again after the retry interval. A webrtc carrier with a client
// lists the host without tcp 443, so the other carriers are then served.
func (r *extenderRole) startPrimary() (*extender.ExtenderServer, chan error, error) {
	webRtcReady := r.webRtcReady()
	var held net.Listener
	if r.tcpConfigured() {
		var tcpErr error
		held, tcpErr = r.config.listen("tcp", fmt.Sprintf(":%d", connect.ExtenderTcpPort))
		if tcpErr != nil {
			if held != nil {
				held.Close()
				held = nil
			}
			r.recordListenError(connect.ExtenderCarrierTcp, tcpErr)
		}
		if tcpErr != nil && !webRtcReady {
			r.mu.Lock()
			retried := r.tcpTried
			r.tcpTried = true
			if retried {
				r.tcpRetries += 1
			}
			r.carriers = map[string]bool{}
			r.dnsPorts = nil
			r.udpPortReasons = map[int]string{}
			if r.state != extenderStateError {
				r.state = extenderStateTcpUnavailable
			}
			r.mu.Unlock()
			if retried {
				r.remindTcpStillHeld(tcpErr)
			}
			return nil, nil, nil
		}
		r.mu.Lock()
		r.tcpTried = true
		r.mu.Unlock()
	}
	ports := r.ports(held != nil)
	if len(ports) == 0 && !webRtcReady {
		if held != nil {
			held.Close()
		}
		if r.config.webRtc {
			// a webrtc-only host waits for the direct slot's client: the run
			// loop wakes on webRtcAttachedC instead of failing through retry
			r.mu.Lock()
			r.carriers = map[string]bool{}
			r.dnsPorts = nil
			r.udpPortReasons = map[int]string{}
			if r.state != extenderStateError {
				r.state = extenderStateUnavailable
			}
			r.note = "waiting for the direct slot's client to offer webrtc"
			r.mu.Unlock()
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("no extender carrier is configured")
	}
	server, camouflage, err := r.newServer(ports, held)
	if err != nil {
		if held != nil {
			held.Close()
		}
		return nil, nil, err
	}
	// Wait until every carrier bind has been attempted, so the role state and
	// the status line describe a complete carrier set.
	errCh := r.serve(server)
	select {
	case <-server.Listening():
		r.startCamouflage(server, camouflage)
		return server, errCh, nil
	case err := <-errCh:
		server.CloseAndWait()
		if err == nil {
			err = errors.New("extender server stopped before binding")
		}
		return nil, nil, err
	case <-r.ctx.Done():
		server.CloseAndWait()
		return nil, nil, nil
	}
}

// startTcpRetry binds tcp 443 again and serves it on its own server. Called
// only from the retry timer, so attempts are at least retryInterval apart.
func (r *extenderRole) startTcpRetry() (*extender.ExtenderServer, chan error) {
	r.mu.Lock()
	r.tcpRetries += 1
	r.mu.Unlock()

	held, err := r.config.listen("tcp", fmt.Sprintf(":%d", connect.ExtenderTcpPort))
	if err != nil {
		if held != nil {
			held.Close()
		}
		r.recordListenError(connect.ExtenderCarrierTcp, err)
		r.remindTcpStillHeld(err)
		return nil, nil
	}
	server, camouflage, err := r.newServer(map[int][]connect.ExtenderConnectMode{
		connect.ExtenderTcpPort: {connect.ExtenderConnectModeTcpTls},
	}, held)
	if err != nil {
		held.Close()
		r.mu.Lock()
		r.note = fmt.Sprintf("tcp retry server: %v", err)
		r.mu.Unlock()
		return nil, nil
	}
	errCh := make(chan error, 1)
	go connect.HandleError(func() { errCh <- server.ListenAndServe() }, r.cancel)
	select {
	case <-server.Listening():
		r.startCamouflage(server, camouflage)
		return server, errCh
	case err := <-errCh:
		server.CloseAndWait()
		if err != nil {
			r.mu.Lock()
			r.note = fmt.Sprintf("tcp retry server ended: %v", err)
			r.mu.Unlock()
		}
		return nil, nil
	case <-r.ctx.Done():
		server.CloseAndWait()
		return nil, nil
	}
}

// extenderTcpReminderInterval is how often a still-blocked tcp 443 is repeated
// in the log. The first failure is explained in full and the bind is retried
// every few minutes; repeating every retry would bury the log.
const extenderTcpReminderInterval = 30 * time.Minute

// remindTcpStillHeld writes a short reminder, at most every
// extenderTcpReminderInterval, that tcp 443 is still blocked, how many tries
// have failed and when the next one is.
func (r *extenderRole) remindTcpStillHeld(err error) {
	r.mu.Lock()
	if !r.lastTcpReminder.IsZero() && time.Since(r.lastTcpReminder) < extenderTcpReminderInterval {
		r.mu.Unlock()
		return
	}
	r.lastTcpReminder = time.Now()
	tries := r.tcpRetries
	r.mu.Unlock()
	who := ""
	if holder := tcpPortHolder(fmt.Sprint(connect.ExtenderTcpPort)); holder != "" {
		who = " (held by " + holder + ")"
		r.mu.Lock()
		r.tcpHolder = holder
		r.mu.Unlock()
	}
	next := clockLabel(time.Now().Add(r.config.retryInterval))
	if r.webRtcReady() {
		importantLogf("🌉⚠️ [extender] STILL BLOCKED: tcp 443 is unavailable%s after %d retries (%v). This host is offered over webrtc instead until it is freed. Next attempt at %s.\n",
			who, tries, err, next)
		return
	}
	importantLogf("🌉❌ [extender] STILL BLOCKED: tcp 443 is unavailable%s after %d retries (%v). This host is not listed and gets no clients until it is freed. Next attempt at %s.\n",
		who, tries, err, next)
}

// notifyActivatorOfCarriers tells the activation loop when the set of bound
// carriers or dns ports changed: the return of tcp 443 wakes the families that
// were held for it, any other change makes the next pass re-offer the carriers.
// Called after the role refreshed its carriers, outside r.mu.
func (r *extenderRole) notifyActivatorOfCarriers(carriers []string, dnsPorts []int) {
	dnsParts := make([]string, len(dnsPorts))
	for i, port := range dnsPorts {
		dnsParts[i] = fmt.Sprint(port)
	}
	signature := strings.Join(carriers, ",") + "|" + strings.Join(dnsParts, ",")
	r.mu.Lock()
	known := r.carrierSigKnown
	previous := r.carrierSig
	r.carrierSigKnown = true
	r.carrierSig = signature
	activator := r.activator
	r.mu.Unlock()
	if !known || previous == signature {
		return
	}
	if r.config.onCarriersChanged != nil {
		r.config.onCarriersChanged()
	}
	if activator == nil {
		return
	}
	prevCarriers, _, _ := strings.Cut(previous, "|")
	hadTcp := strings.Contains(prevCarriers, connect.ExtenderCarrierTcp)
	hasTcp := slices.Contains(carriers, connect.ExtenderCarrierTcp)
	if hasTcp && !hadTcp {
		importantLogf("🌉✅ [extender] tcp 443 is bound again: asking the platform to list this host now.\n")
		activator.TcpCarrierReturned()
		return
	}
	activator.CarriersChanged()
}

type extenderUdpPortSpec struct {
	port int
	mode connect.ExtenderConnectMode
}

type extenderUdpRetryState struct {
	retries    int64
	lastReason string
	lastLogged time.Time
}

type extenderUdpServerExit struct {
	port   int
	server *extender.ExtenderServer
	err    error
}

func (r *extenderRole) clockNow() time.Time {
	if r.config.now != nil {
		return r.config.now()
	}
	return time.Now()
}

func (r *extenderRole) logUdpRetry(line string) {
	if r.config.udpRetryLog != nil {
		r.config.udpRetryLog(line)
		return
	}
	tlog("%s", line)
}

// configuredUdpPorts returns the enabled udp carrier ports this role should
// serve, sorted by port. Mirrors ExtenderServer.listenPorts for dns 53.
func (r *extenderRole) configuredUdpPorts() []extenderUdpPortSpec {
	byPort := map[int]connect.ExtenderConnectMode{}
	for port, modes := range r.config.ports {
		if slices.Contains(modes, connect.ExtenderConnectModeQuic) {
			if port == connect.ExtenderTcpPort && r.config.disabledCarriers["udp 443"] {
				continue
			}
			byPort[port] = connect.ExtenderConnectModeQuic
		} else if slices.Contains(modes, connect.ExtenderConnectModeDns) {
			if port == connect.ExtenderDnsPort && r.config.disabledCarriers["dns 4053"] {
				continue
			}
			if port == connect.DefaultDnsPort && r.config.disabledCarriers["dns 53"] {
				continue
			}
			byPort[port] = connect.ExtenderConnectModeDns
		}
	}
	if r.config.dnsPrivilegedPort && !r.config.disabledCarriers["dns 53"] {
		hasDns := false
		for _, mode := range byPort {
			if mode == connect.ExtenderConnectModeDns {
				hasDns = true
				break
			}
		}
		if hasDns {
			if _, exists := byPort[connect.DefaultDnsPort]; !exists {
				byPort[connect.DefaultDnsPort] = connect.ExtenderConnectModeDns
			}
		}
	}
	ports := slices.Sorted(maps.Keys(byPort))
	specs := make([]extenderUdpPortSpec, 0, len(ports))
	for _, port := range ports {
		specs = append(specs, extenderUdpPortSpec{port: port, mode: byPort[port]})
	}
	return specs
}

// recordPrimaryUdpState records which configured udp ports the primary server
// bound at start (and therefore supervises itself), and seeds the retry log
// state for any udp port that failed at start so the first retry does not
// immediately repeat the initial bind error.
func (r *extenderRole) recordPrimaryUdpState(primary *extender.ExtenderServer, configured []extenderUdpPortSpec) map[int]bool {
	owned := map[int]bool{}
	carriers := primary.Carriers()
	dnsPorts := primary.DnsPorts()
	udpErrs := primary.UdpPortListenErrors()
	now := r.clockNow()

	r.mu.Lock()
	defer r.mu.Unlock()
	for _, spec := range configured {
		bound := false
		switch spec.mode {
		case connect.ExtenderConnectModeQuic:
			bound = slices.Contains(carriers, connect.ExtenderCarrierQuic)
		case connect.ExtenderConnectModeDns:
			bound = slices.Contains(dnsPorts, spec.port)
		}
		if bound {
			owned[spec.port] = true
			continue
		}
		if err := udpErrs[spec.port]; err != nil {
			r.udpRetryStates[spec.port] = &extenderUdpRetryState{
				lastReason: extender.ClassifyBindError(err),
				lastLogged: now,
			}
		}
	}
	return owned
}

func missingUdpPorts(configured []extenderUdpPortSpec, primaryOwned map[int]bool, udpServers map[int]*extender.ExtenderServer) []extenderUdpPortSpec {
	var missing []extenderUdpPortSpec
	for _, spec := range configured {
		if primaryOwned[spec.port] || udpServers[spec.port] != nil {
			continue
		}
		missing = append(missing, spec)
	}
	return missing
}

// startUdpRetry binds one missing udp port and serves it on its own server.
// Called only from the retry timer, so attempts are at least retryInterval
// apart and never interrupt carriers already serving.
func (r *extenderRole) startUdpRetry(spec extenderUdpPortSpec, doneC chan<- extenderUdpServerExit) *extender.ExtenderServer {
	held, err := r.config.listenPacket("udp", fmt.Sprintf(":%d", spec.port))
	if err != nil {
		if held != nil {
			held.Close()
		}
		r.recordUdpRetryFailure(spec, err)
		return nil
	}
	server, err := r.newUdpRetryServer(spec, held)
	if err != nil {
		held.Close()
		r.mu.Lock()
		r.note = fmt.Sprintf("udp %d retry server: %v", spec.port, err)
		r.mu.Unlock()
		return nil
	}
	errCh := make(chan error, 1)
	go connect.HandleError(func() {
		err := server.ListenAndServe()
		errCh <- err
		select {
		case doneC <- extenderUdpServerExit{port: spec.port, server: server, err: err}:
		case <-r.ctx.Done():
		}
	}, r.cancel)
	select {
	case <-server.Listening():
		return server
	case err := <-errCh:
		server.CloseAndWait()
		if err != nil {
			r.mu.Lock()
			r.note = fmt.Sprintf("udp %d retry server ended: %v", spec.port, err)
			r.mu.Unlock()
		}
		return nil
	case <-r.ctx.Done():
		server.CloseAndWait()
		return nil
	}
}

func (r *extenderRole) newUdpRetryServer(spec extenderUdpPortSpec, held net.PacketConn) (*extender.ExtenderServer, error) {
	r.mu.Lock()
	seed := slices.Clone(r.keySeed)
	r.mu.Unlock()
	if len(seed) == 0 {
		return nil, errors.New("extender identity seed is missing")
	}

	settings := extender.DefaultExtenderSettings()
	settings.IdentityKeySeed = seed
	settings.ProbePeerVerifier = r.verifyProbePeer
	// Only bind this single udp port; never widen to dns 53 or claim webrtc.
	settings.DnsPrivilegedPort = false
	settings.WebRtcCarrier = false
	var server *extender.ExtenderServer
	settings.ListenErrorHandler = func(carrier string, err error) {
		r.carrierListenFailed(server, carrier, err)
	}
	settings.CarriersChangeHandler = func() {
		r.observeCarriers()
		select {
		case r.carriersChangedC <- struct{}{}:
		default:
		}
	}
	var heldMu sync.Mutex
	settings.ListenPacket = func(network string, address string) (net.PacketConn, error) {
		heldMu.Lock()
		packetConn := held
		held = nil
		heldMu.Unlock()
		if packetConn != nil {
			return packetConn, nil
		}
		return r.config.listenPacket(network, address)
	}
	settings.DialContext = connect.PlatformDialContext(r.config.forwardDialer.DialContext)
	settings.DialPacketContext = settings.DialContext
	server = extender.NewExtenderServer(
		r.ctx,
		r.allowedSecretsCopy(),
		r.config.allowedHosts,
		map[int][]connect.ExtenderConnectMode{
			spec.port: {spec.mode},
		},
		r.config.forwardDialer,
		settings,
	)
	return server, nil
}

// recordUdpRetryFailure updates the port's error class and logs once when the
// failure state changes, then reminds no more often than
// extenderTcpReminderInterval. A permission failure is not repeated.
func (r *extenderRole) recordUdpRetryFailure(spec extenderUdpPortSpec, err error) {
	now := r.clockNow()
	reason := extender.ClassifyBindError(err)
	carrier := connect.ExtenderCarrierForConnectMode(spec.mode)

	r.mu.Lock()
	r.udpRetryErrors[spec.port] = err
	r.udpPortReasons[spec.port] = reason
	if !r.carriers[carrier] {
		r.listenErrors[carrier] = err.Error()
	}
	st := r.udpRetryStates[spec.port]
	if st == nil {
		st = &extenderUdpRetryState{}
		r.udpRetryStates[spec.port] = st
	}
	st.retries += 1
	tries := st.retries
	stateChanged := st.lastReason != reason
	// a missing permission does not pass by itself: say it once, never remind
	due := reason != extender.BindFailurePermissionDenied &&
		(st.lastLogged.IsZero() || now.Sub(st.lastLogged) >= extenderTcpReminderInterval)
	shouldLog := stateChanged || due
	if shouldLog {
		st.lastReason = reason
		st.lastLogged = now
	}
	r.mu.Unlock()

	if !shouldLog {
		return
	}
	next := clockLabel(now.Add(r.config.retryInterval))
	if reason == extender.BindFailurePermissionDenied {
		r.logUdpRetry(fmt.Sprintf("🌉⚠️ [extender] udp %d (%s) unavailable after %d retries (%v); needs CAP_NET_BIND_SERVICE or root. Next attempt at %s.\n",
			spec.port, carrier, tries, err, next))
		return
	}
	r.logUdpRetry(fmt.Sprintf("🌉⚠️ [extender] udp %d (%s) still unavailable after %d retries (%v). Next attempt at %s.\n",
		spec.port, carrier, tries, err, next))
}

// ports returns the carrier map for one server. Without a held tcp listener
// the tcp mode is removed and udp 443 plus dns 4053 remain.
func (r *extenderRole) ports(includeTcp bool) map[int][]connect.ExtenderConnectMode {
	ports := map[int][]connect.ExtenderConnectMode{}
	for port, modes := range r.config.ports {
		kept := make([]connect.ExtenderConnectMode, 0, len(modes))
		for _, mode := range modes {
			if !includeTcp && mode == connect.ExtenderConnectModeTcpTls {
				continue
			}
			kept = append(kept, mode)
		}
		if 0 < len(kept) {
			ports[port] = kept
		}
	}
	return ports
}

// newServer builds one core server. held, when not nil, is the already-bound
// tcp 443 listener the server takes ownership of on its first Listen call. A
// server that holds it also gets a camouflage, which the caller starts once the
// server is listening (startCamouflage).
func (r *extenderRole) newServer(ports map[int][]connect.ExtenderConnectMode, held net.Listener) (*extender.ExtenderServer, *extender.ExtenderCamouflageRole, error) {
	r.mu.Lock()
	seed := slices.Clone(r.keySeed)
	r.mu.Unlock()
	if len(seed) == 0 {
		return nil, nil, errors.New("extender identity seed is missing")
	}

	settings := extender.DefaultExtenderSettings()
	settings.IdentityKeySeed = seed
	// Activation attaches the shared directory after the listeners start.
	settings.ProbePeerVerifier = r.verifyProbePeer
	settings.DnsPrivilegedPort = r.config.dnsPrivilegedPort
	// lets the server stay up on webrtc alone; refreshLocked lists the
	// carrier only while a client is attached
	settings.WebRtcCarrier = r.config.webRtc
	var server *extender.ExtenderServer
	settings.ListenErrorHandler = func(carrier string, err error) {
		r.carrierListenFailed(server, carrier, err)
	}
	// a carrier that was lost or came back after serving started; the run loop
	// reads the new set (G2)
	settings.CarriersChangeHandler = func() {
		r.observeCarriers()
		select {
		case r.carriersChangedC <- struct{}{}:
		default:
		}
	}
	settings.ListenPacket = r.config.listenPacket
	// a client's stream to the platform is dialed by name from this host, so
	// that name follows the connection region too
	settings.DialContext = connect.PlatformDialContext(r.config.forwardDialer.DialContext)
	settings.DialPacketContext = settings.DialContext
	tcpHeld := held != nil
	settings.Listen = func(network string, address string) (net.Listener, error) {
		if held == nil {
			// a server that took the held tcp 443 listener binds it again
			// itself when that listener ends under it
			if _, tcp := ports[connect.ExtenderTcpPort]; tcp && tcpHeld {
				return r.config.listen(network, address)
			}
			return nil, fmt.Errorf("extender: no held listener for %s %s", network, address)
		}
		listener := held
		held = nil
		return listener, nil
	}
	var camouflage *extender.ExtenderCamouflageRole
	if r.config.camouflage && held != nil {
		var err error
		if camouflage, err = newProviderExtenderCamouflage(seed); err != nil {
			return nil, nil, err
		}
		camouflage.ConfigureServer(settings)
	}
	server = extender.NewExtenderServer(
		r.ctx,
		r.allowedSecretsCopy(),
		r.config.allowedHosts,
		ports,
		r.config.forwardDialer,
		settings,
	)
	return server, camouflage, nil
}

// carrierListenFailed records a carrier that did not bind, or that was lost
// while its server was serving. A lost carrier is rebuilt by the server, so it
// does not get the blocked-port advice of a first bind.
func (r *extenderRole) carrierListenFailed(server *extender.ExtenderServer, carrier string, err error) {
	select {
	case <-server.Listening():
	default:
		r.recordListenError(carrier, err)
		return
	}
	where, ports := carrierListenLostPorts(carrier, server.UdpPortListenErrors(), server.DnsPorts())
	message := err.Error()
	if ports != "" {
		message = ports + ": " + message
	}
	r.mu.Lock()
	previous := r.listenErrors[carrier]
	r.listenErrors[carrier] = message
	if carrier == connect.ExtenderCarrierTcp && r.tcpBlockedSince.IsZero() {
		r.tcpBlockedSince = time.Now()
	}
	r.mu.Unlock()
	if previous == message {
		return
	}
	importantLogf("🌉❌ [extender] the %s carrier%s is not listening: %v. It is bound again on its own, so no action is needed unless this repeats.\n", carrier, where, err)
}

// carrierListenLostPorts names the lost ports of a multi-port carrier so a
// loss of one dns port is not reported as the whole carrier. The port label
// also enters the dedupe message, so a later loss of another port with the
// same error still logs once.
func carrierListenLostPorts(carrier string, udpErrors map[int]error, dnsPorts []int) (where string, ports string) {
	if carrier != connect.ExtenderCarrierDns {
		return "", ""
	}
	bound := map[int]bool{}
	for _, port := range dnsPorts {
		bound[port] = true
	}
	missing := []int{}
	for port, err := range udpErrors {
		if err != nil && !bound[port] {
			missing = append(missing, port)
		}
	}
	if len(missing) == 0 {
		return "", ""
	}
	slices.Sort(missing)
	labels := make([]string, len(missing))
	for i, port := range missing {
		labels[i] = fmt.Sprintf("port %d", port)
	}
	ports = strings.Join(labels, " and ")
	return " on " + ports, ports
}

// serve starts the server goroutine and returns the channel its error arrives
// on. The caller registers the server once Listening has closed.
func (r *extenderRole) serve(server *extender.ExtenderServer) chan error {
	errCh := make(chan error, 1)
	go connect.HandleError(func() { errCh <- server.ListenAndServe() }, r.cancel)
	return errCh
}

func (r *extenderRole) recordListenError(carrier string, err error) {
	message := err.Error()
	r.mu.Lock()
	previous := r.listenErrors[carrier]
	r.listenErrors[carrier] = message
	r.mu.Unlock()
	if previous == message {
		return
	}
	// a bind below 1024 needs a capability: say so once, because the bare
	// permission error reads like a bug rather than a deployment choice
	hint := ""
	if errors.Is(err, fs.ErrPermission) {
		hint = "; port 443 needs CAP_NET_BIND_SERVICE (setcap cap_net_bind_service=+ep <binary>) or root"
	}
	if carrier == connect.ExtenderCarrierTcp {
		who := ""
		holder := tcpPortHolder(fmt.Sprint(connect.ExtenderTcpPort))
		if holder != "" {
			who = " Port 443 is held by " + holder + "."
		}
		r.mu.Lock()
		if r.tcpBlockedSince.IsZero() {
			r.tcpBlockedSince = time.Now()
		}
		if holder != "" {
			r.tcpHolder = holder
		}
		r.mu.Unlock()
		if r.webRtcReady() {
			importantLogf("🌉⚠️ [extender] CANNOT USE tcp 443: %v.%s%s This host is offered over webrtc instead. The bind is retried every %s.\n",
				err, who, hint, r.config.retryInterval)
			r.mu.Lock()
			r.lastTcpReminder = time.Now()
			r.mu.Unlock()
			return
		}
		importantLogf("🌉❌ [extender] CANNOT USE tcp 443: %v.%s%s "+
			"The platform proves an extender by dialing back to it on tcp 443, so while that port is taken this host will NOT be listed "+
			"and no clients will be sent to it, so every other extender port stays closed until tcp 443 can be bound. "+
			"Free the port (stop or move whatever holds it). The bind is retried every %s; next attempt at %s.\n",
			err, who, hint, r.config.retryInterval, clockLabel(time.Now().Add(r.config.retryInterval)))
		r.mu.Lock()
		r.lastTcpReminder = time.Now()
		r.mu.Unlock()
		return
	}
	if carrier == connect.ExtenderCarrierDns && strings.Contains(message, ":53") {
		// 53 is the optional second dns port. Its failure never removes the
		// carrier: 4053 is bound and serves.
		tlog("🌉⚠️ [extender] dns 53 unavailable: %v; keeping %d\n", err, connect.ExtenderDnsPort)
		return
	}
	tlog("🌉❌ [extender] %s carrier unavailable: %v%s\n", carrier, err, hint)
}

// foldCountsLocked adds a retired or closed server's counters to the role's base
// so the cumulative totals do not drop when it leaves r.servers. One helper for
// every way a server leaves, so none of them can forget a counter.
func (r *extenderRole) foldCountsLocked(
	stats extender.ExtenderStats,
	serviceCounts, servedCounts, refusalCounts map[string]uint64,
	carrierServedCounts map[string]uint64,
	carrierRefusalCounts map[string]map[string]uint64,
	carrierByteCounts map[string]extender.ExtenderCarrierByteStats,
	serviceByteCounts extenderServiceByteCounts,
) {
	if r.baseServiceByteCounts == nil {
		r.baseServiceByteCounts = extenderServiceByteCounts{}
	}
	r.baseServiceByteCounts.add(serviceByteCounts)
	r.baseStats.IngressByteCount += stats.IngressByteCount
	r.baseStats.IngressReadCount += stats.IngressReadCount
	r.baseStats.EgressByteCount += stats.EgressByteCount
	r.baseStats.EgressReadCount += stats.EgressReadCount
	for service, count := range serviceCounts {
		r.baseServiceCounts[service] += count
	}
	for service, count := range servedCounts {
		r.baseServedCounts[service] += count
	}
	for stage, count := range refusalCounts {
		r.baseRefusalCounts[stage] += count
	}
	if r.baseCarrierServedCounts == nil {
		r.baseCarrierServedCounts = map[string]uint64{}
	}
	for carrier, count := range carrierServedCounts {
		r.baseCarrierServedCounts[carrier] += count
	}
	if r.baseCarrierRefusalCounts == nil {
		r.baseCarrierRefusalCounts = map[string]map[string]uint64{}
	}
	for carrier, stages := range carrierRefusalCounts {
		dst := r.baseCarrierRefusalCounts[carrier]
		if dst == nil {
			dst = map[string]uint64{}
			r.baseCarrierRefusalCounts[carrier] = dst
		}
		for stage, count := range stages {
			dst[stage] += count
		}
	}
	if r.baseCarrierByteCounts == nil {
		r.baseCarrierByteCounts = map[string]extender.ExtenderCarrierByteStats{}
	}
	for carrier, byteStats := range carrierByteCounts {
		base := r.baseCarrierByteCounts[carrier]
		base.Carrier = carrier
		base.IngressBytes += byteStats.IngressBytes
		base.EgressBytes += byteStats.EgressBytes
		base.ConnsTotal += byteStats.ConnsTotal
		base.IngressBytesV4 += byteStats.IngressBytesV4
		base.IngressBytesV6 += byteStats.IngressBytesV6
		base.EgressBytesV4 += byteStats.EgressBytesV4
		base.EgressBytesV6 += byteStats.EgressBytesV6
		base.ConnsTotalV4 += byteStats.ConnsTotalV4
		base.ConnsTotalV6 += byteStats.ConnsTotalV6
		r.baseCarrierByteCounts[carrier] = base
	}
}

func (r *extenderRole) retireServer(server *extender.ExtenderServer) {
	// before the server goes, whose splice dial the camouflage's passes use
	r.stopCamouflage(server)
	// the counters are atomic and survive close, so sample after the drain:
	// requests that finish while CloseAndWait runs must count
	server.CloseAndWait()
	stats := server.Stats()
	serviceCounts := server.ServiceCounts()
	servedCounts := server.ServedCounts()
	refusalCounts := server.RefusalCounts()
	carrierServedCounts := server.CarrierServedCounts()
	carrierRefusalCounts := server.CarrierRefusalCounts()
	carrierByteCounts := server.CarrierByteStats(time.Now())
	serviceByteCounts := server.ServiceByteCounts()
	r.mu.Lock()
	defer r.mu.Unlock()
	index := slices.Index(r.servers, server)
	if index < 0 {
		// already retired: folding the counts again would double count
		return
	}
	r.servers = slices.Delete(r.servers, index, index+1)
	r.foldCountsLocked(stats, serviceCounts, servedCounts, refusalCounts, carrierServedCounts, carrierRefusalCounts, carrierByteCounts, serviceByteCounts)
	r.refreshLocked()
}

func (r *extenderRole) refreshLocked() {
	carriers := map[string]bool{}
	dnsPorts := map[int]bool{}
	udpPortReasons := map[int]string{}
	// The pre-bound tcp failure never reaches the core's own error map, so
	// keep the role-level entries and merge the servers' over them.
	listenErrors := maps.Clone(r.listenErrors)
	for _, server := range r.servers {
		for _, carrier := range server.Carriers() {
			carriers[carrier] = true
		}
		for _, port := range server.DnsPorts() {
			dnsPorts[port] = true
		}
		for carrier, err := range server.ListenErrors() {
			listenErrors[carrier] = err.Error()
		}
		for port, err := range server.UdpPortListenErrors() {
			udpPortReasons[port] = extender.ClassifyBindError(err)
		}
	}
	for port, err := range r.udpRetryErrors {
		if err != nil {
			udpPortReasons[port] = extender.ClassifyBindError(err)
		}
	}
	// a port that bound on any server has no failure
	for port := range dnsPorts {
		delete(udpPortReasons, port)
	}
	if carriers[connect.ExtenderCarrierQuic] {
		delete(udpPortReasons, connect.ExtenderTcpPort)
		for port, modes := range r.config.ports {
			if slices.Contains(modes, connect.ExtenderConnectModeQuic) {
				delete(udpPortReasons, port)
			}
		}
	}
	r.udpPortReasons = udpPortReasons
	for carrier := range carriers {
		delete(listenErrors, carrier)
	}
	if r.webRtcManager == nil {
		delete(carriers, connect.ExtenderCarrierWebRtc)
	}
	r.carriers = carriers
	r.listenErrors = listenErrors
	if carriers[connect.ExtenderCarrierTcp] {
		// tcp 443 is bound: the block, if there was one, is over
		r.tcpBlockedSince = time.Time{}
		r.tcpHolder = ""
	}
	r.dnsPorts = slices.Sorted(maps.Keys(dnsPorts))
	switch {
	case len(r.servers) == 0 || len(carriers) == 0:
		if r.state != extenderStateError {
			if r.tcpConfigured() && listenErrors[connect.ExtenderCarrierTcp] != "" {
				r.state = extenderStateTcpUnavailable
			} else {
				r.state = extenderStateUnavailable
			}
		}
	case r.tcpConfigured() && !carriers[connect.ExtenderCarrierTcp] && !carriers[connect.ExtenderCarrierWebRtc]:
		r.state = extenderStateTcpUnavailable
	default:
		r.state = extenderStateServing
	}
}

func (r *extenderRole) tcpBound() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.carriers[connect.ExtenderCarrierTcp]
}

func (r *extenderRole) setError(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.state = extenderStateError
	r.note = err.Error()
}

func (r *extenderRole) markReady() {
	r.readyOnce.Do(func() { close(r.ready) })
}

// waitRetry waits one retry interval, returning false when the role is
// shutting down.
func (r *extenderRole) waitRetry() bool {
	timer := time.NewTimer(r.config.retryInterval)
	defer timer.Stop()
	select {
	case <-r.ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (r *extenderRole) verifyProbePeer(key []byte) bool {
	r.mu.Lock()
	verify := r.probeVerify
	r.mu.Unlock()
	return verify != nil && verify(key)
}

func (r *extenderRole) shutdown() {
	// written first: what the teardown closes was not lost
	r.carrierSummary.close()
	r.mu.Lock()
	r.probeClosed = true
	if r.probeRelease != nil {
		defer r.probeRelease()
		r.probeRelease, r.probeVerify = nil, nil
	}
	r.mu.Unlock()
	// detach the discovery handlers and drain their streams before the
	// servers close
	if r.discovery != nil {
		r.discovery.stop()
	}
	r.mu.Lock()
	servers := slices.Clone(r.servers)
	r.servers = nil
	// still visible to snapshots until folded, so the totals never dip
	r.closing = append(r.closing, servers...)
	activator := r.activator
	r.activator = nil
	r.activatorInputs = nil
	portMapper := r.portMapper
	r.mu.Unlock()
	// closing joins the activation loop, whose carrier closures take r.mu
	if activator != nil {
		activator.Close()
	}
	// ends the carrier's waits, so the servers' drain is not held by them
	r.closeWebRtc()
	// removes the router's mappings, which the router would otherwise hold
	// until their lease ends
	if portMapper != nil {
		portMapper.Close()
	}
	// Close every server first, then read its counters: they are atomic and
	// survive close, and requests that finish while CloseAndWait drains must
	// count. Reading before the close lost them, and the service and refusal
	// counts were never folded at all, so a stopped role forgot its history.
	r.stopCamouflage(nil)
	for _, server := range servers {
		server.CloseAndWait()
	}
	r.mu.Lock()
	for _, server := range servers {
		r.foldCountsLocked(
			server.Stats(),
			server.ServiceCounts(),
			server.ServedCounts(),
			server.RefusalCounts(),
			server.CarrierServedCounts(),
			server.CarrierRefusalCounts(),
			server.CarrierByteStats(time.Now()),
			server.ServiceByteCounts(),
		)
	}
	r.closing = slices.DeleteFunc(r.closing, func(c *extender.ExtenderServer) bool { return slices.Contains(servers, c) })
	r.carriers = map[string]bool{}
	r.dnsPorts = nil
	r.udpPortReasons = map[int]string{}
	r.state = extenderStateClosed
	r.mu.Unlock()
	r.markReady()
	r.publishStatus("stopped")
}

// extenderRoleSnapshot is the lock-free view of the role for the status line
// and /metrics. Relay counters are summed over every server still live plus
// the totals of servers already retired.
type extenderRoleSnapshot struct {
	Enabled      bool
	Private      bool
	SecretCount  int
	SecretSource string
	State        string
	Note         string
	Carriers     []string
	ListenErrors map[string]string
	DnsPorts     []int
	// bind failure class (extender.BindFailure*) of each udp port that failed
	UdpPortReasons map[int]string
	// Dns53Disabled is the operator's setting that turns dns 53 off.
	Dns53Disabled bool
	// Dns53Requested is true when this role was asked to bind dns 53.
	Dns53Requested bool
	Connections    int
	Stats          extender.ExtenderStats
	TcpRetries     int64
	// TcpBlockedSince is zero while tcp 443 is bound, TcpHolder the process
	// that held it when known.
	TcpBlockedSince time.Time
	TcpHolder       string
	// per-service requests and per-stage refusals, summed over every server
	// the role currently owns
	ServiceCounts map[string]uint64
	// requests accepted and handed a stream (extender.ExtenderServer.ServedCounts)
	ServedCounts         map[string]uint64
	RefusalCounts        map[string]uint64
	CarrierServedCounts  map[string]uint64
	CarrierRefusalCounts map[string]map[string]uint64
	// per-carrier relayed bytes, rates and minute history, summed over every
	// server the role owns plus the cumulative bytes of retired ones
	CarrierBytes map[string]extender.ExtenderCarrierByteStats
	// every byte the extender moved, by service and carrier, summed the same way
	ServiceBytes extenderServiceByteCounts
	// the router port mapping (extender_portmap.go)
	PortMapping *extenderPortMappingReading
}

func (r *extenderRole) snapshot() extenderRoleSnapshot {
	r.mu.Lock()
	servers := append(slices.Clone(r.servers), r.closing...)
	baseServiceCounts := maps.Clone(r.baseServiceCounts)
	baseServedCounts := maps.Clone(r.baseServedCounts)
	baseRefusalCounts := maps.Clone(r.baseRefusalCounts)
	baseCarrierServedCounts := maps.Clone(r.baseCarrierServedCounts)
	baseCarrierRefusalCounts := map[string]map[string]uint64{}
	for carrier, stages := range r.baseCarrierRefusalCounts {
		baseCarrierRefusalCounts[carrier] = maps.Clone(stages)
	}
	baseCarrierByteCounts := map[string]extender.ExtenderCarrierByteStats{}
	for carrier, byteStats := range r.baseCarrierByteCounts {
		baseCarrierByteCounts[carrier] = byteStats
	}
	serviceBytes := extenderServiceByteCounts{}
	serviceBytes.add(r.baseServiceByteCounts)
	discovery := r.discovery
	snapshot := extenderRoleSnapshot{
		Enabled:        true,
		Private:        len(r.allowedSecrets) > 0,
		SecretCount:    len(r.allowedSecrets),
		SecretSource:   r.secretSource,
		State:          r.state,
		Note:           r.note,
		ListenErrors:   maps.Clone(r.listenErrors),
		DnsPorts:       slices.Clone(r.dnsPorts),
		UdpPortReasons: maps.Clone(r.udpPortReasons),
		Dns53Disabled:  r.config.disabledCarriers["dns 53"],
		Dns53Requested: r.config.dnsPrivilegedPort || len(r.config.ports[connect.DefaultDnsPort]) > 0,
		Stats:          r.baseStats,
		TcpRetries:     r.tcpRetries,

		TcpBlockedSince: r.tcpBlockedSince,
		TcpHolder:       r.tcpHolder,
	}
	for carrier := range r.carriers {
		snapshot.Carriers = append(snapshot.Carriers, carrier)
	}
	slices.Sort(snapshot.Carriers)
	r.mu.Unlock()
	// read once r.mu is free: the reading takes it itself
	snapshot.PortMapping = r.portMappingReading()

	// retired servers' counts are folded into the base maps, so the cumulative
	// counters keep their totals when a server leaves
	snapshot.ServiceCounts = baseServiceCounts
	snapshot.ServedCounts = baseServedCounts
	snapshot.RefusalCounts = baseRefusalCounts
	snapshot.CarrierServedCounts = baseCarrierServedCounts
	snapshot.CarrierRefusalCounts = baseCarrierRefusalCounts
	if snapshot.ServiceCounts == nil {
		snapshot.ServiceCounts = map[string]uint64{}
	}
	if snapshot.ServedCounts == nil {
		snapshot.ServedCounts = map[string]uint64{}
	}
	if snapshot.RefusalCounts == nil {
		snapshot.RefusalCounts = map[string]uint64{}
	}
	if snapshot.CarrierServedCounts == nil {
		snapshot.CarrierServedCounts = map[string]uint64{}
	}
	if snapshot.CarrierRefusalCounts == nil {
		snapshot.CarrierRefusalCounts = map[string]map[string]uint64{}
	}
	snapshot.CarrierBytes = mergeCarrierByteStats(baseCarrierByteCounts, servers, time.Now())
	for _, server := range servers {
		serviceBytes.add(server.ServiceByteCounts())
	}
	if discovery != nil {
		// the gossip peers this host dialed, which no server sees
		serviceBytes.add(extenderServiceByteCounts{
			{Service: extender.ExtenderByteServiceGossip, Carrier: extender.ExtenderByteOutbound}: discovery.dialedBytes.Count(),
		})
	}
	snapshot.ServiceBytes = serviceBytes
	for _, server := range servers {
		for service, count := range server.ServiceCounts() {
			snapshot.ServiceCounts[service] += count
		}
		for service, count := range server.ServedCounts() {
			snapshot.ServedCounts[service] += count
		}
		for stage, count := range server.RefusalCounts() {
			snapshot.RefusalCounts[stage] += count
		}
		for carrier, count := range server.CarrierServedCounts() {
			snapshot.CarrierServedCounts[carrier] += count
		}
		for carrier, stages := range server.CarrierRefusalCounts() {
			dst := snapshot.CarrierRefusalCounts[carrier]
			if dst == nil {
				dst = map[string]uint64{}
				snapshot.CarrierRefusalCounts[carrier] = dst
			}
			for stage, count := range stages {
				dst[stage] += count
			}
		}
		stats := server.Stats()
		snapshot.Stats.IngressByteCount += stats.IngressByteCount
		snapshot.Stats.IngressReadCount += stats.IngressReadCount
		snapshot.Stats.EgressByteCount += stats.EgressByteCount
		snapshot.Stats.EgressReadCount += stats.EgressReadCount
		snapshot.Connections += server.ConnectionCount()
	}
	return snapshot
}

// mergeCarrierByteStats builds the role's per-carrier byte picture from the
// cumulative bytes of retired servers plus every live server's reading.
// Cumulative counters sum; rates sum; the minute histories add positionally,
// which is exact because every server's minutes are computed against the same
// now and so name the same absolute minutes.
func mergeCarrierByteStats(
	base map[string]extender.ExtenderCarrierByteStats,
	servers []*extender.ExtenderServer,
	now time.Time,
) map[string]extender.ExtenderCarrierByteStats {
	out := map[string]extender.ExtenderCarrierByteStats{}
	for carrier, byteStats := range base {
		out[carrier] = byteStats
	}
	for _, server := range servers {
		for carrier, serverStats := range server.CarrierByteStats(now) {
			merged := out[carrier]
			merged.Carrier = carrier
			merged.IngressBytes += serverStats.IngressBytes
			merged.EgressBytes += serverStats.EgressBytes
			merged.LiveConns += serverStats.LiveConns
			merged.ConnsTotal += serverStats.ConnsTotal
			merged.RateInBps += serverStats.RateInBps
			merged.RateOutBps += serverStats.RateOutBps
			merged.IngressBytesV4 += serverStats.IngressBytesV4
			merged.IngressBytesV6 += serverStats.IngressBytesV6
			merged.EgressBytesV4 += serverStats.EgressBytesV4
			merged.EgressBytesV6 += serverStats.EgressBytesV6
			merged.LiveConnsV4 += serverStats.LiveConnsV4
			merged.LiveConnsV6 += serverStats.LiveConnsV6
			merged.ConnsTotalV4 += serverStats.ConnsTotalV4
			merged.ConnsTotalV6 += serverStats.ConnsTotalV6
			if len(serverStats.Minutes) > 0 {
				if len(merged.Minutes) == 0 {
					merged.Minutes = slices.Clone(serverStats.Minutes)
				} else {
					for i := 0; i < len(serverStats.Minutes) && i < len(merged.Minutes); i++ {
						merged.Minutes[i] += serverStats.Minutes[i]
					}
				}
			}
			out[carrier] = merged
		}
	}
	return out
}

// sampleCarrierRates folds every server's cumulative per-carrier counters into
// its rate and minute history, on the periodic tick.
func (r *extenderRole) sampleCarrierRates(now time.Time) {
	r.mu.Lock()
	servers := slices.Clone(r.servers)
	r.mu.Unlock()
	for _, server := range servers {
		server.SampleCarrierRates(now)
	}
}

func (r *extenderRole) publishStatus(note string) {
	r.observeCarriers()
	snapshot := r.snapshot()
	r.notifyActivatorOfCarriers(snapshot.Carriers, snapshot.DnsPorts)
	summary := extenderRoleSummary(snapshot)
	policy := r.forwardPolicySummary()

	r.mu.Lock()
	changed := summary != r.lastStatusLine || note != r.lastStatusNote
	firstServing := snapshot.State == extenderStateServing && !r.readyLogged
	if changed {
		r.lastStatusLine = summary
		r.lastStatusNote = note
	}
	if firstServing {
		r.readyLogged = true
	}
	r.mu.Unlock()

	// one line a human can read at 3am, then only when something changes:
	// the counters live in /metrics, not in a repeated dump
	if firstServing {
		tlog("🌉✅ [extender] ready — %s; %s\n", summary, policy)
		return
	}
	if !changed {
		return
	}
	if snapshot.State == extenderStateServing {
		tlog("🌉✅ [extender] %s\n", summary)
		return
	}
	if note == "" {
		note = summary
	}
	mark := "🌉"
	switch snapshot.State {
	case extenderStateTcpUnavailable, extenderStateUnavailable, extenderStateError:
		mark = "🌉❌"
	}
	tlog("%s [extender] %s — %s\n", mark, snapshot.State, note)
}

// extenderRoleSummary says what the role is serving in words, not keys.
func extenderRoleSummary(snapshot extenderRoleSnapshot) string {
	up := make([]string, 0, 3)
	down := make([]string, 0, 3)
	for _, carrier := range []string{
		connect.ExtenderCarrierTcp,
		connect.ExtenderCarrierQuic,
		connect.ExtenderCarrierDns,
		connect.ExtenderCarrierWebRtc,
	} {
		if slices.Contains(snapshot.Carriers, carrier) {
			up = append(up, carrier)
			continue
		}
		if _, failed := snapshot.ListenErrors[carrier]; failed {
			down = append(down, carrier)
		}
	}
	switch {
	case len(up) == 0:
		return "not serving: no carrier is listening"
	case len(down) == 0:
		return "serving on " + englishJoin(up)
	default:
		return "serving on " + englishJoin(up) + "; " + englishJoin(down) + " unavailable"
	}
}

func (r *extenderRole) forwardPolicySummary() string {
	if len(r.config.allowedHosts) == 0 {
		return "forwards are disabled: set URNETWORK_EXTENDER_ALLOWED_HOSTS to the hosts clients may ask for"
	}
	if len(r.config.allowedHosts) == 1 {
		return "forwards allowed for 1 host"
	}
	return fmt.Sprintf("forwards allowed for %d hosts", len(r.config.allowedHosts))
}

// englishJoin renders ["a","b","c"] as "a, b and c".
func englishJoin(items []string) string {
	switch len(items) {
	case 0:
		return ""
	case 1:
		return items[0]
	case 2:
		return items[0] + " and " + items[1]
	default:
		return strings.Join(items[:len(items)-1], ", ") + " and " + items[len(items)-1]
	}
}

// extenderRoleMetricsText renders the role for connect.PrometheusHandler.
// Every series is emitted even before the role starts, so a dashboard sees a
// stable zero rather than a gap.
func extenderRoleMetricsText() string {
	snapshot := extenderRoleSnapshot{State: extenderStateOff}
	if role := globalExtenderRole.Load(); role != nil {
		snapshot = role.snapshot()
	}
	return renderExtenderRoleMetrics(snapshot)
}

func renderExtenderRoleMetrics(snapshot extenderRoleSnapshot) string {
	enabled := 0
	if snapshot.Enabled {
		enabled = 1
	}
	state := snapshot.State
	if state == "" {
		state = extenderStateOff
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# HELP urnet_extender_enabled 1 when this provider runs the extender serving role.\n")
	fmt.Fprintf(&b, "# TYPE urnet_extender_enabled gauge\n")
	fmt.Fprintf(&b, "urnet_extender_enabled %d\n", enabled)
	privateVal := 0
	if snapshot.Private {
		privateVal = 1
	}
	fmt.Fprintf(&b, "# HELP urnet_extender_private 1 when the extender requires a shared secret (private mode).\n")
	fmt.Fprintf(&b, "# TYPE urnet_extender_private gauge\n")
	fmt.Fprintf(&b, "urnet_extender_private %d\n", privateVal)
	fmt.Fprintf(&b, "# HELP urnet_extender_state Extender role state, one series per state.\n")
	fmt.Fprintf(&b, "# TYPE urnet_extender_state gauge\n")
	for _, candidate := range extenderRoleStates {
		value := 0
		if candidate == state {
			value = 1
		}
		fmt.Fprintf(&b, "urnet_extender_state{state=%s} %d\n", connect.PrometheusLabelValue(candidate), value)
	}
	fmt.Fprintf(&b, "# HELP urnet_extender_carrier_listening 1 when the carrier is listening.\n")
	fmt.Fprintf(&b, "# TYPE urnet_extender_carrier_listening gauge\n")
	for _, carrier := range []string{
		connect.ExtenderCarrierTcp,
		connect.ExtenderCarrierQuic,
		connect.ExtenderCarrierDns,
		connect.ExtenderCarrierWebRtc,
	} {
		value := 0
		if slices.Contains(snapshot.Carriers, carrier) {
			value = 1
		}
		fmt.Fprintf(&b, "urnet_extender_carrier_listening{carrier=%s} %d\n", connect.PrometheusLabelValue(carrier), value)
	}
	fmt.Fprintf(&b, "# HELP urnet_extender_requests_total Extender requests by service, cumulative.\n")
	fmt.Fprintf(&b, "# TYPE urnet_extender_requests_total counter\n")
	for _, service := range []string{"proxy", "forward", "gossip", "feed", "probe", "other"} {
		fmt.Fprintf(&b, "urnet_extender_requests_total{service=%s} %d\n",
			connect.PrometheusLabelValue(service), snapshot.ServiceCounts[service])
	}
	fmt.Fprintf(&b, "# HELP urnet_extender_refused_total Extender requests refused, by stage, cumulative.\n")
	fmt.Fprintf(&b, "# TYPE urnet_extender_refused_total counter\n")
	refusalStages := make([]string, 0, len(snapshot.RefusalCounts))
	for stage := range snapshot.RefusalCounts {
		refusalStages = append(refusalStages, stage)
	}
	slices.Sort(refusalStages)
	for _, stage := range refusalStages {
		fmt.Fprintf(&b, "urnet_extender_refused_total{stage=%s} %d\n",
			connect.PrometheusLabelValue(stage), snapshot.RefusalCounts[stage])
	}
	fmt.Fprintf(&b, "# HELP urnet_extender_carrier_requests_total Extender requests by carrier and outcome, cumulative.\n")
	fmt.Fprintf(&b, "# TYPE urnet_extender_carrier_requests_total counter\n")
	for _, carrier := range extender.ExtenderCarrierPorts() {
		served := snapshot.CarrierServedCounts[carrier]
		var refused uint64
		for _, count := range snapshot.CarrierRefusalCounts[carrier] {
			refused += count
		}
		fmt.Fprintf(&b, "urnet_extender_carrier_requests_total{carrier=%s,outcome=\"served\"} %d\n",
			connect.PrometheusLabelValue(carrier), served)
		fmt.Fprintf(&b, "urnet_extender_carrier_requests_total{carrier=%s,outcome=\"refused\"} %d\n",
			connect.PrometheusLabelValue(carrier), refused)
	}
	fmt.Fprintf(&b, "# HELP urnet_extender_carrier_refused_total Extender requests refused by carrier and stage, cumulative.\n")
	fmt.Fprintf(&b, "# TYPE urnet_extender_carrier_refused_total counter\n")
	for _, carrier := range extender.ExtenderCarrierPorts() {
		stages := snapshot.CarrierRefusalCounts[carrier]
		if len(stages) == 0 {
			continue
		}
		stageNames := make([]string, 0, len(stages))
		for stage := range stages {
			stageNames = append(stageNames, stage)
		}
		slices.Sort(stageNames)
		for _, stage := range stageNames {
			fmt.Fprintf(&b, "urnet_extender_carrier_refused_total{carrier=%s,stage=%s} %d\n",
				connect.PrometheusLabelValue(carrier), connect.PrometheusLabelValue(stage), stages[stage])
		}
	}
	fmt.Fprintf(&b, "# HELP urnet_extender_carrier_listen_error 1 when the carrier's last bind failed.\n")
	fmt.Fprintf(&b, "# TYPE urnet_extender_carrier_listen_error gauge\n")
	for _, carrier := range []string{
		connect.ExtenderCarrierTcp,
		connect.ExtenderCarrierQuic,
		connect.ExtenderCarrierDns,
	} {
		value := 0
		if 0 < len(snapshot.ListenErrors[carrier]) {
			value = 1
		}
		fmt.Fprintf(&b, "urnet_extender_carrier_listen_error{carrier=%s} %d\n", connect.PrometheusLabelValue(carrier), value)
	}
	fmt.Fprintf(&b, "# HELP urnet_extender_dns53_state 1 for the current state of dns port 53.\n")
	fmt.Fprintf(&b, "# TYPE urnet_extender_dns53_state gauge\n")
	current := dns53State(snapshot)
	for _, state := range dns53States {
		value := 0
		if state == current {
			value = 1
		}
		fmt.Fprintf(&b, "urnet_extender_dns53_state{state=%s} %d\n", connect.PrometheusLabelValue(state), value)
	}
	fmt.Fprintf(&b, "# HELP urnet_extender_connections_active Connections open over every extender carrier.\n")
	fmt.Fprintf(&b, "# TYPE urnet_extender_connections_active gauge\n")
	fmt.Fprintf(&b, "urnet_extender_connections_active %d\n", snapshot.Connections)
	fmt.Fprintf(&b, "# HELP urnet_extender_relay_bytes_total Bytes the extender relayed, by direction.\n")
	fmt.Fprintf(&b, "# TYPE urnet_extender_relay_bytes_total counter\n")
	fmt.Fprintf(&b, "urnet_extender_relay_bytes_total{dir=\"ingress\"} %d\n", snapshot.Stats.IngressByteCount)
	fmt.Fprintf(&b, "urnet_extender_relay_bytes_total{dir=\"egress\"} %d\n", snapshot.Stats.EgressByteCount)
	fmt.Fprintf(&b, "# HELP urnet_extender_carrier_bytes_total Bytes the extender relayed per carrier, direction and family.\n")
	fmt.Fprintf(&b, "# TYPE urnet_extender_carrier_bytes_total counter\n")
	for _, carrier := range extender.ExtenderCarrierPorts() {
		byteStats := snapshot.CarrierBytes[carrier]
		fmt.Fprintf(&b, "urnet_extender_carrier_bytes_total{carrier=%s,direction=\"ingress\",family=\"v4\"} %d\n",
			connect.PrometheusLabelValue(carrier), byteStats.IngressBytesV4)
		fmt.Fprintf(&b, "urnet_extender_carrier_bytes_total{carrier=%s,direction=\"ingress\",family=\"v6\"} %d\n",
			connect.PrometheusLabelValue(carrier), byteStats.IngressBytesV6)
		fmt.Fprintf(&b, "urnet_extender_carrier_bytes_total{carrier=%s,direction=\"egress\",family=\"v4\"} %d\n",
			connect.PrometheusLabelValue(carrier), byteStats.EgressBytesV4)
		fmt.Fprintf(&b, "urnet_extender_carrier_bytes_total{carrier=%s,direction=\"egress\",family=\"v6\"} %d\n",
			connect.PrometheusLabelValue(carrier), byteStats.EgressBytesV6)
		// a webrtc peer address is not always readable
		if carrier == connect.ExtenderCarrierWebRtc {
			fmt.Fprintf(&b, "urnet_extender_carrier_bytes_total{carrier=%s,direction=\"ingress\",family=\"unknown\"} %d\n",
				connect.PrometheusLabelValue(carrier), byteStats.IngressBytes-byteStats.IngressBytesV4-byteStats.IngressBytesV6)
			fmt.Fprintf(&b, "urnet_extender_carrier_bytes_total{carrier=%s,direction=\"egress\",family=\"unknown\"} %d\n",
				connect.PrometheusLabelValue(carrier), byteStats.EgressBytes-byteStats.EgressBytesV4-byteStats.EgressBytesV6)
		}
	}
	writeExtenderServiceByteMetrics(&b, snapshot.ServiceBytes)
	fmt.Fprintf(&b, "# HELP urnet_extender_carrier_connections Relayed connections open now over each extender carrier and family.\n")
	fmt.Fprintf(&b, "# TYPE urnet_extender_carrier_connections gauge\n")
	for _, carrier := range extender.ExtenderCarrierPorts() {
		byteStats := snapshot.CarrierBytes[carrier]
		fmt.Fprintf(&b, "urnet_extender_carrier_connections{carrier=%s,family=\"v4\"} %d\n",
			connect.PrometheusLabelValue(carrier), byteStats.LiveConnsV4)
		fmt.Fprintf(&b, "urnet_extender_carrier_connections{carrier=%s,family=\"v6\"} %d\n",
			connect.PrometheusLabelValue(carrier), byteStats.LiveConnsV6)
		if carrier == connect.ExtenderCarrierWebRtc {
			fmt.Fprintf(&b, "urnet_extender_carrier_connections{carrier=%s,family=\"unknown\"} %d\n",
				connect.PrometheusLabelValue(carrier), byteStats.LiveConns-byteStats.LiveConnsV4-byteStats.LiveConnsV6)
		}
	}
	fmt.Fprintf(&b, "# HELP urnet_extender_tcp_retry_total Attempts to take tcp 443 after a bind failure.\n")
	fmt.Fprintf(&b, "# TYPE urnet_extender_tcp_retry_total counter\n")
	fmt.Fprintf(&b, "urnet_extender_tcp_retry_total %d\n", snapshot.TcpRetries)
	fmt.Fprintf(&b, "# HELP urnet_extender_discovery_state Extender discovery state.\n# TYPE urnet_extender_discovery_state gauge\n")
	discovery := currentExtenderDiscoverySnapshot()
	for _, candidate := range []string{extenderDiscoveryStateOff, extenderDiscoveryStateWaiting, extenderDiscoveryStateRunning, extenderDiscoveryStateFeedOnly, extenderDiscoveryStateFailed} {
		value := 0
		if discovery.State == candidate {
			value = 1
		}
		fmt.Fprintf(&b, "urnet_extender_discovery_state{state=%s} %d\n", connect.PrometheusLabelValue(candidate), value)
	}
	fmt.Fprintf(&b, "# HELP urnet_extender_discovery_peers Discovery mesh peers.\n# TYPE urnet_extender_discovery_peers gauge\nurnet_extender_discovery_peers %d\n", discovery.Peers)
	fmt.Fprintf(&b, "# HELP urnet_extender_discovery_feed_subscribers Discovery feed subscribers.\n# TYPE urnet_extender_discovery_feed_subscribers gauge\nurnet_extender_discovery_feed_subscribers %d\n", discovery.FeedSubscribers)
	writeGossipDialMetrics(&b, discovery.DialStats)
	return b.String()
}
