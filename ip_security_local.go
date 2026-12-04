package connect

// Owner decision, 2026-12-03. The widths in this file, the allow on addresses
// it has not read yet, and the refusal that reports no abuse are deliberate
// and narrower than upstream. Do not take upstream's wider rule (an
// interface's own prefix, a /56 default, a fail-closed unread state, an abuse
// incident) in an upstream sync or port.
//
// The provider-local guard. A provider (exit) egresses remote clients'
// traffic from its own host, so a destination that is that host, or that sits
// on one of its links, reaches the provider's own services and LAN however
// public its address looks: the host's global IPv6 address and its /64, the
// router at that /64, a public IPv4 address bound to an interface. In the
// provider role such a destination is not public: its packets are dropped
// with the reason provider-local. The client role (the device's own egress)
// has no guard, and a same-network relationship (ProvideMode_Network)
// bypasses it with the rest of the public rules, so a user's own devices
// still reach their own LAN.
//
// What is local:
//   - every public IPv4 address on every interface, up or down (physical,
//     tun/utun, tailscale, docker, wireguard and the rest), as that address
//     alone, whatever mask the interface reports;
//   - the /64 around every public IPv6 interface address, even when the
//     interface reports a /128 (DHCPv6), and never more than that whatever
//     prefix the interface reports: a /56, a /32 or a /0 on a tunnel adds
//     nothing outside the address's own /64;
//   - every address the platform observes this host connecting from
//     (SetProviderObservedAddresses): an IPv4 one as itself, an IPv6 one as
//     the prefix of ProviderLocalSecurityPolicySettings.Ipv6PrefixBits
//     (default /64) around it. Behind a NAT that is the router's public
//     address, which a consumer would otherwise reach by hairpin NAT, and in
//     a container it is the host's;
//   - the service anycast addresses (providerLocalAnycastAddrs), which the
//     network in front of this host answers, snapshot or not.
//
// A non-public interface address (RFC 1918, CGNAT, ULA, link-local, ...)
// contributes nothing: its link is inside a block the public rule already
// refuses for every relationship but a same-network one, and leaving it out
// keeps a bogus wide mask on such an interface from making public space local.
//
// The addresses are one snapshot per process behind an atomic pointer, since
// the host and its links are the same for every provider of the process. A
// guard that is the only live one reads them before its policy is returned,
// and the snapshot's refresh loop re-reads them while any guard is live: on
// an interval (providerLocalNetworksSettings) and after every
// NetworkChanged. With no live guard the loop idles and reads nothing. The
// process snapshot's loop starts with the package, so it belongs to no caller:
// a provider built inside a test's synctest bubble cannot capture it. The
// per-packet check loads the pointer and searches small sorted tables; it
// never blocks, reads interfaces or allocates.
//
// Before the first read succeeds the guard is open: every otherwise public
// destination is allowed, except the service anycast addresses and the
// platform-observed addresses, which need no read and stay local. A refused
// read logs one warning for as long as it lasts, without naming any address,
// and the first read after it logs one recovery line. The dial guard follows
// the same rule. A refusal is a drop and not an incident: the consumer did
// nothing wrong, and an incident reports it for abuse once per packet.

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wlynxg/anet"
)

// The width of an IPv6 subnet (RFC 4291). An interface address is local with
// its own /64 only: never wider, whatever prefix the interface reports, and
// never narrower, so a /128 from DHCPv6 still covers the subnet.
const ipv6SubnetBits = 64

