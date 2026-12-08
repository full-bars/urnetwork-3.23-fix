// The order a dial takes through the addresses of a DNS answer
// (net_dial_race.go, orderResolvedDialAddrs). Before it, every path sorted an
// answer's addresses of a family, so a name that answers several -- a
// platform name answering a set of fronts -- had every client's first dial on
// its lowest address. These tests carry a deterministic source in the dial's
// context and check, through each path that turns an answer into a dial
// order, that the first dial goes where the draw puts it, and so over the
// draws to every address; that a failed address still leads to the next until
// every address is tried; and that the family rules and the order of chosen
// addresses are as they were. Names are .example, addresses are documentation
// ranges, and dials are refused or answered in memory.
package connect

import (
	"context"
	"errors"
	"fmt"
	mathrand "math/rand/v2"
	"net"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"time"
)

// The ipv4 addresses a test name answers, out of order.
var answerOrderIpv4s = []netip.Addr{
	netip.MustParseAddr("203.0.113.20"),
	netip.MustParseAddr("192.0.2.30"),
	netip.MustParseAddr("198.51.100.10"),
	netip.MustParseAddr("192.0.2.10"),
	netip.MustParseAddr("203.0.113.10"),
	netip.MustParseAddr("198.51.100.20"),
	netip.MustParseAddr("192.0.2.20"),
	netip.MustParseAddr("203.0.113.30"),
}

// The ipv6 addresses a dual-stack test name answers, out of order.
var answerOrderIpv6s = []netip.Addr{
	netip.MustParseAddr("2001:db8::30"),
	netip.MustParseAddr("2001:db8::10"),
	netip.MustParseAddr("2001:db8::20"),
}

// A deterministic dialAddrRandom whose draw puts the element at index lead
// first: Shuffle rotates its n elements left by lead, and Uint64 answers lead,
// as a rotation's start. A test draws every lead in turn, as a uniform
// generator would over many dials.
type leadDialAddrRandom struct {
	lead int
}

func (self leadDialAddrRandom) Shuffle(n int, swap func(i int, j int)) {
	if n <= 1 {
		return
	}
	// one pass of adjacent swaps moves the first element to the end
	for range self.lead % n {
		for i := 0; i+1 < n; i += 1 {
			swap(i, i+1)
		}
	}
}

func (self leadDialAddrRandom) Uint64() uint64 {
	return uint64(self.lead)
}

// Carries random in ctx for every answer the dial resolves
// (dialAddrRandomFromContext). Production never sets one.
func withDialAddrRandom(ctx context.Context, random dialAddrRandom) context.Context {
	return context.WithValue(ctx, dialAddrRandomContextKey{}, random)
}

// The answer rotated left by lead: the drawn order of a one-family answer
// under leadDialAddrRandom.
func answerOrderRotated(sorted []netip.Addr, lead int) []netip.Addr {
	lead %= len(sorted)
	return slices.Concat(sorted[lead:], sorted[:lead])
}

// Whether a and b hold the same addresses, each once.
func answerOrderSameAddrs(a []netip.Addr, b []netip.Addr) bool {
	return len(a) == len(b) && len(orderDialAddrs(a)) == len(a) && slices.Equal(orderDialAddrs(a), orderDialAddrs(b))
}

// Records the address of every dial attempt. Every attempt is refused but
// one to accept, which connects to an in-memory pipe.
type answerOrderDialer struct {
	accept    netip.Addr
	stateLock sync.Mutex
	attempts  []netip.Addr
}

func (self *answerOrderDialer) dialContext(ctx context.Context, network string, address string) (net.Conn, error) {
	addrPort, err := netip.ParseAddrPort(address)
	if err != nil {
		return nil, fmt.Errorf("the test dials literals only, not %s", address)
	}
	addr := addrPort.Addr().Unmap()
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.attempts = append(self.attempts, addr)
	}()
	if addr != self.accept {
		return nil, errors.New("refused by the test")
	}
	client, peer := net.Pipe()
	peer.Close()
	return client, nil
}

