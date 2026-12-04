package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// recordedGuard stands in for connect.SetProviderObservedAddresses. It records
// every set the provider publishes, in order.
type recordedGuard struct {
	mu    sync.Mutex
	sets  [][]netip.Addr
	calls chan []netip.Addr
}

func newRecordedGuard() *recordedGuard {
	return &recordedGuard{calls: make(chan []netip.Addr, 16)}
}

func (self *recordedGuard) publish(addrs []netip.Addr) {
	self.mu.Lock()
	self.sets = append(self.sets, slices.Clone(addrs))
	self.mu.Unlock()
	self.calls <- slices.Clone(addrs)
}

// next waits for the next published set. A background refresh publishes under
// cachedIPMu, so receiving here also orders the test after that refresh.
func (self *recordedGuard) next(t *testing.T) []netip.Addr {
	t.Helper()
	select {
	case addrs := <-self.calls:
		return addrs
	case <-time.After(5 * time.Second):
		t.Fatal("the provider-local guard was never published to")
		return nil
	}
}

func (self *recordedGuard) all() [][]netip.Addr {
	self.mu.Lock()
	defer self.mu.Unlock()
	return slices.Clone(self.sets)
}

// resetPublicIPCache clears the public IP cache and swaps both lookups and the
// guard publish for the duration of the test. The fetch funcs are read under
// cachedIPMu by the background refresh, so every swap and restore happens under
// that same lock.
func resetPublicIPCache(t *testing.T, fetch4, fetch6 func() string) *recordedGuard {
	t.Helper()
	guard := newRecordedGuard()

	cachedIPMu.Lock()
	deadline := time.Now().Add(5 * time.Second)
	for cachedIPRefresh && time.Now().Before(deadline) {
		cachedIPMu.Unlock()
		time.Sleep(time.Millisecond)
		cachedIPMu.Lock()
	}
	oldFetch4, oldFetch6 := fetchPublicIPFunc, fetchPublicIPv6Func
	oldPublish := publishProviderObservedAddrs
	oldIP, oldIP6, oldTime, oldRefresh := cachedIP, cachedIPv6, cachedIPTime, cachedIPRefresh
	cachedIP, cachedIPv6, cachedIPTime, cachedIPRefresh = "", "", time.Time{}, false
	fetchPublicIPFunc, fetchPublicIPv6Func = fetch4, fetch6
	publishProviderObservedAddrs = guard.publish
	cachedIPMu.Unlock()

	t.Cleanup(func() {
		cachedIPMu.Lock()
		fetchPublicIPFunc, fetchPublicIPv6Func = oldFetch4, oldFetch6
		publishProviderObservedAddrs = oldPublish
		cachedIP, cachedIPv6, cachedIPTime, cachedIPRefresh = oldIP, oldIP6, oldTime, oldRefresh
		cachedIPMu.Unlock()
	})
	return guard
}

// The IPv6 egress never reached the guard before: the lookup read 16 bytes,
// kept an IPv4 answer only, and the guard was published from that one value.
// A host that answers over IPv6 has to publish both families, in one call,
// because the setter replaces the whole set.
func TestPublicIPRefreshPublishesBothFamilies(t *testing.T) {
	dir, cleanup := tempHome(t)
	defer cleanup()
	os.Unsetenv("URNETWORK_PUBLIC_IP")
	disableFile(t, dir, false)

	guard := resetPublicIPCache(t,
		func() string { return "203.0.113.5" },
		func() string { return "2a02:6ea0:c035::11" },
	)

	if got := resolvePublicIP(); got != "" {
		t.Fatalf("cold resolvePublicIP = %q, want the empty cached value", got)
	}
	addrs := guard.next(t)
	want := []netip.Addr{netip.MustParseAddr("203.0.113.5"), netip.MustParseAddr("2a02:6ea0:c035::11")}
	if !slices.Equal(addrs, want) {
		t.Fatalf("guard set = %v, want %v", addrs, want)
	}

	// The dashboard label keeps the IPv4 value; the IPv6 value must never
	// become the value resolvePublicIP returns.
	if got := resolvePublicIP(); got != "203.0.113.5" {
		t.Fatalf("warm resolvePublicIP = %q, want the IPv4 value", got)
	}
	if got := len(guard.all()); got != 1 {
		t.Fatalf("guard published %d times for one refresh window, want 1", got)
	}
}