// The service anycast addresses: every anycast address the IANA
// special-purpose registries list for a service the network in front of the
// sender provides (checked 2026-11-09). The registries mark them globally
// reachable, so the public rule admits them (ip_security_public.go), but a
// request to one is answered by that network, and from a provider the sender
// is the provider host:
//   - port control (PCP, RFC 7723): the gateway in front of the sender, a home
//     router or an ISP's carrier-grade NAT, maps a port of its public address
//     to the sender for whoever asks;
//   - TURN (RFC 8155): the network's own TURN server allocates relays for the
//     sender, from inside that network;
//   - DNS-SD service registration (SRP, RFC 9665): the network's registrar
//     publishes services on its links for the sender.
//
// They are local wherever the provider is, with or without a snapshot.
var providerLocalAnycastAddrs = []netip.Addr{
	// port control
	netip.MustParseAddr("192.0.0.9"),
	netip.MustParseAddr("2001:1::1"),
	// turn
	netip.MustParseAddr("192.0.0.10"),
	netip.MustParseAddr("2001:1::2"),
	// dns-sd service registration
	netip.MustParseAddr("2001:1::3"),
}

// isProviderLocalAnycastAddr reports whether addr, or the IPv4 address it
// maps, is a service anycast address. It never allocates.
func isProviderLocalAnycastAddr(addr netip.Addr) bool {
	return slices.Contains(providerLocalAnycastAddrs, addr.Unmap().WithZone(""))
}

// ProviderLocalSecurityPolicySettings configures the provider-local guard of
// the provider role's policy (DefaultProviderSecurityPolicy). The client role
// has no guard.
type ProviderLocalSecurityPolicySettings struct {
	// Ipv6PrefixBits is the width, in bits, of the local prefix around each
	// observed IPv6 address (SetProviderObservedAddresses). It does not
	// widen an interface address: an interface address is local with its
	// /64 only (see the file's header). The default, 64, covers a whole
	// subnet. Values outside 1 to 64 mean 64, the narrowest width that
	// still covers a subnet, so a configured width never narrows an
	// observed address below it.
	Ipv6PrefixBits int
}

func DefaultProviderLocalSecurityPolicySettings() *ProviderLocalSecurityPolicySettings {
	return &ProviderLocalSecurityPolicySettings{
		Ipv6PrefixBits: 64,
	}
}

// The IPv6 width the guard applies, 1 to 64.
func (self *ProviderLocalSecurityPolicySettings) effectiveIpv6PrefixBits() int {
	if self.Ipv6PrefixBits < 1 || ipv6SubnetBits < self.Ipv6PrefixBits {
		return ipv6SubnetBits
	}
	return self.Ipv6PrefixBits
}

// providerLocalNetworksSettings tunes the process-wide snapshot of this
// host's addresses.
type providerLocalNetworksSettings struct {
	// RefreshInterval is how often the snapshot re-reads the interface
	// addresses while a provider guard is live. 30s: a desktop or server
	// host has nothing that reports an address change, and the read is one
	// address dump. Non-positive disables the periodic read; network changes
	// and a guard that is the only live one still read.
	RefreshInterval time.Duration
	// NetworkChangeDelay is how long after a network change the snapshot
	// re-reads, so a burst of path updates becomes one read and the new
	// link's addresses have a moment to be configured. Non-positive reads at
	// once.
	NetworkChangeDelay time.Duration
	// MaxObservedAddressCount bounds the platform-observed addresses kept
	// (SetProviderObservedAddresses); later ones are ignored. 16: a provider
	// has a few transports, each seen from one public address per family.
	// Non-positive keeps none.
	MaxObservedAddressCount int
}

func defaultProviderLocalNetworksSettings() *providerLocalNetworksSettings {
	return &providerLocalNetworksSettings{
		RefreshInterval:         30 * time.Second,
		NetworkChangeDelay:      1 * time.Second,
		MaxObservedAddressCount: 16,
	}
}

// processProviderLocalNetworks is the snapshot every provider policy of this
// process reads. Its loop runs for the life of the process, idle while no
// provider policy is live.
var processProviderLocalNetworks = newProviderLocalNetworks(
	context.Background(),
	defaultProviderLocalNetworksSettings(),
	hostProviderLocalAddresses,
	time.After,
)

