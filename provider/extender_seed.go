package main

import (
	"context"
	"crypto/x509"
	"fmt"
	mathrand "math/rand/v2"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/urnetwork/connect"
)

// extender_seed.go runs connect's seed bootstrap (EXTENDER-UPDATE2.md §2.3)
// for a provider, on the trigger upstream's sdk uses: nothing in the extender
// directory is usable and the platform does not answer. The pass applies the
// bundle already accepted, then asks the configured mirrors. A bundle is used
// only when it verifies under the root keys and network host of the platform
// the provider serves.
//
// With no mirror configured, which is the default, no mirror is contacted. With
// connection_recovery on, the bundle already accepted is still applied, and a
// configured mirror is also asked when the known extenders stopped working.

const (
	// extenderSeedMirrorsControlKey holds the mirrors:
	// `urnet-tools set extender-seed-mirrors <url[@ip[:port]],...>`
	extenderSeedMirrorsControlKey = "extender_seed_mirrors"
	// the accepted bundle and its sequence floor, in the state directory
	extenderSeedFileName = "extender_seed.json"

	// the numbers of upstream's sdk
	extenderSeedPassTimeout         = 60 * time.Second
	extenderSeedControlProbeTimeout = 20 * time.Second
	// after a pass that made nothing usable, doubling to the max
	extenderSeedMinBackoff = 1 * time.Minute
	extenderSeedMaxBackoff = 1 * time.Hour
	// after the platform answered while nothing was usable
	extenderSeedControlRecheckTimeout = 15 * time.Minute
	// how often the directory is looked at
	extenderSeedRecheckTimeout = 30 * time.Second
	// requests in a row that failed over an extender before the usable ones
	// count as gone
	extenderSeedFailedRelayRequests = 3
)

// The platform operator's root key, the trust anchor for a provider that has
// not reached hello since it started (upstream sdk extender_root_keys.go). A
// hello answer replaces it. Any other network space gets none and accepts no
// seed before its first hello.
const urnetworkExtenderRootPublicKeyHex = "ee6519b0df7618cea222631c4fff0c5cafe9bd594d63424162db3bb7a1cb544a"

var bundledExtenderRootPublicKeyHexes = map[string]string{
	"bringyour.com": urnetworkExtenderRootPublicKeyHex,
	"ur.network":    urnetworkExtenderRootPublicKeyHex,
}

func bundledExtenderRootKeys(networkHosts []string) *connect.ExtenderRootKeySet {
	for _, networkHost := range networkHosts {
		if keyHex, ok := bundledExtenderRootPublicKeyHexes[connect.NormalizeExtenderNetworkHost(networkHost)]; ok {
			if keySet, err := connect.NewExtenderRootKeySetFromHex(keyHex); err == nil {
				return keySet
			}
		}
	}
	return connect.NewExtenderRootKeySet()
}

// parseExtenderSeedMirrors reads a comma separated list of mirrors, each an
// https url with an optional `@ip` or `@ip:port` it is dialed at instead of
// resolving its host. Empty and `off` are no mirrors.
func parseExtenderSeedMirrors(value string) ([]*connect.ExtenderSeedMirror, error) {
	value = strings.TrimSpace(value)
	if value == "" || strings.EqualFold(value, "off") {
		return nil, nil
	}
	mirrors := []*connect.ExtenderSeedMirror{}
	for _, entry := range strings.Split(value, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		mirror := &connect.ExtenderSeedMirror{Url: entry}
		// the last `@` whose right side is an address: a url may hold one in
		// its path
		if i := strings.LastIndex(entry, "@"); 0 <= i && !strings.Contains(entry[i+1:], "/") {
			mirror.Url, mirror.Address = entry[:i], entry[i+1:]
			if !validExtenderSeedMirrorAddress(mirror.Address) {
				return nil, fmt.Errorf("mirror %d: the address after @ must be an ip or ip:port", len(mirrors)+1)
			}
		}
		mirrorUrl, err := url.Parse(mirror.Url)
		if err != nil || mirrorUrl.Scheme != "https" || mirrorUrl.Hostname() == "" || mirrorUrl.User != nil {
			return nil, fmt.Errorf("mirror %d is not an https url", len(mirrors)+1)
		}
		mirrors = append(mirrors, mirror)
	}
	if connect.ExtenderSeedMaxMirrorCount < len(mirrors) {
		return nil, fmt.Errorf("at most %d mirrors", connect.ExtenderSeedMaxMirrorCount)
	}
	return mirrors, nil
}

func validExtenderSeedMirrorAddress(address string) bool {
	if addrPort, err := netip.ParseAddrPort(address); err == nil {
		return addrPort.Port() != 0
	}
	_, err := netip.ParseAddr(strings.TrimSuffix(strings.TrimPrefix(address, "["), "]"))
	return err == nil
}

