package connect

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"weak"

	"golang.org/x/net/nettest"
)

// net_http_directory_extenders.go -- extender dialers drawn from the extender
// directory, so that a request can still reach the platform when a direct
// connection fails. It is the small part of upstream connect's extender
// strategy (net_http.go, expandExtenderDialers) that this tree needs.
//
// The dialers are added only after the direct dialers of a round fail. TLS
// still ends at the platform: an extender relays the inner stream and cannot
// read or change it.

// The request budget while the fallback is on. Half of it is the direct share.
const extenderFallbackRequestTimeout = 40 * time.Second

var errExtenderFallbackOff = errors.New("the extender fallback is off")

// ExtenderFallback is the operator's permission to reach the platform's api
// through an extender of a directory. It starts off. While it is off a strategy
// that holds it behaves as one without it: the directory is not even opened.
// Turning it off ends the requests in flight through an extender and closes
// their connections.
type ExtenderFallback struct {
	directory func() *ExtenderDirectory

	lock       sync.Mutex
	session    context.Context
	end        context.CancelFunc
	strategies map[weak.Pointer[ClientStrategy]]bool

	attempts, successes, failures uint64
}

// NewExtenderFallback takes the directory as a function, which is called only
// while the fallback is on. It may return nil.
func NewExtenderFallback(directory func() *ExtenderDirectory) *ExtenderFallback {
	return &ExtenderFallback{directory: directory, strategies: map[weak.Pointer[ClientStrategy]]bool{}}
}

// SetEnabled turns the fallback on or off and returns the previous value.
func (self *ExtenderFallback) SetEnabled(enabled bool) bool {
	strategies := []*ClientStrategy{}
	previous := func() bool {
		self.lock.Lock()
		defer self.lock.Unlock()
		previous := self.session != nil
		if enabled == previous {
			return previous
		}
		self.attempts, self.successes, self.failures = 0, 0, 0
		if enabled {
			self.session, self.end = context.WithCancel(context.Background())
			return previous
		}
		self.end()
		self.session, self.end = nil, nil
		for ref := range self.strategies {
			if strategy := ref.Value(); strategy != nil {
				strategies = append(strategies, strategy)
			}
		}
		return previous
	}()
	for _, strategy := range strategies {
		strategy.dropDirectoryExtenderDialers(func(*clientDialer) bool { return true })
	}
	return previous
}

func (self *ExtenderFallback) Enabled() bool {
	return self.currentSession() != nil
}

// Counts are the requests tried through an extender and those that worked.
func (self *ExtenderFallback) Counts() (attempts uint64, successes uint64) {
	self.lock.Lock()
	defer self.lock.Unlock()
	return self.attempts, self.successes
}

func (self *ExtenderFallback) ConsecutiveFailures() uint64 {
	self.lock.Lock()
	defer self.lock.Unlock()
	return self.failures
}

// Only the owner of a logical HTTP call records its outcome. Probes and
// losing carriers may still be running when the call returns.
type relayRequest struct {
	fallback *ExtenderFallback
	session  context.Context
	tried    atomic.Bool
}

func (self *ClientStrategy) relayRequest() *relayRequest {
	f := self.settings.ExtenderFallback
	return &relayRequest{fallback: f, session: f.currentSession()}
}
func (r *relayRequest) attempted(d *clientDialer) {
	if d.fromDirectory && d.relaySession == r.session {
		r.tried.Store(true)
	}
}
func (r *relayRequest) finish(result *evalResult) {
	if !r.tried.Load() || r.session == nil {
		return
	}
	f := r.fallback
	f.lock.Lock()
	defer f.lock.Unlock()
	if f.session != r.session {
		return
	}
	f.attempts++
	if result != nil && result.err == nil {
		f.successes++
		f.failures = 0
	} else {
		f.failures++
	}
}

func (self *ExtenderFallback) currentSession() context.Context {
	if self == nil {
		return nil
	}
	self.lock.Lock()
	defer self.lock.Unlock()
	return self.session
}

func (self *ExtenderFallback) currentDirectory() *ExtenderDirectory {
	if self.currentSession() == nil || self.directory == nil {
		return nil
	}
	return self.directory()
}

// addStrategy registers a strategy with a weak reference, so that the fallback
// does not keep it alive.
func (self *ExtenderFallback) addStrategy(strategy *ClientStrategy) {
	if self == nil {
		return
	}
	self.lock.Lock()
	defer self.lock.Unlock()
	for ref := range self.strategies {
		if known := ref.Value(); known == nil || known.Closed() {
			delete(self.strategies, ref)
		}
	}
	self.strategies[weak.Make(strategy)] = true
}

// SetExtenderFallback makes strategies of these settings reach the platform
// through an extender when a direct connection fails and `fallback` is on. It
// does nothing for settings with a proxy: a proxied strategy keeps its path.
func (self *ClientStrategySettings) SetExtenderFallback(fallback *ExtenderFallback) {
	if fallback == nil || self.ConnectSettings.ProxySettings != nil {
		return
	}
	self.ExtenderFallback = fallback
	self.ExtenderFallbackRequestTimeout = extenderFallbackRequestTimeout
}

