package main

import (
	"context"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/urnetwork/connect"
)

// extenderManager owns the extender role for the life of the process. The role
// itself (extender_role.go) is one running supervisor; the manager decides
// whether there should be one right now and starts or stops it to match:
//
//   - the operator's setting (`urnet-tools extender on|off`, on by default)
//   - whether the direct slot is enabled: only the direct slot's egress is this
//     host's own address, which is the address the carriers answer on
//
// It also holds the late-bound activation inputs, which only exist once the
// direct slot has authenticated, and hands them to whichever role is running.
// Every change of state is announced in the log with the reason, so there is
// never a silent "off".
type extenderManager struct {
	mu sync.Mutex

	ctx           context.Context
	environ       func(string) string
	directEnabled func() bool
	newConfig     func() extenderRoleConfig
	startRole     func(ctx context.Context, config extenderRoleConfig) (*extenderRole, error)

	role   *extenderRole
	inputs *extenderActivationInputs

	// Shared process-lifetime directory and B5 probe attestation manager.
	directory *connect.ExtenderDirectory
	probes    *extenderProbeManager

	// the platform api url, which names the platform's own hosts the extender
	// must forward to for the platform to prove it (extender_hosts.go)
	apiUrl string

	// attachMu makes saving a slot's inputs and installing its activation one step,
	// so two attaches cannot interleave and leave the role running one slot's
	// activation while the manager tracks another. It is taken before m.mu and
	// never while holding it.
	attachMu sync.Mutex
	// attachHook, when set by a test, runs between saving the inputs and installing
	// the activation, to hold an attach there.
	attachAfterStartHook func()
	attachHook           func()

	// the last reason the role is not running, so a periodic check does not
	// repeat a line that has not changed
	lastOffLine string
	lastBadEnv  string
	// discoveryLog and discoveryLogRole are owned by the Start ticker goroutine.
	discoveryLog     discoveryLogState
	discoveryLogRole *extenderRole
	// why the role is off, for status. Empty while it runs.
	offReason string

	// requests served for clients, kept across restarts (extender_tally.go)
	tally         *extenderTally
	tallyLoaded   bool
	tallyLastSave time.Time

	// bytes relayed per carrier and IP family, kept across restarts
	// (extender_bytes_tally.go)
	bytesTally       *extenderBytesTally
	bytesTallyLoaded bool

	// the last traffic log line (extender_service_bytes.go)
	trafficLog extenderTrafficLogState
}

var globalExtenderManager = newExtenderManager()

func newExtenderManager() *extenderManager {
	return &extenderManager{
		environ:       os.Getenv,
		directEnabled: isDirectEnabled,
		newConfig:     defaultExtenderRoleConfig,
		startRole:     startExtenderRole,
		probes:        newExtenderProbeManager(),
	}
}

// extenderManagerPollInterval is how often the manager re-reads whether direct
// providing is enabled, which `provider direct on|off` changes without telling
// the manager.
const extenderManagerPollInterval = 15 * time.Second

// SetApiUrl tells the manager which platform it serves. Call it before Start.
func (m *extenderManager) SetApiUrl(apiUrl string) {
	m.mu.Lock()
	m.apiUrl = apiUrl
	m.mu.Unlock()
}

// Start binds the manager to the process and starts the role if it should run.
// It returns at once; the role binds its ports asynchronously. The role is
// closed when ctx ends, and wg is held until it has closed.
func (m *extenderManager) Start(ctx context.Context, wg *sync.WaitGroup) {
	m.mu.Lock()
	m.ctx = ctx
	m.mu.Unlock()
	m.Reconcile("startup")

	// seed recovery runs for the process, apart from the role: it needs no
	// inbound port and does nothing until a mirror is configured
	seedDone := m.startSeedRecovery(ctx)

	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(extenderManagerPollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				<-seedDone
				m.probes.Close()
				m.stop("the provider is shutting down")
				m.closeDirectory()
				m.SaveTally()
				return
			case <-ticker.C:
				m.Reconcile("periodic check")
				m.sampleTally()
				m.sampleCarrierRates()
				m.logExtenderTraffic(time.Now())
				if role := m.Role(); role != nil {
					role.logCamouflageStatus()
				}
				m.logDiscoveryHealth(time.Now())
			}
		}
	}()
}

