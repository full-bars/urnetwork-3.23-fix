package connect

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// DnsServers are the DNS servers the owner of this process named. A DoH url is
// asked before the default DoH servers. An ip address is a plain DNS server
// that replaces the built-in plain DNS servers, which answer when DoH cannot.
type DnsServers struct {
	DohUrls   []string
	PlainIpv4 []string
	PlainIpv6 []string
}

func (self DnsServers) Empty() bool {
	return len(self.DohUrls) == 0 && len(self.PlainIpv4) == 0 && len(self.PlainIpv6) == 0
}

// ParseDnsServers reads a comma separated list of https DoH urls and ip
// addresses. "" and "off" name no server. A server named twice counts once.
func ParseDnsServers(value string) (DnsServers, error) {
	servers := DnsServers{}
	add := func(list []string, server string) []string {
		if slices.Contains(list, server) {
			return list
		}
		return append(list, server)
	}
	if strings.EqualFold(strings.TrimSpace(value), "off") {
		return servers, nil
	}
	for _, entry := range strings.Split(value, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if addr, err := netip.ParseAddr(entry); err == nil && addr.Zone() == "" {
			if addr.Unmap().Is4() {
				servers.PlainIpv4 = add(servers.PlainIpv4, addr.Unmap().String())
			} else {
				servers.PlainIpv6 = add(servers.PlainIpv6, addr.String())
			}
			continue
		}
		u, err := url.Parse(entry)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || strings.ContainsAny(entry, "?#") || !validDohPort(u.Port()) {
			// the entry is not echoed: a url may carry a password
			return DnsServers{}, fmt.Errorf("each DNS server must be an ip address without a port, or an https DoH url without a user, a query or a fragment, and with a port from 1 to 65535 if any")
		}
		servers.DohUrls = add(servers.DohUrls, entry)
	}
	return servers, nil
}

// validDohPort reports whether a url with this port can be dialed. A url without
// one uses the default port.
func validDohPort(port string) bool {
	if port == "" {
		return true
	}
	number, err := strconv.Atoi(port)
	return err == nil && 0 < number && number <= 65535
}

var (
	userDnsServers atomic.Pointer[DnsServers]
	// moves with each change, so a running cache rebuilds its server lists
	userDnsServersGeneration atomic.Uint64
	dohBackupDisabled        atomic.Bool
)

// SetUserDnsServers replaces the named servers of the process. Running caches
// follow on their next lookup. The zero value names none.
func SetUserDnsServers(servers DnsServers) {
	userDnsServers.Store(&servers)
	userDnsServersGeneration.Add(1)
}

// SetDohBackupEnabled turns the backup DoH servers on or off and returns the
// previous value. They are on unless turned off.
func SetDohBackupEnabled(enabled bool) bool {
	return !dohBackupDisabled.Swap(!enabled)
}

// effectiveDohSettings is settings with the named servers applied. It returns
// settings itself when none apply, and never writes to the caller's values.
func effectiveDohSettings(settings *DohSettings) *DohSettings {
	if settings.fixedServers || settings.DnsResolverSettings == nil {
		return settings
	}
	if settings.FollowIngressCountry {
		settings = ingressDohSettings(settings, IngressCountryCode())
	}
	settings = userDohSettings(settings)
	if settings.IngressCountryCode != "" {
		// last, so nothing above can put a plain server back
		settings = encryptedOnlyDohSettings(settings)
	}
	return settings
}

func userDohSettings(settings *DohSettings) *DohSettings {
	servers := userDnsServers.Load()
	if servers == nil || servers.Empty() {
		return settings
	}
	copied := *settings
	resolver := *settings.DnsResolverSettings
	if 0 < len(servers.DohUrls) && resolver.EnableRemoteDoh {
		// a url the settings already list keeps its format
		known := dohServerUrls(remoteDohServers(settings, 0))
		added := []DohServer{}
		for _, dohUrl := range servers.DohUrls {
			if !slices.Contains(known, dohUrl) {
				added = append(added, DohServer{Url: dohUrl, Format: DohFormatWire})
				known = append(known, dohUrl)
			}
		}
		resolver.RemoteDohServersIpv4 = slices.Concat(added, resolver.RemoteDohServersIpv4)
		resolver.RemoteDohServersIpv6 = slices.Concat(added, resolver.RemoteDohServersIpv6)
		copied.NamedRemoteDohUrls = slices.Concat(servers.DohUrls, settings.NamedRemoteDohUrls)
		// a preset the owner also named is the owner's choice
		copied.presetDohUrls = slices.DeleteFunc(slices.Clone(settings.presetDohUrls), func(u string) bool {
			return slices.Contains(servers.DohUrls, u)
		})
	}
	if 0 < len(servers.PlainIpv4) || 0 < len(servers.PlainIpv6) {
		resolver.LocalDnsIpv4, resolver.LocalDnsIpv6 = servers.PlainIpv4, servers.PlainIpv6
		resolver.RemoteDnsIpv4, resolver.RemoteDnsIpv6 = servers.PlainIpv4, servers.PlainIpv6
		copied.namedPlainDns = true
	}
	copied.DnsResolverSettings = &resolver
	return &copied
}