// SetProviderObservedAddresses replaces the public addresses the platform
// observes this host connecting from. In the provider role each is local: an
// IPv4 address as itself, an IPv6 address as the local prefix around it at
// the configured width (default /64). An address that is not public unicast
// is ignored, and at most 16 are kept, in order. They count as soon as they
// are set, before the first interface read. It never waits on an interface
// read.
func SetProviderObservedAddresses(addrs []netip.Addr) {
	processProviderLocalNetworks.setObservedAddresses(addrs)
}

// providerLocalNetworks owns a snapshot of this host's addresses. Safe for
// concurrent use; the snapshot is read without locks.
type providerLocalNetworks struct {
	settings *providerLocalNetworksSettings
	// reads every interface address
	readAddresses func() ([]net.Addr, error)
	// the refresh loop's clock
	after func(time.Duration) <-chan time.Time

	// nil until the first read succeeds
	snapshot atomic.Pointer[providerLocalSnapshot]
	// the platform-observed addresses, published as soon as they are set so
	// they are local before the first read. nil when there are none.
	observedSnapshot atomic.Pointer[providerLocalSnapshot]
	// a coalesced network-change wake for the refresh loop
	networkChange chan struct{}
	// a coalesced wake for the refresh loop when a guard comes or goes
	guardChange chan struct{}

	// serializes reads, so an older read never publishes over a newer one.
	// Taken before stateLock.
	readLock sync.Mutex

	stateLock sync.Mutex
	// the last successful read's interface addresses
	interfaceAddresses []providerLocalAddress
	observedAddresses  []netip.Addr
	guardCount         int
	// a warning was logged for the unread period in progress
	readRefused bool
	// closed when the read of the latest idle to active transition has ended
	activation chan struct{}
}

// newProviderLocalNetworks starts the refresh loop, which runs until ctx ends.
// The loop belongs to the caller's goroutine context, so the process snapshot
// is built at package initialization, before any test bubble exists.
func newProviderLocalNetworks(
	ctx context.Context,
	settings *providerLocalNetworksSettings,
	readAddresses func() ([]net.Addr, error),
	after func(time.Duration) <-chan time.Time,
) *providerLocalNetworks {
	networks := &providerLocalNetworks{
		settings:      settings,
		readAddresses: readAddresses,
		after:         after,
		networkChange: make(chan struct{}, 1),
		guardChange:   make(chan struct{}, 1),
	}
	go HandleError(func() {
		networks.run(ctx)
	})
	return networks
}

// acquire registers one provider guard and returns its release, which is
// safe to call more than once. A guard that is the only live one reads the
// addresses before acquire returns, so a provider starts from a current
// snapshot unless the platform refuses the read. A guard that joins while that
// read is running waits for it. Every guard reads while no read has succeeded.
// acquire wakes the refresh loop but never waits for it.
func (self *providerLocalNetworks) acquire() (release func()) {
	only, activation := func() (bool, chan struct{}) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.guardCount += 1
		if self.guardCount == 1 {
			self.activation = make(chan struct{})
			return true, self.activation
		}
		return false, self.activation
	}()
	self.wake(self.guardChange)
	if only {
		func() {
			defer close(activation)
			self.refresh()
		}()
	} else {
		<-activation
		if self.snapshot.Load() == nil {
			self.refresh()
		}
	}
	var releaseOnce sync.Once
	return func() {
		releaseOnce.Do(func() {
			func() {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()
				self.guardCount -= 1
			}()
			self.wake(self.guardChange)
		})
	}
}

func (self *providerLocalNetworks) guarded() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return 0 < self.guardCount
}