// extenderSeedRecovery is the trigger and the pass. step is called from one
// goroutine.
type extenderSeedRecovery struct {
	apiUrl      string
	networkHost string

	directory   func() *connect.ExtenderDirectory
	mirrorValue func() string
	// true while the network client's first attempt is still out
	initialAttemptPending func() bool
	// true while connection_recovery is on
	recoveryOn func() bool
	// requests tried over an extender, and those that worked
	relayCounts func() (attempts uint64, successes uint64)
	// wakes the network client once a seed made an extender usable
	wake func()

	// spreads the retries of a fleet, so they are not on one fixed schedule
	jitter             func(time.Duration) time.Duration
	controlProbe       func(ctx context.Context, directory *connect.ExtenderDirectory) error
	bundledRootKeys    func(networkHosts []string) *connect.ExtenderRootKeySet
	configureBootstrap func(*connect.ExtenderSeedBootstrapSettings)
	rootCAs            *x509.CertPool
	now                func() time.Time

	acceptor *connect.ExtenderSeedAcceptor

	lastMirrorValue string
	nextTime        time.Time
	backoff         time.Duration

	// the relay counts at the last success
	relayAttempts  uint64
	relaySuccesses uint64
}

// +-25 % of the backoff.
func extenderSeedJitter(backoff time.Duration) time.Duration {
	return time.Duration(float64(backoff) * (0.75 + 0.5*mathrand.Float64()))
}

func newExtenderSeedRecovery(apiUrl string) *extenderSeedRecovery {
	recovery := &extenderSeedRecovery{
		apiUrl:                apiUrl,
		mirrorValue:           func() string { value, _ := globalControlState.get(extenderSeedMirrorsControlKey); return value },
		initialAttemptPending: func() bool { return false },
		recoveryOn:            globalConnectionRecovery.Enabled,
		relayCounts:           globalConnectionRecovery.Counts,
		wake:                  func() {},
		bundledRootKeys:       bundledExtenderRootKeys,
		now:                   time.Now,
		jitter:                extenderSeedJitter,
	}
	if apiHost, err := connect.ExtenderApiHostName(apiUrl); err == nil && net.ParseIP(apiHost) == nil {
		recovery.networkHost = connect.ExtenderNetworkHostName(apiHost)
	}
	recovery.controlProbe = recovery.probeHello
	if tlsConfig := connect.DefaultConnectSettings().TlsConfig; tlsConfig != nil {
		recovery.rootCAs = tlsConfig.RootCAs
	}
	return recovery
}

// run looks at the directory until ctx ends. The first look waits, so the
// ordinary start has its turn first.
func (s *extenderSeedRecovery) run(ctx context.Context) {
	wait := extenderSeedRecheckTimeout
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = s.step(ctx)
	}
}

// step does what is due and returns how long until the next look.
func (s *extenderSeedRecovery) step(ctx context.Context) time.Duration {
	value := s.mirrorValue()
	if value != s.lastMirrorValue {
		s.lastMirrorValue = value
		s.nextTime, s.backoff = time.Time{}, 0
	}
	mirrors, err := parseExtenderSeedMirrors(value)
	if err != nil {
		mirrors = nil
	}
	if len(mirrors) == 0 && !s.recoveryOn() || s.networkHost == "" {
		return extenderSeedRecheckTimeout
	}
	directory := s.directory()
	if directory == nil {
		return extenderSeedRecheckTimeout
	}
	usable := 0 < directory.UsableCount(0)
	if usable && !(0 < len(mirrors) && s.relaysFailing()) {
		s.nextTime, s.backoff = time.Time{}, 0
		return extenderSeedRecheckTimeout
	}
	if wait := s.nextTime.Sub(s.now()); !s.nextTime.IsZero() && 0 < wait {
		return min(wait, extenderSeedRecheckTimeout)
	}
	if s.initialAttemptPending() {
		return extenderSeedRecheckTimeout
	}
	probeCtx, probeCancel := context.WithTimeout(ctx, extenderSeedControlProbeTimeout)
	err = s.controlProbe(probeCtx, directory)
	probeCancel()
	if err == nil {
		s.nextTime = s.now().Add(extenderSeedControlRecheckTimeout)
		return extenderSeedRecheckTimeout
	}
	if ctx.Err() != nil {
		return extenderSeedRecheckTimeout
	}
	// the known extenders fail, so only a request that works over one of them
	// ends the backoff
	if s.pass(ctx, directory, mirrors, usable) && !usable {
		s.nextTime, s.backoff = time.Time{}, 0
		s.wake()
	} else {
		if s.backoff <= 0 {
			s.backoff = extenderSeedMinBackoff
		}
		s.nextTime = s.now().Add(s.jitter(s.backoff))
		s.backoff = min(2*s.backoff, extenderSeedMaxBackoff)
	}
	return extenderSeedRecheckTimeout
}