// dohView is a cache's settings and server lists under one set of named
// servers.
type dohView struct {
	generation uint64
	settings   *DohSettings
	lists      *dohServerLists
}

func (self *DohCache) view() (*DohSettings, *dohServerLists) {
	// both counters only grow, so their sum changes when either does
	generation := userDnsServersGeneration.Load() + ingressCountryGeneration.Load()
	if view := self.currentView.Load(); view != nil && view.generation == generation {
		return view.settings, view.lists
	}
	settings := effectiveDohSettings(self.settings)
	lists := self.servers
	if settings != self.settings {
		lists = newDohServerLists(settings)
	}
	self.currentView.Store(&dohView{generation: generation, settings: settings, lists: lists})
	return settings, lists
}

// CarriedDohSettings are the DoH settings for a name the provider does not need
// itself, such as a question of the extender's DNS forwarder. The only backups
// are DNS4EU and AdGuard: AliDNS, DNSPod and Yandex must never see a name from
// traffic the provider carries for others. The owner's named servers do not get
// these names either.
func CarriedDohSettings() *DohSettings {
	settings := DefaultDohSettings()
	settings.fixedServers = true
	settings.carriedNames = true
	settings.DnsResolverSettings.BackupDohServersIpv4 = carriedBackupDohServersIpv4()
	settings.DnsResolverSettings.BackupDohServersIpv6 = carriedBackupDohServersIpv6()
	return settings
}

// These lists are written out, so a backup added to the defaults does not get
// carried names.
func carriedBackupDohServersIpv4() []DohServer {
	return []DohServer{
		{Url: "https://86.54.11.100/dns-query", Format: DohFormatWire},  // DNS4EU, unfiltered
		{Url: "https://94.140.14.140/dns-query", Format: DohFormatWire}, // AdGuard, unfiltered
	}
}

func carriedBackupDohServersIpv6() []DohServer {
	return []DohServer{
		{Url: "https://[2a13:1001::86:54:11:100]/dns-query", Format: DohFormatWire}, // DNS4EU, unfiltered
		{Url: "https://[2a10:50c0::1:ff]/dns-query", Format: DohFormatWire},         // AdGuard, unfiltered
	}
}

// backupDohServersFor are the backups that go with primaries. The shipped
// public backups go only with the shipped default servers: a caller that
// replaced those keeps its names with its own servers. Backups that a caller
// set itself are used as set.
func backupDohServersFor(settings *DohSettings, primaries []DohServer, ipVersion int) []DohServer {
	defaults := DefaultDnsResolverSettings()
	backups4 := settings.DnsResolverSettings.BackupDohServersIpv4
	backups6 := settings.DnsResolverSettings.BackupDohServersIpv6
	primaryUrls := dohServerUrls(primaries)
	if ipVersion != 6 && (slices.Equal(backups4, defaults.BackupDohServersIpv4) || slices.Equal(backups4, carriedBackupDohServersIpv4())) {
		for _, server := range defaults.RemoteDohServersIpv4 {
			if !slices.Contains(primaryUrls, server.Url) {
				backups4 = nil
				break
			}
		}
	}
	if ipVersion != 4 && (slices.Equal(backups6, defaults.BackupDohServersIpv6) || slices.Equal(backups6, carriedBackupDohServersIpv6())) {
		for _, server := range defaults.RemoteDohServersIpv6 {
			if !slices.Contains(primaryUrls, server.Url) {
				backups6 = nil
				break
			}
		}
	}
	return dohServersFor(backups4, backups6, ipVersion)
}

// How long an answer that only a fallback gave is held at most: that of a backup
// DoH server or of the bootstrap plain dns (BootstrapPlainDnsExpiration).
func (self *DohSettings) fallbackExpiration() time.Duration {
	if 0 < self.BootstrapPlainDnsExpiration {
		return min(self.LocalExpiration, self.BootstrapPlainDnsExpiration)
	}
	return self.LocalExpiration
}