// run re-reads the addresses on the refresh interval and after network
// changes while any guard is live, and idles without reading while none is,
// until ctx ends. Every wait is on ctx, a guard change, the interval or a
// network change, so the loop cannot spin. The interval wait in progress
// survives guard changes, so guards that come and go cannot postpone a read.
func (self *providerLocalNetworks) run(ctx context.Context) {
	defer AddNetworkChangeListener(self.networkChanged)()
	var refreshTimeout <-chan time.Time
	for {
		if !self.guarded() {
			// the next guard reads before it returns, and the interval starts
			// over with it
			refreshTimeout = nil
			select {
			case <-ctx.Done():
				return
			case <-self.guardChange:
			}
			continue
		}
		if refreshTimeout == nil && 0 < self.settings.RefreshInterval {
			refreshTimeout = self.after(self.settings.RefreshInterval)
		}
		select {
		case <-ctx.Done():
			return
		case <-self.guardChange:
			continue
		case <-refreshTimeout:
		case <-self.networkChange:
			if 0 < self.settings.NetworkChangeDelay {
				select {
				case <-ctx.Done():
					return
				case <-self.after(self.settings.NetworkChangeDelay):
				}
			}
			// the read below covers a change signaled during the delay
			select {
			case <-self.networkChange:
			default:
			}
		}
		refreshTimeout = nil
		// The last guard can release while the delay runs. It needed no read,
		// and the next guard reads before it returns, so publishing a snapshot
		// now would only make that guard wait for a second read.
		if !self.guarded() {
			continue
		}
		self.refresh()
	}
}

// networkChanged wakes the refresh loop. It never blocks.
func (self *providerLocalNetworks) networkChanged() {
	self.wake(self.networkChange)
}

// wake signals one of the loop's coalesced wake channels without blocking.
func (self *providerLocalNetworks) wake(change chan struct{}) {
	select {
	case change <- struct{}{}:
	default:
	}
}

// refresh reads the interface addresses and publishes a new snapshot. A
// failed read keeps the last snapshot, or none. A refusal is logged once per
// unread period, without naming any address, and the read that ends the
// period logs one recovery line.
func (self *providerLocalNetworks) refresh() {
	self.readLock.Lock()
	defer self.readLock.Unlock()

	netAddresses, err := self.readAddresses()
	if err != nil {
		if self.snapshot.Load() == nil {
			self.stateLock.Lock()
			warn := !self.readRefused
			self.readRefused = true
			self.stateLock.Unlock()
			if warn {
				loggerOrDefault(nil).Warningf("[security]provider local addresses unreadable, public destinations are allowed until a read succeeds: %s\n", err)
			}
		} else {
			loggerOrDefault(nil).Infof("[security]provider local addresses unreadable, keeping the last read: %s\n", err)
		}
		return
	}
	interfaceAddresses := make([]providerLocalAddress, 0, len(netAddresses))
	for _, netAddress := range netAddresses {
		if address, ok := providerLocalAddressOf(netAddress); ok {
			interfaceAddresses = append(interfaceAddresses, address)
		}
	}

	self.stateLock.Lock()
	self.interfaceAddresses = interfaceAddresses
	self.snapshot.Store(newProviderLocalSnapshot(self.interfaceAddresses, nil))
	recovered := self.readRefused
	self.readRefused = false
	self.stateLock.Unlock()
	if recovered {
		loggerOrDefault(nil).Infof("[security]provider local addresses readable again, the provider local rule is enforced\n")
	}
}

// setObservedAddresses validates and keeps the observed addresses, and
// publishes them at once: they need no interface read, so they are local
// before the first one succeeds.
func (self *providerLocalNetworks) setObservedAddresses(addrs []netip.Addr) {
	maxCount := max(0, self.settings.MaxObservedAddressCount)
	observedAddresses := make([]netip.Addr, 0, min(len(addrs), maxCount))
	for _, addr := range addrs {
		if len(observedAddresses) == maxCount {
			break
		}
		addr = addr.Unmap()
		if !isPublicUnicastAddr(addr) || slices.Contains(observedAddresses, addr) {
			continue
		}
		observedAddresses = append(observedAddresses, addr)
	}

	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if slices.Equal(self.observedAddresses, observedAddresses) {
		return
	}
	self.observedAddresses = observedAddresses
	if len(self.observedAddresses) == 0 {
		self.observedSnapshot.Store(nil)
	} else {
		self.observedSnapshot.Store(newProviderLocalSnapshot(nil, self.observedAddresses))
	}
}