// isExtenderCarrierKey identifies settings that replace the running role.
func isExtenderCarrierKey(key string) bool {
	switch key {
	case "extender_tcp443", "extender_udp443", "extender_udp4053", "extender_udp53", extenderCamouflageControlKey:
		return true
	}
	return false
}

// carrierChangeOnSet reports whether storing value for key flips whether the
// extender carriers should be running. An unset key follows its environment
// default (on when unset). The control socket's set and the queued-override
// merge both decide the restart from this one function.
func carrierChangeOnSet(key, value, oldValue string, hadOld bool) bool {
	if !isExtenderCarrierKey(key) {
		return false
	}
	oldOn := extenderCarrierEnvEnabled(key, os.Getenv)
	if hadOld {
		oldOn = !strings.EqualFold(oldValue, "off")
	}
	return oldOn != !strings.EqualFold(value, "off")
}

// carrierChangeOnClear reports whether clearing key flips whether the extender
// carriers should be running. Clearing a key returns it to its environment
// default (on when unset).
func carrierChangeOnClear(key, oldValue string, hadOld bool) bool {
	if !isExtenderCarrierKey(key) || !hadOld {
		return false
	}
	defaultOn := extenderCarrierEnvEnabled(key, os.Getenv)
	return !strings.EqualFold(oldValue, "off") != defaultOn
}

// RestartCarriers replaces only an active role. It must run after the control
// transaction unlocks: draining a role can take time. The manager lock orders
// competing replacements, each of which reads the latest persisted settings.
func (m *extenderManager) RestartCarriers() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.restartCarriersLocked(false)
}

func (m *extenderManager) restartCarriersIfChanged() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.restartCarriersLocked(true)
}

// ReloadSecrets re-reads the configured extender shared secrets and restarts
// the running role if the secret set changed (or if loading failed, failing
// closed). Safe to call from the control socket.
func (m *extenderManager) ReloadSecrets() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.role == nil {
		return m.reconcileLocked("extender secrets changed")
	}
	secrets, _, err := loadExtenderAllowedSecrets(m.environ, providerStatePath)
	if err == nil && slices.Equal(secrets, m.role.allowedSecretsCopy()) {
		return nil
	}
	m.stopLocked("extender secrets changed")
	return m.reconcileLocked("extender secrets changed")
}

func (m *extenderManager) restartCarriersLocked(onlyIfChanged bool) error {
	if m.role == nil {
		return nil
	}
	if onlyIfChanged {
		config := m.newConfig()
		current := config.disabledCarriers
		applied := m.role.config.disabledCarriers
		changed := config.camouflage != m.role.config.camouflage
		for _, name := range []string{"tcp 443", "udp 443", "dns 4053", "dns 53"} {
			changed = changed || current[name] != applied[name]
		}
		if !changed {
			return nil
		}
	}
	m.stopLocked("extender carrier settings changed")
	return m.reconcileLocked("extender carrier settings changed")
}

// Reconcile starts or stops the role so it matches the setting and the direct
// slot. Safe to call from any goroutine, any number of times.
func (m *extenderManager) Reconcile(why string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reconcileLocked(why)
}

func (m *extenderManager) reconcileLocked(why string) error {
	if m.ctx == nil || m.ctx.Err() != nil {
		return nil
	}
	on, source := extenderSetting(m.environ)
	if bad := extenderUnrecognisedEnv(m.environ); bad == "" {
		m.lastBadEnv = ""
	} else if m.role == nil && bad != m.lastBadEnv {
		m.lastBadEnv = bad
		importantLogf("🌉⚠️ [extender] ignoring %s=%q: it is not on or off, so the default (on) applies. Use `urnet-tools extender off` to turn the extender off.\n", extenderEnv, bad)
	}
	direct := m.directEnabled()

	switch {
	case on && direct:
		if m.role != nil {
			select {
			case <-m.role.Done():
				dead := m.role
				m.role = nil
				dead.CloseAndWait()
				m.sampleTallyLocked(dead)
				importantLogf("🌉❌ [extender] the role stopped on its own; starting it again\n")
			default:
			}
		}
		if m.role == nil {
			// a failed start keeps its reason and its dedupe marker, so a
			// start that keeps failing is retried at every check but logged once
			return m.startLocked(why, source)
		}
	case m.role != nil:
		reason := m.notRunningReason(on, source, direct)
		m.stopLocked(reason)
	default:
		reason := m.notRunningReason(on, source, direct)
		m.offReason = reason
		line := "🌉 [extender] off: " + reason
		if line != m.lastOffLine {
			m.lastOffLine = line
			importantLogf("%s\n", line)
		}
	}
	return nil
}