func (self *answerOrderDialer) recorded() []netip.Addr {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.attempts)
}

// A uniform generator spreads the first address of an answer over all of the
// answer, and every order holds the whole answer. The answer itself, which
// may be a cache's, is left as it was. The generator is a seeded PCG, so the
// draws, and the spread checked, are the same on every run.
func TestOrderResolvedDialAddrsSpreadsTheFirstAddress(t *testing.T) {
	random := mathrand.New(mathrand.NewPCG(1207, 1207))
	answer := slices.Clone(answerOrderIpv4s)
	sorted := orderDialAddrs(answer)
	firstCounts := map[netip.Addr]int{}
	for range 400 {
		ordered := orderResolvedDialAddrs(answer, random)
		if !answerOrderSameAddrs(ordered, sorted) {
			t.Fatalf("order %v does not hold the answer %v", ordered, sorted)
		}
		firstCounts[ordered[0]] += 1
	}
	for _, addr := range sorted {
		if firstCounts[addr] == 0 {
			t.Errorf("%s never came first in 400 orders: %v", addr, firstCounts)
		}
	}
	if !slices.Equal(answer, answerOrderIpv4s) {
		t.Fatalf("the answer was modified: %v", answer)
	}
}

// IPV6.md C6 with answers of several addresses: every place of a dual-stack
// answer keeps orderDialAddrs's family, v6 first and alternating while both
// last, whatever the draw; only the addresses within a family move.
func TestOrderResolvedDialAddrsKeepsTheFamilyInterleave(t *testing.T) {
	answer := slices.Concat(answerOrderIpv4s, answerOrderIpv6s)
	stable := orderDialAddrs(answer)
	firstIpv4s := map[netip.Addr]bool{}
	firstIpv6s := map[netip.Addr]bool{}
	for lead := range len(answerOrderIpv4s) {
		ordered := orderResolvedDialAddrs(answer, leadDialAddrRandom{lead: lead})
		if !answerOrderSameAddrs(ordered, stable) {
			t.Fatalf("lead %d: order %v does not hold the answer %v", lead, ordered, stable)
		}
		for i := range stable {
			if ordered[i].Is4() != stable[i].Is4() {
				t.Fatalf("lead %d: place %d holds %s, want an address of %s's family (order %v)", lead, i, ordered[i], stable[i], ordered)
			}
		}
		firstIpv6s[ordered[0]] = true
		firstIpv4s[ordered[1]] = true
	}
	if len(firstIpv4s) != len(answerOrderIpv4s) || len(firstIpv6s) != len(answerOrderIpv6s) {
		t.Fatalf("first addresses v4 %v v6 %v, want every address of each family", firstIpv4s, firstIpv6s)
	}
}