// The setter replaces the whole set, so a failed refresh for one family must
// not erase the address that family taught the guard earlier.
func TestPublicIPRefreshKeepsKnownFamilyOnFailure(t *testing.T) {
	dir, cleanup := tempHome(t)
	defer cleanup()
	os.Unsetenv("URNETWORK_PUBLIC_IP")
	disableFile(t, dir, false)

	var phase int32
	guard := resetPublicIPCache(t,
		func() string {
			if atomic.LoadInt32(&phase) == 0 {
				return "203.0.113.5"
			}
			return "198.51.100.9"
		},
		func() string {
			if atomic.LoadInt32(&phase) == 0 {
				return "2a02:6ea0:c035::11"
			}
			return ""
		},
	)

	resolvePublicIP()
	guard.next(t)

	// Expire the cache and refresh with the IPv6 lookup failing.
	cachedIPMu.Lock()
	cachedIPTime = time.Time{}
	cachedIPMu.Unlock()
	atomic.StoreInt32(&phase, 1)
	resolvePublicIP()

	addrs := guard.next(t)
	want := []netip.Addr{netip.MustParseAddr("198.51.100.9"), netip.MustParseAddr("2a02:6ea0:c035::11")}
	if !slices.Equal(addrs, want) {
		t.Fatalf("guard set after the IPv6 lookup failed = %v, want %v", addrs, want)
	}
}

// A failed refresh still moves the attempt time, so a host without an IPv6
// route tries once per TTL instead of once per caller.
func TestPublicIPRefreshFailureWaitsForTTL(t *testing.T) {
	dir, cleanup := tempHome(t)
	defer cleanup()
	os.Unsetenv("URNETWORK_PUBLIC_IP")
	disableFile(t, dir, false)

	var fetches6 int32
	guard := resetPublicIPCache(t,
		func() string { return "" },
		func() string {
			atomic.AddInt32(&fetches6, 1)
			return ""
		},
	)

	resolvePublicIP()
	guard.next(t)
	for i := 0; i < 20; i++ {
		resolvePublicIP()
	}
	if got := atomic.LoadInt32(&fetches6); got != 1 {
		t.Fatalf("IPv6 lookup ran %d times while the cache was fresh, want 1", got)
	}
}

// The lookup must never block the mint/renewal caller.
func TestPublicIPRefreshDoesNotBlockCaller(t *testing.T) {
	dir, cleanup := tempHome(t)
	defer cleanup()
	os.Unsetenv("URNETWORK_PUBLIC_IP")
	disableFile(t, dir, false)

	release := make(chan struct{})
	guard := resetPublicIPCache(t,
		func() string { <-release; return "203.0.113.5" },
		func() string { <-release; return "2a02:6ea0:c035::11" },
	)

	done := make(chan string, 1)
	go func() { done <- resolvePublicIP() }()
	select {
	case got := <-done:
		if got != "" {
			t.Fatalf("resolvePublicIP = %q on a cold cache, want empty", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("resolvePublicIP blocked on the lookups")
	}
	close(release)
	guard.next(t)
}

// One refresh window issues one IPv6 lookup, however many callers observe it.
func TestPublicIPRefreshSharesOneIPv6Lookup(t *testing.T) {
	dir, cleanup := tempHome(t)
	defer cleanup()
	os.Unsetenv("URNETWORK_PUBLIC_IP")
	disableFile(t, dir, false)

	release := make(chan struct{})
	var fetches6 int32
	guard := resetPublicIPCache(t,
		func() string { return "203.0.113.5" },
		func() string {
			atomic.AddInt32(&fetches6, 1)
			<-release
			return "2a02:6ea0:c035::11"
		},
	)

	var wg sync.WaitGroup
	for i := 0; i < 25; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resolvePublicIP()
		}()
	}
	wg.Wait()
	close(release)
	guard.next(t)

	if got := atomic.LoadInt32(&fetches6); got != 1 {
		t.Fatalf("IPv6 lookup ran %d times for one refresh window, want 1", got)
	}
}