// relaysFailing reports whether the last requests over an extender all failed
// while the operator permits them.
func (s *extenderSeedRecovery) relaysFailing() bool {
	attempts, successes := s.relayCounts()
	if successes != s.relaySuccesses || !s.recoveryOn() {
		s.relayAttempts, s.relaySuccesses = attempts, successes
		return false
	}
	return extenderSeedFailedRelayRequests <= attempts-s.relayAttempts
}

// pass applies the accepted bundle, then asks the mirrors, and reports whether
// an extender became usable. stale is a pass made while the directory still
// calls some usable.
func (s *extenderSeedRecovery) pass(ctx context.Context, directory *connect.ExtenderDirectory, mirrors []*connect.ExtenderSeedMirror, stale bool) bool {
	ctx, cancel := context.WithTimeout(ctx, extenderSeedPassTimeout)
	defer cancel()
	if directory.RootKeys().Len() == 0 {
		directory.SetRootKeys(s.bundledRootKeys([]string{s.networkHost}))
	}
	if directory.RootKeys().Len() == 0 {
		tlog("🌉⚠️ [extender] seed: no root key for this platform yet, so no seed can be checked\n")
		return false
	}
	if s.acceptor == nil {
		var store connect.ExtenderSeedStore
		if path, err := providerStatePath(extenderSeedFileName); err != nil {
			tlog("🌉⚠️ [extender] the accepted seed will not survive a restart: no state directory: %v\n", err)
		} else {
			store = connect.NewExtenderSeedFileStore(path)
		}
		s.acceptor = connect.NewExtenderSeedAcceptor(store, nil)
	}
	if _, err := connect.ApplyStoredExtenderSeed(directory, s.acceptor); err != nil {
		tlog("🌉 [extender]seed stored bundle: %s\n", connect.ExtenderSeedErrorCode(err))
	}
	if !stale && 0 < directory.UsableCount(0) {
		importantLogf("🌉✅ [extender] seed: the accepted bundle made extenders usable again\n")
		return true
	}

	if len(mirrors) == 0 {
		return false
	}

	settings := connect.DefaultExtenderSeedBootstrapSettings()
	settings.Mirrors = mirrors
	settings.Timeout = extenderSeedPassTimeout
	// dialed directly, the way the platform is. With a connection region a
	// mirror's name is never asked in plain DNS either.
	settings.DialContext = connect.EncryptedDialContext(connect.DefaultConnectSettings().DialContext)
	settings.RootCAs = s.rootCAs
	if s.configureBootstrap != nil {
		s.configureBootstrap(settings)
	}
	result, err := connect.ExtenderSeedBootstrap(ctx, directory, s.acceptor, settings)
	if result == nil {
		result = &connect.ExtenderSeedBootstrapResult{}
	}
	// the outcome codes are a fixed set and name no mirror
	outcomes := map[string]int{}
	for _, mirrorResult := range result.Mirrors {
		outcomes[mirrorResult.Outcome] += 1
	}
	tlog("🌉 [extender]seed mirrors: %v attempts=%d dials=%d bytes=%d err=%s\n",
		outcomes, result.AttemptCount, result.DialCount, result.ByteCount, connect.ExtenderSeedErrorCode(err))
	if !stale && 0 < directory.UsableCount(0) {
		importantLogf("🌉✅ [extender] seed: a mirror's bundle made extenders usable again\n")
		return true
	}
	return false
}

// probeHello asks the platform directly, and installs the root keys it answers
// with.
func (s *extenderSeedRecovery) probeHello(ctx context.Context, directory *connect.ExtenderDirectory) error {
	strategy := newExtenderActivationStrategy(ctx, s.apiUrl)
	defer strategy.Close()
	request, err := connect.HelloRequestFromUrl(ctx, s.apiUrl, "")
	if err != nil {
		return err
	}
	body, err := connect.HttpGetWithStrategyRaw(ctx, strategy, request.URL.String(), "")
	if err != nil {
		return err
	}
	// an answer with no root keys is still an answer
	if keySet, err := parseRootKeys(body); err == nil {
		directory.SetRootKeys(keySet)
	}
	return nil
}

// startSeedRecovery runs the recovery for the life of ctx. The returned channel
// closes when it has stopped, which is before the directory closes.
func (m *extenderManager) startSeedRecovery(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	m.mu.Lock()
	recovery := newExtenderSeedRecovery(m.apiUrl)
	m.mu.Unlock()
	recovery.directory = func() *connect.ExtenderDirectory {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.ensureDirectoryLocked()
	}
	recovery.initialAttemptPending = func() bool {
		client := m.probes.NetworkClient()
		return client != nil && !client.Status().InitialAttemptDone
	}
	recovery.wake = func() {
		if client := m.probes.NetworkClient(); client != nil {
			client.Wake()
		}
	}
	go connect.HandleError(func() {
		defer close(done)
		recovery.run(ctx)
	})
	return done
}