// backupDohServers are the servers to ask after the primaries, none when the
// backups are off.
func backupDohServers(lists *dohServerLists) []DohServer {
	if dohBackupDisabled.Load() {
		return nil
	}
	return lists.backupDoh
}

// How long the primaries stay marked down after they last gave no response.
const dohPrimaryDownExpiration = 5 * time.Minute

// dohPrimaryState remembers that a cache's primaries last gave no response.
type dohPrimaryState struct {
	downUntil atomic.Int64
	// the default asked first while down, in turn (askWhileDown)
	probeNext atomic.Uint64

	stateLock sync.Mutex
	// when a primary last responded to any lookup, or the network changed.
	// What a lookup that began before it did not get says nothing.
	respondedAt time.Time
	// when the lookup that observed this state last began; afterDual keeps a
	// family response since then from taking a stale dual mark.
	lookupStart time.Time
}

func (self *dohPrimaryState) down() bool {
	return self != nil && time.Now().UnixNano() < self.downUntil.Load()
}

// knownHealthy reports whether this state has seen a default server respond
// and is not currently marked down.
func (self *dohPrimaryState) knownHealthy() bool {
	if self == nil || self.down() {
		return false
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return !self.respondedAt.IsZero()
}

// reset forgets what the last network showed, also of the lookups that still
// run.
func (self *dohPrimaryState) reset() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.respondedAt = time.Now()
	self.downUntil.Store(0)
}

// responded records that a default server responded now: the defaults are not
// all silent, and a lookup that began before this and got no answer says
// nothing about them.
func (self *dohPrimaryState) responded() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.respondedAt = time.Now()
	self.downUntil.Store(0)
}

// respondedAfter reports whether a default server responded after startTime.
func (self *dohPrimaryState) respondedAfter(startTime time.Time) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.respondedAt.After(startTime)
}

// lastLookupResponded reports whether a default server responded since the
// last observed lookup began.
func (self *dohPrimaryState) lastLookupResponded() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return !self.respondedAt.IsZero() && !self.respondedAt.Before(self.lookupStart)
}