// The dashboard label is IPv4 only. An IPv6 that reaches the guard must not
// reshape the name operators read on the dashboard.
func TestProviderDescriptionKeepsIPv4LabelWhenIPv6Known(t *testing.T) {
	dir, cleanup := tempHome(t)
	defer cleanup()
	os.Unsetenv("URNETWORK_PUBLIC_IP")
	disableFile(t, dir, false)
	resetPublicIPCache(t,
		func() string { return "" },
		func() string { return "" },
	)

	cachedIPMu.Lock()
	cachedIP = "203.0.113.5"
	cachedIPv6 = "2a02:6ea0:c035::11"
	cachedIPTime = time.Now()
	cachedIPMu.Unlock()

	description := providerDescription("guard-node")
	if !strings.Contains(description, "guard-node @ 203.x.x.5") {
		t.Fatalf("description = %q, want the IPv4 dashboard label", description)
	}
	if strings.Contains(description, "2a02") || strings.Contains(description, "c035") {
		t.Fatalf("description = %q, the IPv6 value leaked into the dashboard label", description)
	}
}

// With no IPv4 the label falls back to the plain name, as today. The IPv6 is
// for the guard, not for the label.
func TestProviderDescriptionFallsBackWithoutIPv4(t *testing.T) {
	dir, cleanup := tempHome(t)
	defer cleanup()
	os.Unsetenv("URNETWORK_PUBLIC_IP")
	disableFile(t, dir, false)
	resetPublicIPCache(t,
		func() string { return "" },
		func() string { return "" },
	)

	cachedIPMu.Lock()
	cachedIP = ""
	cachedIPv6 = "2a02:6ea0:c035::11"
	cachedIPTime = time.Now()
	cachedIPMu.Unlock()

	description := providerDescription("guard-node")
	if !strings.HasPrefix(description, "guard-node [") {
		t.Fatalf("description = %q, want the plain name", description)
	}
	if strings.Contains(description, "2a02") || strings.Contains(description, "c035") {
		t.Fatalf("description = %q, the IPv6 value leaked into the dashboard label", description)
	}
}

// URNETWORK_PUBLIC_IP still wins as the label and as the operator's address.
// Docker sets it to the IPv4 address on every start, so the IPv6 lookup runs
// beside it and the guard receives both.
func TestResolvePublicIPEnvAddsDetectedIPv6(t *testing.T) {
	dir, cleanup := tempHome(t)
	defer cleanup()
	disableFile(t, dir, false)
	os.Setenv("URNETWORK_PUBLIC_IP", "203.0.113.5")
	defer os.Unsetenv("URNETWORK_PUBLIC_IP")

	var looked4 int32
	guard := resetPublicIPCache(t,
		func() string { atomic.AddInt32(&looked4, 1); return "198.51.100.1" },
		func() string { return "2a02:6ea0:c035::11" },
	)
	own := netip.MustParseAddr("203.0.113.5")
	both := []netip.Addr{own, netip.MustParseAddr("2a02:6ea0:c035::11")}

	if got := resolvePublicIP(); got != "203.0.113.5" {
		t.Fatalf("resolvePublicIP = %q, want the operator value", got)
	}
	if got := guard.next(t); !slices.Equal(got, []netip.Addr{own}) {
		t.Fatalf("first guard set = %v, want the operator value", got)
	}
	if got := guard.next(t); !slices.Equal(got, both) {
		t.Fatalf("guard set after the lookup = %v, want %v", got, both)
	}
	if got := resolvePublicIP(); got != "203.0.113.5" {
		t.Fatalf("resolvePublicIP = %q, want the operator value", got)
	}
	if got := guard.next(t); !slices.Equal(got, both) {
		t.Fatalf("guard set on a later call = %v, want %v", got, both)
	}
	if got := atomic.LoadInt32(&looked4); got != 0 {
		t.Fatalf("the IPv4 lookup ran %d times with URNETWORK_PUBLIC_IP set, want 0", got)
	}
}

