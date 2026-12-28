package connect

import (
	"context"
	"fmt"
	"net/netip"
	"time"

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

const (
	// The direct dialers must fail early enough inside the request budget for
	// an extender dialer to be tried. A black-holed connect otherwise takes the
	// whole request.
	extenderFallbackConnectTimeout = 10 * time.Second
	extenderFallbackRequestTimeout = 40 * time.Second
)

// SetExtenderDirectoryFallback makes strategies of these settings reach the
// platform through an extender of `directory` when a direct connection fails.
// It does nothing for a nil directory or for settings with a proxy: a proxied
// strategy keeps its path.
func (self *ClientStrategySettings) SetExtenderDirectoryFallback(directory *ExtenderDirectory) {
	if directory == nil || self.ConnectSettings.ProxySettings != nil {
		return
	}
	self.ExtenderDirectory = directory
	self.ExtenderDirectoryFallback = true
	self.ConnectSettings.ConnectTimeout = extenderFallbackConnectTimeout
	self.ConnectSettings.TlsTimeout = extenderFallbackConnectTimeout
	self.ConnectSettings.RequestTimeout = extenderFallbackRequestTimeout
}

// Whether the extender dialers of this strategy come from the directory. A
// manual extender (SetCustomExtenders) replaces discovery.
func (self *ClientStrategy) usesExtenderDirectory() bool {
	if !self.settings.ExtenderDirectoryFallback || self.settings.ExtenderDirectory == nil ||
		self.settings.ConnectSettings.ProxySettings != nil {
		return false
	}
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return len(self.extenderIpSecrets) == 0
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
	directory := self.settings.ExtenderDirectory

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
	if self.closed.Load() || len(self.extenderIpSecrets) != 0 {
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
			dialTlsContext:     newExtenderDialTlsContext(&self.settings.ConnectSettings, extenderConfig, clientWebSocketNextProtos),
			httpDialTlsContext: newExtenderDialTlsContext(&self.settings.ConnectSettings, extenderConfig, clientHttpNextProtos),
			extenderConfig:     extenderConfig,
			fromDirectory:      true,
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
	directory := self.settings.ExtenderDirectory
	if directory == nil {
		return
	}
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
	dropped := []*clientDialer{}
	for _, dialer := range dialers {
		if self.settings.ExtenderDropTimeout <= now.Sub(dialer.createTime) ||
			!directory.AddressUsable(dialer.extenderConfig.Ip) {
			dropped = append(dropped, dialer)
		}
	}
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