// observe records how the primary stage of a lookup that began at startTime
// ended. A lookup that got no response says nothing when a primary responded to
// another one meanwhile: its name is slow, and the name may be a stranger's.
func (self *dohPrimaryState) observe(startTime time.Time, responded bool, exhausted bool) {
	if self == nil {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.lookupStart = startTime
	if responded {
		self.respondedAt = time.Now()
		self.downUntil.Store(0)
	} else if exhausted && !self.respondedAt.After(startTime) {
		self.downUntil.Store(time.Now().Add(dohPrimaryDownExpiration).UnixNano())
	}
}

// dohExhausted reports that every server was asked and none responded. A
// caller that gave up early says nothing about the servers.
func dohExhausted(ctx context.Context, launched int, serverCount int, responded bool) bool {
	return 0 < serverCount && launched == serverCount && !responded && !errors.Is(ctx.Err(), context.Canceled)
}

// dohQueryTiered asks the primary servers, and the backup servers only when
// none of the primaries responded. A response of any kind, a failure code
// included, is a primary that works. The exception is a private address for a
// public platform name, after which the backups are asked for a public one.
// While the primaries of the other ip family respond (family), those are asked
// before the backups.
func dohQueryTiered(
	ctx context.Context,
	httpClient *http.Client,
	stats *serverStats,
	state *dohPrimaryState,
	family *dohFamilyStage,
	primaries []DohServer,
	backups []DohServer,
	ipVersion int,
	recordType string,
	settings *DohSettings,
	domains ...string,
) *dohQueryResult {
	return dohQueryTieredWithProbe(ctx, nil, httpClient, stats, state, family, primaries, backups, ipVersion, recordType, settings, domains...)
}

func dohQueryTieredWithProbe(
	ctx context.Context,
	probeParent context.Context,
	httpClient *http.Client,
	stats *serverStats,
	state *dohPrimaryState,
	family *dohFamilyStage,
	primaries []DohServer,
	backups []DohServer,
	ipVersion int,
	recordType string,
	settings *DohSettings,
	domains ...string,
) *dohQueryResult {
	family.setState(state)
	ask := func(runCtx context.Context, runSettings *DohSettings, servers []DohServer, ver int) *dohQueryResult {
		return dohQueryWithClientResult(runCtx, httpClient, stats, servers, ver, recordType, runSettings, domains...)
	}
	toStageReply := func(result *dohQueryResult) dohStageReply[*dohQueryResult] {
		lastResort := result.lastResortOnly()
		return dohStageReply[*dohQueryResult]{
			value:        result,
			answered:     0 < len(result.AddrTtls) || 0 < len(result.Txts),
			miss:         result.Miss,
			responded:    result.Responded && !lastResort,
			anyResponded: result.Responded || result.AnyResponded,
			exhausted:    result.Exhausted,
			lastResort:   lastResort,
		}
	}
	if 0 < len(backups) && state.down() {
		var askOther dohStage[*dohQueryResult]
		var askedOther atomic.Bool
		if family != nil && family.other != nil {
			askOther = func(runCtx context.Context, runSettings *DohSettings, servers []DohServer) dohStageReply[*dohQueryResult] {
				askedOther.Store(true)
				return toStageReply(ask(runCtx, runSettings, servers, family.other.ipVersion))
			}
		}
		reply := askWhileDown(ctx, probeParent, state, family, settings, primaries, backups, func(runCtx context.Context, runSettings *DohSettings, servers []DohServer) dohStageReply[*dohQueryResult] {
			return toStageReply(ask(runCtx, runSettings, servers, ipVersion))
		}, askOther)
		if reply.value == nil {
			if !askedOther.Load() && family.waitOtherRespondedWithoutAddress(ctx) {
				if others := family.otherDohServers(settings, primaries); 0 < len(others) && ctx.Err() == nil {
					return ask(ctx, settings, others, family.other.ipVersion)
				}
			}
			return newDohQueryResult()
		}
		reply.value.BriefMiss = reply.capped
		if reply.fromBackup {
			reply.value.FromBackup = true
		}
		if !reply.responded && !reply.lastResort && !askedOther.Load() && family.waitOtherRespondedWithoutAddress(ctx) {
			if others := family.otherDohServers(settings, primaries); 0 < len(others) && ctx.Err() == nil {
				return ask(ctx, settings, others, family.other.ipVersion)
			}
		}
		return reply.value
	}
	startTime := time.Now()
	result := ask(ctx, settings, primaries, ipVersion)
	state.observe(startTime, result.Responded || result.AnyResponded, result.Exhausted)
	family.end(result.Responded, 0 < len(result.AddrTtls))
	lastResort := result.lastResortOnly()
	if len(backups) == 0 || !(result.Exhausted || lastResort) {
		return result
	}
	if lastResort {
		// a private answer is only a last resort: before returning it, ask the
		// other family's defaults the way a lookup with no answer does, then
		// the backups, then wait for that family's silent stage
		askedOther := false
		if family.otherResponded(ctx) {
			if others := family.otherDohServers(settings, primaries); 0 < len(others) && ctx.Err() == nil {
				askedOther = true
				if other := ask(ctx, settings, others, family.other.ipVersion); 0 < len(other.AddrTtls) {
					return other
				}
			}
		}
		if ctx.Err() == nil && !dohBackupDisabled.Load() {
			// ask every backup at once for a public address, and not for long
			backupCtx, cancel := context.WithTimeout(ctx, dohLastResortWait)
			defer cancel()
			hurried := *settings
			hurried.DohServerStagger = 0
			if backup := ask(backupCtx, &hurried, backups, ipVersion); 0 < len(backup.AddrTtls) {
				backup.FromBackup = true
				return backup
			}
		}
		if !askedOther && family.waitOtherRespondedWithoutAddress(ctx) {
			if others := family.otherDohServers(settings, primaries); 0 < len(others) && ctx.Err() == nil {
				if other := ask(ctx, settings, others, family.other.ipVersion); 0 < len(other.AddrTtls) {
					return other
				}
			}
		}
		return result
	}
	askedOther := false
	if family.otherResponded(ctx) {
		if others := family.otherDohServers(settings, primaries); 0 < len(others) && ctx.Err() == nil {
			askedOther = true
			result = ask(ctx, settings, others, family.other.ipVersion)
			if !result.Exhausted {
				return result
			}
		}
	}
	// the switch is read again: it may have been turned off since the lookup began
	if ctx.Err() == nil && !dohBackupDisabled.Load() {
		result = ask(ctx, settings, backups, ipVersion)
		result.FromBackup = true
		if result.Responded {
			return result
		}
	}
	if !askedOther && family.waitOtherRespondedWithoutAddress(ctx) {
		if others := family.otherDohServers(settings, primaries); 0 < len(others) && ctx.Err() == nil {
			return ask(ctx, settings, others, family.other.ipVersion)
		}
	}
	return result
}

// UserDnsServers returns the named servers of the process.
func UserDnsServers() DnsServers {
	if servers := userDnsServers.Load(); servers != nil {
		return *servers
	}
	return DnsServers{}
}

// DohBackupEnabled reports whether the backup DoH servers are on.
func DohBackupEnabled() bool {
	return !dohBackupDisabled.Load()
}