// containsAddr reports whether addr is this host or on one of its links, at
// the default provider policy's IPv6 width, or a service anycast address. It
// needs no successful read: the observed addresses count as soon as they are
// set. Not for the packet path: it allocates.
func (self *providerLocalNetworks) containsAddr(addr netip.Addr) bool {
	if !addr.IsValid() {
		return false
	}
	if isProviderLocalAnycastAddr(addr) {
		return true
	}
	ip := net.IP(addr.Unmap().AsSlice())
	return self.containsIp(ip)
}

// containsIp is containsAddr for a net.IP, checking the interface snapshot
// and the observed addresses.
func (self *providerLocalNetworks) containsIp(ip net.IP) bool {
	ipv6PrefixBits := DefaultProviderLocalSecurityPolicySettings().effectiveIpv6PrefixBits()
	if snapshot := self.snapshot.Load(); snapshot != nil && snapshot.contains(ip, ipv6PrefixBits) {
		return true
	}
	if snapshot := self.observedSnapshot.Load(); snapshot != nil && snapshot.contains(ip, ipv6PrefixBits) {
		return true
	}
	return false
}

// hostProviderLocalAddresses reads every address of every interface, up or
// down. anet and not net, for the reason hostControlFamilyInterfaces gives:
// Android 11 refuses the netlink request net uses. One address dump serves
// every interface. When it fails (an interface that disappears between the
// dump and the interface table it is joined with fails the whole read), the
// per-interface read control_family uses skips the vanished interface.
func hostProviderLocalAddresses() ([]net.Addr, error) {
	netAddresses, err := anet.InterfaceAddrs()
	if err == nil {
		return netAddresses, nil
	}
	netAddresses, byInterfaceErr := providerLocalAddressesByInterface(anet.Interfaces, anet.InterfaceAddrsByInterface)
	if byInterfaceErr != nil {
		return nil, errors.Join(err, byInterfaceErr)
	}
	return netAddresses, nil
}

// providerLocalAddressesByInterface reads the addresses one interface at a
// time. A failed interface is skipped only when a second listing shows that it
// is gone. Otherwise the whole read fails: a partial list would leave a live
// address open, and a failed refresh keeps the last snapshot, or none.
func providerLocalAddressesByInterface(
	list func() ([]net.Interface, error),
	addresses func(*net.Interface) ([]net.Addr, error),
) ([]net.Addr, error) {
	interfaces, err := list()
	if err != nil {
		return nil, err
	}
	listed := make(map[int]string, len(interfaces))
	for _, iface := range interfaces {
		listed[iface.Index] = iface.Name
	}
	var netAddresses []net.Addr
	for _, iface := range interfaces {
		interfaceAddresses, err := addresses(&iface)
		if err != nil {
			current, listErr := list()
			if listErr != nil {
				return nil, errors.Join(err, listErr)
			}
			for _, other := range current {
				if other.Index == iface.Index {
					return nil, fmt.Errorf("interface %s addresses unreadable: %w", iface.Name, err)
				}
				if name, ok := listed[other.Index]; !ok || name != other.Name {
					return nil, fmt.Errorf("interface %s appeared during address read: %w", other.Name, err)
				}
			}
			continue
		}
		netAddresses = append(netAddresses, interfaceAddresses...)
	}
	return netAddresses, nil
}

// providerLocalAddress is one public interface address. The rule uses the
// address alone or its /64, whatever mask the interface reports (see the
// file's header), so the mask is not kept.
type providerLocalAddress struct {
	addr netip.Addr
}

// providerLocalAddressOf reads an interface address, dropping its mask.
func providerLocalAddressOf(netAddress net.Addr) (providerLocalAddress, bool) {
	var ip net.IP
	switch v := netAddress.(type) {
	case *net.IPNet:
		ip = v.IP
	case *net.IPAddr:
		ip = v.IP
	default:
		return providerLocalAddress{}, false
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return providerLocalAddress{}, false
	}
	return providerLocalAddress{addr: addr.Unmap()}, true
}