// The QUIC carriers' path through the system resolver -- a strategy with a
// resolver of its own, or a name no internal DoH protects -- draws the order
// of each answer too: the list (resolveControlUDPAddrs) and the one address of
// a single-socket mode (resolveUDPAddrWithResolver) start, over the draws, on
// every address, where they started on the resolver's first before.
func TestControlUdpSystemResolverFollowsTheDrawnOrder(t *testing.T) {
	resolver := newFamilyTestResolver(t, answerOrderIpv4s...)
	settings := DefaultClientStrategySettings()
	settings.ConnectSettings.Log = NewNoopLogger()
	settings.ConnectSettings.Resolver = resolver
	strategy := &ClientStrategy{ctx: t.Context(), settings: settings}
	firstAddrs := map[netip.Addr]bool{}
	pickedAddrs := map[netip.Addr]bool{}
	for lead := range len(answerOrderIpv4s) {
		ctx := withDialAddrRandom(t.Context(), leadDialAddrRandom{lead: lead})
		udpAddrs, err := strategy.resolveControlUDPAddrs(ctx, "front.service.example:443", 0)
		if err != nil {
			t.Fatalf("lead %d: %v", lead, err)
		}
		addrs := []netip.Addr{}
		for _, udpAddr := range udpAddrs {
			addr, _ := netip.AddrFromSlice(udpAddr.IP)
			addrs = append(addrs, addr.Unmap())
		}
		if !answerOrderSameAddrs(addrs, answerOrderIpv4s) {
			t.Fatalf("lead %d: candidates %v do not hold the answer", lead, addrs)
		}
		firstAddrs[addrs[0]] = true

		udpAddr, err := resolveUDPAddrWithResolver(ctx, "front.service.example:443", resolver, false)
		if err != nil {
			t.Fatalf("lead %d: %v", lead, err)
		}
		picked, _ := netip.AddrFromSlice(udpAddr.IP)
		pickedAddrs[picked.Unmap()] = true
	}
	if len(firstAddrs) != len(answerOrderIpv4s) {
		t.Errorf("the lists started on %v, want every address of the answer", firstAddrs)
	}
	if len(pickedAddrs) != len(answerOrderIpv4s) {
		t.Errorf("the single picks were %v, want every address of the answer", pickedAddrs)
	}
}

// IPV6.md C7 with answers of several addresses: a named first family still
// leads whatever the draw, at the address the draw puts first in it, with the
// other family's answer published first.
func TestDialFirstIpFamilyLeadsAtTheDrawnAddress(t *testing.T) {
	familyAddrs := map[int][]netip.Addr{
		4: orderDialAddrs(answerOrderIpv4s),
		6: orderDialAddrs(answerOrderIpv6s),
	}
	for _, first := range []int{4, 6} {
		other := otherIpFamily(first)
		for lead := range len(answerOrderIpv4s) {
			results := make(chan dohDialQueryResult, 2)
			results <- firstFamilyAnswer(other, familyAddrs[other]...)
			results <- firstFamilyAnswer(first, familyAddrs[first]...)
			dialer := newFirstFamilyDialer()
			ctx, cancel := context.WithTimeout(withDialAddrRandom(t.Context(), leadDialAddrRandom{lead: lead}), time.Minute)
			conn, err := dialAddrsRaceWithResolution(ctx, nil, time.Hour, dialer.dial, &dialAddrResolution{
				results:       results,
				pending:       2,
				host:          "first-family.example",
				firstIpFamily: first,
			})
			cancel()
			if err != nil {
				t.Fatalf("first v%d lead %d: %v", first, lead, err)
			}
			conn.Close()
			want := answerOrderRotated(familyAddrs[first], lead)[0]
			launchedAddrs := []netip.Addr{}
			for _, launch := range dialer.recorded() {
				launchedAddrs = append(launchedAddrs, launch.addr)
			}
			if !slices.Equal(launchedAddrs, []netip.Addr{want}) {
				t.Fatalf("first v%d lead %d: launches %v, want only %s", first, lead, launchedAddrs, want)
			}
		}
	}
}

// The system resolver's stream path (resolveDialAddrs): the first address of a
// family goes where the draw puts it, and every address stays in the list.
func TestResolveDialAddrsFollowsTheDrawnOrder(t *testing.T) {
	resolver := newFamilyTestResolver(t, answerOrderIpv4s...)
	sorted := orderDialAddrs(answerOrderIpv4s)
	for lead := range len(sorted) {
		ctx := withDialAddrRandom(t.Context(), leadDialAddrRandom{lead: lead})
		got, err := resolveDialAddrs(ctx, resolver, "tcp", "dual.service.test")
		if err != nil {
			t.Fatal(err)
		}
		if want := answerOrderRotated(sorted, lead); !slices.Equal(got, want) {
			t.Fatalf("lead %d: resolved %v, want %v", lead, got, want)
		}
	}
}