// The disable file stops the lookup beside an override too.
func TestResolvePublicIPEnvWithDetectionDisabled(t *testing.T) {
	dir, cleanup := tempHome(t)
	defer cleanup()
	disableFile(t, dir, true)
	os.Setenv("URNETWORK_PUBLIC_IP", "203.0.113.5")
	defer os.Unsetenv("URNETWORK_PUBLIC_IP")

	var looked int32
	guard := resetPublicIPCache(t,
		func() string { atomic.AddInt32(&looked, 1); return "" },
		func() string { atomic.AddInt32(&looked, 1); return "2a02:6ea0:c035::11" },
	)

	resolvePublicIP()
	want := []netip.Addr{netip.MustParseAddr("203.0.113.5")}
	if got := guard.next(t); !slices.Equal(got, want) {
		t.Fatalf("guard set = %v, want %v", got, want)
	}
	cachedIPMu.Lock()
	refreshing := cachedIPRefresh
	cachedIPMu.Unlock()
	if refreshing || atomic.LoadInt32(&looked) != 0 {
		t.Fatalf("a lookup ran with autodetect disabled")
	}
}

// Turning lookups off must not make the guard forget an IPv6 address it
// already learned.
func TestResolvePublicIPEnvDisabledKeepsKnownIPv6(t *testing.T) {
	dir, cleanup := tempHome(t)
	defer cleanup()
	disableFile(t, dir, true)
	os.Setenv("URNETWORK_PUBLIC_IP", "203.0.113.5")
	defer os.Unsetenv("URNETWORK_PUBLIC_IP")

	guard := resetPublicIPCache(t,
		func() string { return "" },
		func() string { return "" },
	)
	cachedIPMu.Lock()
	cachedIPv6 = "2a02:6ea0:c035::11"
	cachedIPMu.Unlock()

	resolvePublicIP()
	want := []netip.Addr{netip.MustParseAddr("203.0.113.5"), netip.MustParseAddr("2a02:6ea0:c035::11")}
	if got := guard.next(t); !slices.Equal(got, want) {
		t.Fatalf("guard set = %v, want %v", got, want)
	}
}

// The disable file stops every lookup, both families.
func TestResolvePublicIPDisableSkipsLookups(t *testing.T) {
	dir, cleanup := tempHome(t)
	defer cleanup()
	os.Unsetenv("URNETWORK_PUBLIC_IP")
	disableFile(t, dir, true)

	var looked int32
	guard := resetPublicIPCache(t,
		func() string { atomic.AddInt32(&looked, 1); return "" },
		func() string { atomic.AddInt32(&looked, 1); return "" },
	)

	if got := resolvePublicIP(); got != "" {
		t.Fatalf("resolvePublicIP = %q with autodetect disabled, want empty", got)
	}
	if got := atomic.LoadInt32(&looked); got != 0 {
		t.Fatalf("lookups ran %d times with autodetect disabled, want 0", got)
	}
	if got := len(guard.all()); got != 0 {
		t.Fatalf("guard published %d times with autodetect disabled, want 0", got)
	}
}

// A host with no IPv6 must not repeat the line: an empty value logs nothing,
// and a value already reported is not reported again.
func TestLogObservedIPv6OnlyReportsNewValues(t *testing.T) {
	lastObservedIPv6Mu.Lock()
	oldLast := lastObservedIPv6
	lastObservedIPv6 = ""
	lastObservedIPv6Mu.Unlock()
	t.Cleanup(func() {
		lastObservedIPv6Mu.Lock()
		lastObservedIPv6 = oldLast
		lastObservedIPv6Mu.Unlock()
	})

	for i := 0; i < 3; i++ {
		if logObservedIPv6("") {
			t.Fatal("an empty IPv6 value was logged")
		}
	}
	if !logObservedIPv6("2a02:6ea0:c035::11") {
		t.Fatal("the first observed IPv6 value was not logged")
	}
	if logObservedIPv6("2a02:6ea0:c035::11") {
		t.Fatal("the same IPv6 value was logged twice")
	}
	if !logObservedIPv6("2001:db8::1") {
		t.Fatal("a changed IPv6 value was not logged")
	}
}