// providerLocalGuard is one provider policy's view of the snapshot.
type providerLocalGuard struct {
	settings *ProviderLocalSecurityPolicySettings
	networks *providerLocalNetworks
	// the IPv6 width, 1 to 64
	ipv6PrefixBits int
}

// newProviderLocalGuard registers the guard with networks until ctx ends.
func newProviderLocalGuard(ctx context.Context, settings *ProviderLocalSecurityPolicySettings, networks *providerLocalNetworks) *providerLocalGuard {
	if settings == nil {
		settings = DefaultProviderLocalSecurityPolicySettings()
	}
	context.AfterFunc(ctx, networks.acquire())
	return &providerLocalGuard{
		settings:       settings,
		networks:       networks,
		ipv6PrefixBits: settings.effectiveIpv6PrefixBits(),
	}
}

type providerLocalVerdict int

const (
	// not this host and not on its links
	providerLocalNo providerLocalVerdict = iota
	// this host, on one of its links, an observed address or a service
	// anycast address
	providerLocalYes
)

// inspect judges a destination the public rule admitted. It never blocks or
// allocates. Before the first read it still refuses the anycast addresses and
// the observed addresses, which need no read, and allows everything else.
func (self *providerLocalGuard) inspect(ip net.IP) providerLocalVerdict {
	if addr, ok := netip.AddrFromSlice(ip); ok && isProviderLocalAnycastAddr(addr) {
		return providerLocalYes
	}
	if snapshot := self.networks.snapshot.Load(); snapshot != nil && snapshot.contains(ip, self.ipv6PrefixBits) {
		return providerLocalYes
	}
	if snapshot := self.networks.observedSnapshot.Load(); snapshot != nil && snapshot.contains(ip, self.ipv6PrefixBits) {
		return providerLocalYes
	}
	return providerLocalNo
}

// providerLocalSnapshot is an immutable view of one set of addresses.
type providerLocalSnapshot struct {
	// sorted, disjoint and not adjacent
	ipv4Ranges []providerLocalIpv4Range
	// the upper 64 bits of each interface address's /64, sorted and distinct.
	// An interface address is local with its /64 only.
	ipv6InterfaceSubnets []uint64
	// the upper 64 bits of each observed IPv6 address, sorted and distinct.
	// The guard widens each to its configured width.
	ipv6ObservedSubnets []uint64
}

type providerLocalIpv4Range struct {
	first uint32
	last  uint32
}

// newProviderLocalSnapshot builds the tables from a set of public interface
// addresses and a set of observed addresses. An interface address is local as
// itself (IPv4) or with its /64 (IPv6); an observed IPv4 address as itself and
// an observed IPv6 address with its /64, which the guard widens to its
// configured width.
func newProviderLocalSnapshot(interfaceAddresses []providerLocalAddress, observedAddresses []netip.Addr) *providerLocalSnapshot {
	snapshot := &providerLocalSnapshot{}
	var ipv4Ranges []providerLocalIpv4Range
	addIpv4 := func(addr netip.Addr) {
		addr4 := addr.As4()
		value := binary.BigEndian.Uint32(addr4[:])
		ipv4Ranges = append(ipv4Ranges, providerLocalIpv4Range{first: value, last: value})
	}
	ipv6Upper := func(addr netip.Addr) uint64 {
		addr16 := addr.As16()
		return binary.BigEndian.Uint64(addr16[:8])
	}
	for _, address := range interfaceAddresses {
		if !isPublicUnicastAddr(address.addr) {
			continue
		}
		if address.addr.Is4() {
			addIpv4(address.addr)
		} else {
			snapshot.ipv6InterfaceSubnets = append(snapshot.ipv6InterfaceSubnets, ipv6Upper(address.addr))
		}
	}
	for _, addr := range observedAddresses {
		if addr.Is4() {
			addIpv4(addr)
		} else {
			snapshot.ipv6ObservedSubnets = append(snapshot.ipv6ObservedSubnets, ipv6Upper(addr))
		}
	}

	slices.SortFunc(ipv4Ranges, func(a providerLocalIpv4Range, b providerLocalIpv4Range) int {
		switch {
		case a.first < b.first:
			return -1
		case b.first < a.first:
			return 1
		default:
			return 0
		}
	})
	for _, ipv4Range := range ipv4Ranges {
		if n := len(snapshot.ipv4Ranges); 0 < n && uint64(ipv4Range.first) <= uint64(snapshot.ipv4Ranges[n-1].last)+1 {
			// overlapping or adjacent
			snapshot.ipv4Ranges[n-1].last = max(snapshot.ipv4Ranges[n-1].last, ipv4Range.last)
		} else {
			snapshot.ipv4Ranges = append(snapshot.ipv4Ranges, ipv4Range)
		}
	}
	slices.Sort(snapshot.ipv6InterfaceSubnets)
	snapshot.ipv6InterfaceSubnets = slices.Compact(snapshot.ipv6InterfaceSubnets)
	slices.Sort(snapshot.ipv6ObservedSubnets)
	snapshot.ipv6ObservedSubnets = slices.Compact(snapshot.ipv6ObservedSubnets)
	return snapshot
}