// The directory extender dialers of this strategy come from, nil while it uses
// none. A manual extender (SetCustomExtenders) replaces discovery.
func (self *ClientStrategy) fallbackDirectory() *ExtenderDirectory {
	if self.settings.ExtenderFallback == nil || self.settings.ConnectSettings.ProxySettings != nil {
		return nil
	}
	if !self.settings.ExtenderFallback.Enabled() {
		return nil
	}
	manual := func() bool {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		return 0 < len(self.extenderIpSecrets)
	}()
	if manual {
		return nil
	}
	return self.settings.ExtenderFallback.currentDirectory()
}

func (self *ClientStrategy) usesExtenderDirectory() bool {
	return self.fallbackDirectory() != nil
}

// requestTimeout is the budget of one request. It is longer while the fallback
// is on, so that a direct path that takes the whole ordinary budget still
// leaves time for the extenders.
func (self *ClientStrategy) requestTimeout() time.Duration {
	if self.usesExtenderDirectory() {
		return max(self.settings.RequestTimeout, self.settings.ExtenderFallbackRequestTimeout)
	}
	return self.settings.RequestTimeout
}

// relayContext bounds one request over a directory extender to the permission
// its dialer was made under. The returned function ends the attempt. For any
// other dialer it changes nothing.
func (self *ClientStrategy) relayContext(ctx context.Context, dialer *clientDialer) (context.Context, func(error)) {
	if !dialer.fromDirectory {
		return ctx, func(error) {}
	}
	relayCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(dialer.relaySession, cancel)
	if dialer.relaySession.Err() != nil {
		cancel()
	}
	return relayCtx, func(err error) {
		stop()
		cancel()
		if dialer.relaySession.Err() != nil {
			// this attempt may have rebuilt the pool after the drop
			dialer.Close()
		}
	}
}

// relayDial is dial while session lasts. The http transport runs a dial apart
// from the request that asked for it, so the request's context does not end it.
func relayDial(session context.Context, dial DialTlsContextFunction) DialTlsContextFunction {
	return func(ctx context.Context, network string, address string) (net.Conn, error) {
		if session.Err() != nil {
			return nil, errExtenderFallbackOff
		}
		dialCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		defer context.AfterFunc(session, cancel)()
		conn, err := dial(dialCtx, network, address)
		if err == nil && session.Err() != nil {
			conn.Close()
			return nil, errExtenderFallbackOff
		}
		return conn, err
	}
}

// relayReady adds the directory's extenders and reports whether the strategy
// has any. Without one, the direct dialers keep the whole request.
func (self *ClientStrategy) relayReady() bool {
	if !self.usesExtenderDirectory() {
		return false
	}
	self.expandDirectoryExtenderDialers()
	self.mutex.Lock()
	defer self.mutex.Unlock()
	for dialer := range self.dialers {
		if dialer.fromDirectory {
			return true
		}
	}
	return false
}

// The dialer priority of a carrier: tcp before quic before dns.
func directoryExtenderPriority(connectMode ExtenderConnectMode) int {
	switch connectMode {
	case ExtenderConnectModeQuic:
		return 110
	case ExtenderConnectModeDns:
		return 120
	default:
		return 100
	}
}

// directPhase ends half way to the deadline of ctx. After it, a strategy with
// the fallback stops waiting on direct dialers, so that the rest of the request
// is left for the extenders. It never ends for other strategies. It only marks
// the time: dials keep ctx.
func (self *ClientStrategy) directPhase(ctx context.Context) (context.Context, context.CancelFunc) {
	if deadline, ok := ctx.Deadline(); ok && self.usesExtenderDirectory() {
		return context.WithTimeout(ctx, time.Until(deadline)/2)
	}
	return context.WithCancel(context.Background())
}