// An unparseable override must leave the guard set alone, as before.
func TestResolvePublicIPInvalidEnvLeavesGuardAlone(t *testing.T) {
	dir, cleanup := tempHome(t)
	defer cleanup()
	disableFile(t, dir, false)
	os.Setenv("URNETWORK_PUBLIC_IP", "auto")
	defer os.Unsetenv("URNETWORK_PUBLIC_IP")

	guard := resetPublicIPCache(t,
		func() string { return "" },
		func() string { return "" },
	)

	if got := resolvePublicIP(); got != "auto" {
		t.Fatalf("resolvePublicIP = %q, want the operator value verbatim", got)
	}
	// The background lookup publishes before it releases the lock that clears
	// cachedIPRefresh, so after this loop any publish has been recorded.
	for refreshing := true; refreshing; {
		runtime.Gosched()
		cachedIPMu.Lock()
		refreshing = cachedIPRefresh
		cachedIPMu.Unlock()
	}
	// The background lookup ends with a publish of an empty set, which the
	// guard setter ignores. No published set may hold an address.
	for _, addrs := range guard.all() {
		if len(addrs) != 0 {
			t.Fatalf("guard set %v published for an unparseable override, want none", addrs)
		}
	}
}

func TestParsePublicIPv6(t *testing.T) {
	cases := []struct{ body, want string }{
		{"2a02:6ea0:c035::11\n", "2a02:6ea0:c035::11"},
		{"  2001:db8::1  ", "2001:db8::1"},
		{"2A02:0:0:0:0:0:0:1", "2a02::1"},
		{"203.0.113.5", ""},
		{"not an address", ""},
		{"", ""},
	}
	for _, c := range cases {
		if got := parsePublicIPv6([]byte(c.body)); got != c.want {
			t.Errorf("parsePublicIPv6(%q) = %q, want %q", c.body, got, c.want)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (self roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return self(req)
}

func TestFetchPublicIPv6ReadsBody(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("2a02:6ea0:c035::11\n")),
		}, nil
	})}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if got := fetchPublicIPv6WithClient(ctx, client); got != "2a02:6ea0:c035::11" {
		t.Fatalf("fetchPublicIPv6WithClient = %q, want the IPv6 body", got)
	}
}

// The IPv6 lookup must never fall back to IPv4: an IPv4 answer is not an IPv6
// egress, and the guard already learns the IPv4 from the other lookup.
func TestFetchPublicIPv6DialsIPv6Only(t *testing.T) {
	var network, addr string
	transport := newPublicIPv6Transport(func(ctx context.Context, gotNetwork, gotAddr string) (net.Conn, error) {
		network, addr = gotNetwork, gotAddr
		return nil, errors.New("no IPv6 route")
	})
	client := &http.Client{Transport: transport, Timeout: 2 * time.Second}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if got := fetchPublicIPv6WithClient(ctx, client); got != "" {
		t.Fatalf("lookup without an IPv6 route = %q, want empty", got)
	}
	if network != "tcp6" {
		t.Fatalf("dial network = %q, want tcp6", network)
	}
	if addr != "ip.me:443" {
		t.Fatalf("dial address = %q, want ip.me:443", addr)
	}
}

// Each lookup builds its own transport, so a kept connection would never be
// reused or closed.
func TestPublicIPv6TransportKeepsNoIdleConnection(t *testing.T) {
	if !newPublicIPv6Transport(publicIPv6DialContext).DisableKeepAlives {
		t.Fatal("the single use lookup transport keeps connections alive")
	}
}