func (m *extenderManager) notRunningReason(on bool, source string, direct bool) string {
	if !on {
		return "turned off by " + source + ". Turn it back on with: urnet-tools extender on"
	}
	if !direct {
		return "direct providing is disabled, and the extender only runs on the direct slot. Turn direct back on with: provider direct on"
	}
	return "unknown"
}

func (m *extenderManager) startLocked(why string, source string) error {
	config := m.newConfig()
	// the platform's own hosts are always allowed, with any the operator added
	// on top: its activation probe forwards to its api host through this role
	config.allowedHosts = mergeExtenderHosts(extenderPlatformAllowedHosts(m.apiUrl), config.allowedHosts)
	if config.directory == nil && m.apiUrl != "" {
		config.directory = m.ensureDirectoryLocked()
	}
	role, err := m.startRole(m.ctx, config)
	if err != nil {
		m.offReason = "the role could not start: " + err.Error()
		line := "🌉❌ [extender] FAILED to start: " + err.Error() + ". The extender is not running. It will be retried in " + extenderManagerPollInterval.String() + "."
		if line != m.lastOffLine {
			m.lastOffLine = line
			importantLogf("%s\n", line)
		}
		return err
	}
	m.role = role
	extenderDiscoveryApplyMu.Lock()
	mode := extenderDiscoveryOn
	if role.isPrivate() {
		// Public gossip and feed peers cannot authenticate to a private
		// extender and a private extender must not advertise itself to the
		// public gossip mesh.
		mode = extenderDiscoveryOff
	} else if saved, ok := globalControlState.get("extender_discovery"); ok {
		if validExtenderDiscoveryMode(saved) {
			mode = normalizeExtenderDiscoveryMode(saved)
		} else {
			importantLogf("🌉⚠️ [extender] invalid saved discovery mode %q; using the default on.\n", saved)
		}
	}
	if err := role.setDiscoveryMode(mode); err != nil {
		importantLogf("🌉⚠️ [extender] could not apply discovery setting: %s\n", err)
	}
	extenderDiscoveryApplyMu.Unlock()
	m.offReason = ""
	m.lastOffLine = ""
	if role.isPrivate() {
		src := role.secretSourceName()
		if src == "" {
			src = "configuration"
		}
		importantLogf("🌉✅ [extender] started in private mode (%s; %d shared secret(s) from %s). Public activation and public discovery are skipped.\n", why, role.secretCount(), src)
	} else {
		importantLogf("🌉✅ [extender] started (%s; setting from %s). It listens for censored clients on tcp 443 (required), then udp 443 and dns 4053, then asks the platform to list this host.\n", why, source)
	}
	// the new role's counters start from zero
	m.tallyRef().Rebase()
	m.bytesTallyRef().Rebase()
	if m.inputs != nil && !role.isPrivate() {
		role.StartActivation(m.inputs)
	}
	return nil
}

func (m *extenderManager) stop(reason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopLocked(reason)
}

func (m *extenderManager) stopLocked(reason string) {
	if m.role == nil {
		return
	}
	role := m.role
	m.role = nil
	m.offReason = reason
	// the stop line carries the reason, so the periodic check must not repeat
	// it as an "off:" line
	m.lastOffLine = "🌉 [extender] off: " + reason
	importantLogf("🌉 [extender] stopping: %s\n", reason)
	// CloseAndWait joins the supervisor, which never takes the manager lock
	role.CloseAndWait()
	// sample AFTER the drain: requests that finish while it runs must count, and
	// the closed role's snapshot keeps its folded counts
	m.sampleTallyLocked(role)
	importantLogf("🌉 [extender] stopped. It no longer listens, and the platform will stop sending clients to this host once its record expires.\n")
}