// expandDirectoryExtenderDialers adds one dialer per carrier of new directory
// addresses. The directory is read with no lock held.
func (self *ClientStrategy) expandDirectoryExtenderDialers() (expandedDialers []*clientDialer, expandedExtenderIps []netip.Addr) {
	directory := self.fallbackDirectory()
	session := self.settings.ExtenderFallback.currentSession()
	if directory == nil || session == nil {
		return
	}

	profileCount := 0
	func() {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		for dialer := range self.dialers {
			if dialer.extenderConfig != nil {
				profileCount += 1
			}
		}
	}()
	count := min(self.settings.ExpandExtenderProfileCount, self.settings.MaxExtenderCount-profileCount)
	if count <= 0 {
		return
	}

	draw := directory.Candidates
	if self.settings.DisableManualExtenders {
		draw = directory.VerifiedCandidates
	}
	// An address is drawn again while it has a dialer, so that a carrier cut
	// by the count is added later. The duplicates are dropped below.
	drawCount := count + profileCount
	families := [][]*ExtenderCandidate{}
	if !self.settings.ConnectSettings.DisableIpv4 {
		families = append(families, draw(4, drawCount))
	}
	if !self.settings.ConnectSettings.DisableIpv6 && nettest.SupportsIPv6() {
		families = append(families, draw(6, drawCount))
	}

	spoofDomains, _ := directorySpoofDomains(directory)
	borrowCountryCode := directoryBorrowCountryCode(directory)
	extenderConfigs := []*ExtenderConfig{}
	// interleave the families, so one does not take the whole budget
	for i := 0; ; i += 1 {
		taken := false
		for _, candidates := range families {
			if len(candidates) <= i {
				continue
			}
			taken = true
			candidate := candidates[i]
			if !candidate.LimitedUntil.IsZero() {
				continue
			}
			for _, carrier := range orderedExtenderCarriers(candidate.Carriers) {
				connectMode, ok := ExtenderConnectModeForCarrier(carrier)
				if !ok || connectMode == ExtenderConnectModeWebRtc {
					continue
				}
				if extenderConfig := extenderFeedConfig(candidate, connectMode, spoofDomains, borrowCountryCode); extenderConfig != nil {
					extenderConfigs = append(extenderConfigs, extenderConfig)
				}
			}
		}
		if !taken {
			break
		}
	}
	extenderConfigs = dialableExtenderConfigs(&self.settings.ConnectSettings, extenderConfigs)

	self.mutex.Lock()
	defer self.mutex.Unlock()
	if self.closed.Load() || len(self.extenderIpSecrets) != 0 || session.Err() != nil {
		return
	}
	// another expansion may have added dialers while this one read the directory
	type ipMode struct {
		ip   netip.Addr
		mode ExtenderConnectMode
	}
	present := map[ipMode]bool{}
	profileCount = 0
	for dialer := range self.dialers {
		if config := dialer.extenderConfig; config != nil {
			present[ipMode{config.Ip, config.Profile.ConnectMode}] = true
			profileCount += 1
		}
	}
	count = min(count, self.settings.MaxExtenderCount-profileCount)
	now := time.Now()
	for _, extenderConfig := range extenderConfigs {
		if count <= len(expandedDialers) {
			break
		}
		key := ipMode{extenderConfig.Ip, extenderConfig.Profile.ConnectMode}
		if present[key] {
			continue
		}
		present[key] = true
		dialer := &clientDialer{
			log:                loggerOrDefault(self.settings.Log),
			description:        fmt.Sprintf("extender %s", extenderConfig.Profile.ConnectMode),
			minimumWeight:      self.settings.ExtenderMinimumWeight,
			priority:           directoryExtenderPriority(extenderConfig.Profile.ConnectMode),
			dialTlsContext:     relayDial(session, newExtenderDialTlsContext(&self.settings.ConnectSettings, extenderConfig, clientWebSocketNextProtos)),
			httpDialTlsContext: relayDial(session, newExtenderDialTlsContext(&self.settings.ConnectSettings, extenderConfig, clientHttpNextProtos)),
			extenderConfig:     extenderConfig,
			fromDirectory:      true,
			relaySession:       session,
			createTime:         now,
			settings:           self.settings,
		}
		self.dialers[dialer] = true
		expandedDialers = append(expandedDialers, dialer)
		expandedExtenderIps = append(expandedExtenderIps, extenderConfig.Ip)
	}
	return
}

// collapseDirectoryExtenderDialers drops directory dialers that the directory
// no longer allows, and every one older than ExtenderDropTimeout, working or
// not. The drop of a working one is what makes a direct connection get tried
// again after it recovers.
func (self *ClientStrategy) collapseDirectoryExtenderDialers(now time.Time) {
	if self.settings.ExtenderFallback == nil {
		return
	}
	directory := self.fallbackDirectory()
	self.dropDirectoryExtenderDialers(func(dialer *clientDialer) bool {
		return directory == nil || self.settings.ExtenderDropTimeout <= now.Sub(dialer.createTime) ||
			!directory.AddressUsable(dialer.extenderConfig.Ip)
	})
}

// dropDirectoryExtenderDialers closes the directory dialers that drop picks. It
// is asked with no lock held.
func (self *ClientStrategy) dropDirectoryExtenderDialers(drop func(*clientDialer) bool) {
	dialers := []*clientDialer{}
	func() {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		for dialer := range self.dialers {
			if dialer.fromDirectory {
				dialers = append(dialers, dialer)
			}
		}
	}()
	dropped := slices.DeleteFunc(dialers, func(dialer *clientDialer) bool { return !drop(dialer) })
	if len(dropped) == 0 {
		return
	}
	func() {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		for _, dialer := range dropped {
			delete(self.dialers, dialer)
		}
	}()
	for _, dialer := range dropped {
		dialer.Close()
	}
}