// contains reports whether ip is local, with an IPv4-mapped address judged as
// its IPv4 address. ipv6PrefixBits must be 1 to 64 and applies to observed
// addresses only. A malformed address is local: the guard fails closed.
func (self *providerLocalSnapshot) contains(ip net.IP, ipv6PrefixBits int) bool {
	if ip4 := ip.To4(); ip4 != nil {
		return self.containsIpv4(binary.BigEndian.Uint32(ip4))
	}
	if len(ip) != net.IPv6len {
		return true
	}
	upper := binary.BigEndian.Uint64(ip[:8])
	return self.containsIpv6Interface(upper) || self.containsIpv6Observed(upper, ipv6PrefixBits)
}

func (self *providerLocalSnapshot) containsIpv4(value uint32) bool {
	// the first range that ends at or after value
	i, j := 0, len(self.ipv4Ranges)
	for i < j {
		h := int(uint(i+j) >> 1)
		if self.ipv4Ranges[h].last < value {
			i = h + 1
		} else {
			j = h
		}
	}
	return i < len(self.ipv4Ranges) && self.ipv4Ranges[i].first <= value
}

// containsIpv6Interface reports whether upper is the upper 64 bits of an
// interface address's /64.
func (self *providerLocalSnapshot) containsIpv6Interface(upper uint64) bool {
	i, j := 0, len(self.ipv6InterfaceSubnets)
	for i < j {
		h := int(uint(i+j) >> 1)
		if self.ipv6InterfaceSubnets[h] < upper {
			i = h + 1
		} else {
			j = h
		}
	}
	return i < len(self.ipv6InterfaceSubnets) && self.ipv6InterfaceSubnets[i] == upper
}

// containsIpv6Observed reports whether upper is inside an observed address's
// prefix at the guard's width.
func (self *providerLocalSnapshot) containsIpv6Observed(upper uint64, ipv6PrefixBits int) bool {
	// the anchors are sorted, so their prefixes at any one width are too
	shift := uint(ipv6SubnetBits - ipv6PrefixBits)
	target := upper >> shift
	i, j := 0, len(self.ipv6ObservedSubnets)
	for i < j {
		h := int(uint(i+j) >> 1)
		if self.ipv6ObservedSubnets[h]>>shift < target {
			i = h + 1
		} else {
			j = h
		}
	}
	return i < len(self.ipv6ObservedSubnets) && self.ipv6ObservedSubnets[i]>>shift == target
}

// isPublicUnicastAddr applies this tree's public-address rule to a netip address.
func isPublicUnicastAddr(addr netip.Addr) bool {
	return addr.IsValid() && isPublicUnicast(net.IP(addr.Unmap().AsSlice()))
}