// AttachActivation hands the manager what the activation needs from the direct
// slot: the api url, a getter for the live client jwt and a direct-only
// strategy. They exist only after the slot authenticates, which is after the
// role starts, so the activation is attached late. The activation stops when
// the slot's context ends (for example `provider direct off`).
func (m *extenderManager) AttachActivation(inputs *extenderActivationInputs) {
	// Saving the inputs and installing the activation are one step. Without this,
	// two attaches could interleave: the second saves and installs, then the first
	// installs over it, leaving the role running the first slot's activation while
	// the manager tracks the second, and nothing would stop the first when the
	// second ends.
	m.attachMu.Lock()
	defer m.attachMu.Unlock()
	// a slot that has already ended is not tracked, and gets no activation
	if inputs.ctx.Err() != nil {
		return
	}
	m.mu.Lock()
	previous := m.inputs
	m.inputs = inputs
	role := m.role
	m.mu.Unlock()
	if m.attachHook != nil {
		m.attachHook()
	}
	if role != nil {
		role.StartActivation(inputs)
	}
	if m.attachAfterStartHook != nil {
		m.attachAfterStartHook()
	}
	installed := role != nil && role.activationOwnedBy(inputs)
	if inputs.ctx.Err() != nil && !installed {
		// This slot ended before its activation was installed, so the role
		// skipped it and still runs the previous slot's. Track that slot again,
		// so the manager and the role keep agreeing about who owns the loop.
		m.mu.Lock()
		if m.inputs == inputs {
			if previous != nil && previous.ctx.Err() == nil {
				m.inputs = previous
			} else {
				m.inputs = nil
			}
		}
		m.mu.Unlock()
		// an ended previous slot stops its own loop through its detach goroutine
		return
	}
	// An installed activation always gets its detach watcher, even when the slot
	// ended a moment after it was installed: the watcher then fires at once and
	// stops it, leaving the role and the manager both without it.
	go func() {
		<-inputs.ctx.Done()
		m.DetachActivation(inputs)
	}()
}

// ActivationTokenChanged passes on that the direct slot's token was renewed.
func (m *extenderManager) ActivationTokenChanged() {
	if role := m.Role(); role != nil {
		role.activationTokenChanged()
	}
}

// DetachActivation drops the inputs of a slot that ended and stops the
// activation that used them.
func (m *extenderManager) DetachActivation(inputs *extenderActivationInputs) {
	m.mu.Lock()
	if m.inputs == inputs {
		m.inputs = nil
	}
	role := m.role
	m.mu.Unlock()
	if role != nil {
		role.StopActivation(inputs)
	}
}

func (m *extenderManager) ensureDirectoryLocked() *connect.ExtenderDirectory {
	if m.directory == nil && m.ctx != nil && m.ctx.Err() == nil {
		// a slot's probes can build the directory before the role starts
		on, _ := extenderSetting(m.environ)
		m.directory, _ = newProviderExtenderDirectory(m.ctx, m.apiUrl, on && m.directEnabled())
	}
	return m.directory
}

// platformDirectory is the process's extender directory, built on first use.
// Nil in a command that does not run the provider.
func (m *extenderManager) platformDirectory() *connect.ExtenderDirectory {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.apiUrl == "" {
		return nil
	}
	return m.ensureDirectoryLocked()
}

func (m *extenderManager) closeDirectory() {
	m.mu.Lock()
	dir := m.directory
	m.directory = nil
	m.mu.Unlock()
	if dir != nil {
		dir.Close()
	}
}

// AttachProviderProbe installs an authenticated provider slot's B5 probe
// attestor and ping reporter on the process-lifetime ExtenderNetworkClient
// (direct slots) or a per-slot ExtenderProbeAttestation runner over the shared
// directory (proxied slots). The returned func detaches and closes the slot's
// reporter/runner cleanly and is idempotent.
func (m *extenderManager) AttachProviderProbe(inputs *extenderProbeSlotInputs) func() {
	m.mu.Lock()
	processCtx := m.ctx
	apiUrl := m.apiUrl
	if apiUrl == "" && inputs != nil {
		apiUrl = inputs.apiUrl
	}
	if m.apiUrl == "" && apiUrl != "" {
		m.apiUrl = apiUrl
	}
	directory := m.ensureDirectoryLocked()
	probes := m.probes
	m.mu.Unlock()
	if probes == nil {
		return func() {}
	}
	return probes.attach(processCtx, apiUrl, directory, inputs)
}

// Role is the running role, nil when the extender is off.
func (m *extenderManager) Role() *extenderRole {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.role
}

// OffReason is why the role is not running, empty while it runs.
func (m *extenderManager) OffReason() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.role != nil {
		return ""
	}
	return m.offReason
}

// tallyRef returns the tally, loading it from disk the first time. Caller holds
// m.mu or is the only user.
func (m *extenderManager) tallyRef() *extenderTally {
	if m.tally == nil {
		path, err := providerStatePath(extenderTallyFileName)
		if err != nil {
			path = ""
		}
		m.tally = newExtenderTally(path)
	}
	if !m.tallyLoaded {
		m.tallyLoaded = true
		if m.tally.path != "" {
			if err := m.tally.Load(); err != nil {
				importantLogf("🌉⚠️ [extender] the saved request tally %s could not be read (%v); counting from zero. The file will be replaced.\n", m.tally.path, err)
			}
		}
	}
	return m.tally
}

// bytesTallyRef returns the byte tally, loading it from disk the first time.
// Caller holds m.mu or is the only user.
func (m *extenderManager) bytesTallyRef() *extenderBytesTally {
	if m.bytesTally == nil {
		path, err := providerStatePath(extenderBytesTallyFileName)
		if err != nil {
			path = ""
		}
		m.bytesTally = newExtenderBytesTally(path)
	}
	if !m.bytesTallyLoaded {
		m.bytesTallyLoaded = true
		if m.bytesTally.path != "" {
			if err := m.bytesTally.Load(); err != nil {
				importantLogf("🌉⚠️ [extender] the saved byte tally %s could not be read (%v); counting from zero. A file that cannot be read is kept and merged once it can, and one with bad contents is replaced.\n", m.bytesTally.path, err)
			}
		}
	}
	return m.bytesTally
}

// bytesLifetime is the saved per-carrier byte totals and when they began.
func (m *extenderManager) bytesLifetime() (time.Time, map[string]extenderBytesLifetime) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.bytesTallyRef().Lifetime()
}

// serviceBytesLifetime is the saved per-service byte totals and when they began.
func (m *extenderManager) serviceBytesLifetime() (time.Time, map[string]extenderBytesLifetime) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.bytesTallyRef().ServicesLifetime()
}

// sampleTally folds the CURRENT role's served counters into the tally and saves
// it at most once a minute. It reads the role under the manager lock rather than
// taking one from the caller: a role handed in before a replacement would be
// sampled after the tally had been rebased for its successor, and its cumulative
// total would be counted a second time.
func (m *extenderManager) sampleTally() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sampleTallyLocked(m.role)
}

// sampleCarrierRates folds every live server's cumulative per-carrier byte
// counters into its rate and minute history. Called on the periodic tick.
func (m *extenderManager) sampleCarrierRates() {
	role := m.Role()
	if role == nil {
		return
	}
	role.sampleCarrierRates(time.Now())
}

func (m *extenderManager) sampleTallyLocked(role *extenderRole) {
	tally := m.tallyRef()
	bytesTally := m.bytesTallyRef()
	if role != nil {
		snapshot := role.snapshot()
		tally.Observe(extenderRequestsServed(snapshot.ServedCounts))
		bytesTally.Observe(snapshot.CarrierBytes)
		bytesTally.ObserveServices(snapshot.ServiceBytes.byService())
	}
	if tally.path == "" || time.Since(m.tallyLastSave) < time.Minute {
		return
	}
	m.tallyLastSave = time.Now()
	if err := tally.Save(); err != nil {
		tlog("🌉⚠️ [extender] could not save the request tally to %s: %v\n", tally.path, err)
	}
	if bytesTally.path != "" {
		if err := bytesTally.Save(); err != nil {
			tlog("🌉⚠️ [extender] could not save the byte tally to %s: %v\n", bytesTally.path, err)
		}
	}
}

func (m *extenderManager) tallyWindows() extenderTallyWindows {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.tallyRef().Windows()
}

// SaveTally writes the tally now, for shutdown.
func (m *extenderManager) SaveTally() {
	m.mu.Lock()
	defer m.mu.Unlock()
	tally := m.tallyRef()
	if tally.path == "" {
		return
	}
	if err := tally.Save(); err != nil {
		tlog("🌉⚠️ [extender] could not save the request tally to %s: %v\n", tally.path, err)
	}
	bytesTally := m.bytesTallyRef()
	if bytesTally.path != "" {
		if err := bytesTally.Save(); err != nil {
			tlog("🌉⚠️ [extender] could not save the byte tally to %s: %v\n", bytesTally.path, err)
		}
	}
}
