package connect

// The dials that lookups leave behind when they end
// (net_http_doh_left_dials.go). The servers are at documentation addresses
// behind a synthetic dialer, and time is virtual, so every time is exact.

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// A connect time of a dial that goes on until it is ended.
const testDohNeverConnects = time.Duration(-1)

// The dialer of a cache, and the servers behind it, which answer every question
// at once.
type testDohLeftDialServers struct {
	stateLock sync.Mutex
	// of the dials that start from now on, in their order; the last one stays
	connectTimes []time.Duration
	startedCount int
	// the dials under way, by address
	addressDialCounts map[string]int
}

func newTestDohLeftDialServers(connectTimes ...time.Duration) *testDohLeftDialServers {
	return &testDohLeftDialServers{
		connectTimes:      connectTimes,
		addressDialCounts: map[string]int{},
	}
}

func (self *testDohLeftDialServers) connectIn(connectTimes ...time.Duration) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.connectTimes = connectTimes
}

// How many dials are under way to the server that has the most, and to all.
func (self *testDohLeftDialServers) dialCounts() (most int, all int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, count := range self.addressDialCounts {
		most = max(most, count)
		all += count
	}
	return
}

func (self *testDohLeftDialServers) dial(ctx context.Context, _ string, address string) (net.Conn, error) {
	connectTime := func() time.Duration {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.startedCount += 1
		self.addressDialCounts[address] += 1
		connectTime := self.connectTimes[0]
		if 1 < len(self.connectTimes) {
			self.connectTimes = self.connectTimes[1:]
		}
		return connectTime
	}()
	defer func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.addressDialCounts[address] -= 1
	}()
	var connected <-chan time.Time
	if connectTime != testDohNeverConnects {
		timer := time.NewTimer(connectTime)
		defer timer.Stop()
		connected = timer.C
	}
	select {
	case <-connected:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	conn, serverConn := net.Pipe()
	go func() {
		defer serverConn.Close()
		reader := bufio.NewReader(serverConn)
		for {
			request, err := http.ReadRequest(reader)
			if err != nil {
				return
			}
			recorder := httptest.NewRecorder()
			writeDohWire(recorder, request, []netip.Addr{netip.MustParseAddr("203.0.113.70")}, 300, false)
			response := recorder.Result()
			response.ContentLength = int64(recorder.Body.Len())
			if response.Write(serverConn) != nil {
				return
			}
		}
	}()
	return conn, nil
}

// A cache over the servers at serverCount addresses, each lookup of which asks
// all of them at once.
func (self *testDohLeftDialServers) cache(serverCount int, maxRequestCount int) *DohCache {
	dohUrls := []string{}
	for i := range serverCount {
		dohUrls = append(dohUrls, fmt.Sprintf("http://192.0.2.%d/dns-query", 71+i))
	}
	settings := DefaultDohSettings()
	settings.Log = NewNoopLogger()
	settings.DohServerStagger = 0
	settings.MaxConcurrentHttpRequests = maxRequestCount
	settings.RequestTimeout = time.Hour
	settings.DnsResolverSettings = &DnsResolverSettings{
		EnableRemoteDoh:      true,
		RemoteDohServersIpv4: testDohWireServers(dohUrls),
	}
	settings.DialContextSettings = &DialContextSettings{DialContext: self.dial}
	return NewDohCache(settings)
}

// One lookup under way.
type testDohLeftLookup struct {
	cancel    context.CancelFunc
	startTime time.Time
	done      chan struct{}
	answered  bool
	duration  time.Duration
}

func startTestDohLeftLookup(cache *DohCache, name string) *testDohLeftLookup {
	ctx, cancel := context.WithCancel(context.Background())
	lookup := &testDohLeftLookup{
		cancel:    cancel,
		startTime: time.Now(),
		done:      make(chan struct{}),
	}
	go func() {
		defer close(lookup.done)
		addrs, authoritative := cache.QueryResult(ctx, "A", name)
		lookup.answered = authoritative && len(addrs) == 1
		lookup.duration = time.Since(lookup.startTime)
	}()
	synctest.Wait()
	return lookup
}

func (self *testDohLeftLookup) end() {
	self.cancel()
	<-self.done
	synctest.Wait()
}

// Root cause: net/http goes on with the dial of a request that ended, so each
// lookup that ended while a server was still being dialed left one more dial to
// it, with its socket and its memory, up to the cap for each server. Two dials to
// each server go on, however many lookups end, and a lookup under way has its own
// beside them.
func TestDohLookupsThatEndLeaveFewDialsToEachServer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const serverCount = 3
		const leftDialCount = 2
		servers := newTestDohLeftDialServers(testDohNeverConnects)
		cache := servers.cache(serverCount, 8*serverCount)
		defer cache.Close()
		mostLeft, mostLive := 0, 0
		for index := range 12 {
			lookup := startTestDohLeftLookup(cache, fmt.Sprintf("page-%d.example", index))
			most, all := servers.dialCounts()
			mostLive = max(mostLive, most)
			if all < serverCount {
				t.Fatalf("lookup %d has %d dials under way, want one of its own to each of %d servers", index, all, serverCount)
			}
			lookup.end()
			most, _ = servers.dialCounts()
			mostLeft = max(mostLeft, most)
		}
		if mostLive != leftDialCount+1 {
			t.Errorf("during a lookup %d dials to one server were under way, want its own and %d more", mostLive, leftDialCount)
		}
		if mostLeft != leftDialCount {
			t.Errorf("the lookups that ended left %d dials to one server, want %d", mostLeft, leftDialCount)
		}
	})
}

// Root cause: the dials that ended lookups left behind counted toward the
// connections a server may have, so a lookup waited for them although a dial of
// its own connects. The connections stay within that count: of as many lookups as
// it allows, some wait for the dials that go on.
func TestDohLookupDoesNotWaitForDialsThatOthersLeft(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const maxRequestCount = 4
		servers := newTestDohLeftDialServers(testDohNeverConnects)
		cache := servers.cache(1, maxRequestCount)
		defer cache.Close()
		lookups := []*testDohLeftLookup{}
		for index := range maxRequestCount {
			lookups = append(lookups, startTestDohLeftLookup(cache, fmt.Sprintf("earlier-%d.example", index)))
		}
		for _, lookup := range lookups {
			lookup.end()
		}
		lookups = nil
		for index := range maxRequestCount {
			lookups = append(lookups, startTestDohLeftLookup(cache, fmt.Sprintf("next-%d.example", index)))
		}
		if most, _ := servers.dialCounts(); most != maxRequestCount {
			t.Errorf("%d dials to the server are under way, want the %d it may have", most, maxRequestCount)
		}
		for _, lookup := range lookups {
			lookup.end()
		}
		servers.connectIn(100 * time.Millisecond)
		lookup := startTestDohLeftLookup(cache, "page.example")
		time.Sleep(10 * time.Second)
		lookup.end()
		if !lookup.answered || lookup.duration != 100*time.Millisecond {
			t.Errorf("answered %t after %v, want after the 100ms its dial takes", lookup.answered, lookup.duration)
		}
	})
}

// Guard: where a connect takes longer than each lookup waits, the first dial goes
// on, and a later lookup has its answer over it.
func TestDohDialThatLookupsLeftServesALaterOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const connectTime = 3 * time.Second
		servers := newTestDohLeftDialServers(connectTime)
		cache := servers.cache(1, 8)
		defer cache.Close()
		startTime := time.Now()
		for index := range 5 {
			lookup := startTestDohLeftLookup(cache, fmt.Sprintf("earlier-%d.example", index))
			time.Sleep(500 * time.Millisecond)
			lookup.end()
		}
		lookup := startTestDohLeftLookup(cache, "page.example")
		time.Sleep(10 * time.Second)
		lookup.end()
		if elapsed := lookup.startTime.Add(lookup.duration).Sub(startTime); !lookup.answered || elapsed != connectTime {
			t.Errorf("answered %t %v after the first dial started, want at its end after %v", lookup.answered, elapsed, connectTime)
		}
	})
}

// Guard: the dials that started first go on, whatever the order in which their
// lookups end. The one that dialed first ends last here.
func TestDohDialThatStartedFirstGoesOnWhenItsLookupEndsLast(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const connectTime = 2 * time.Second
		servers := newTestDohLeftDialServers(connectTime, testDohNeverConnects)
		cache := servers.cache(1, 8)
		defer cache.Close()
		lookups := []*testDohLeftLookup{}
		for index := range 4 {
			lookups = append(lookups, startTestDohLeftLookup(cache, fmt.Sprintf("earlier-%d.example", index)))
		}
		time.Sleep(time.Second)
		for _, lookup := range slices.Backward(lookups) {
			lookup.end()
		}
		lookup := startTestDohLeftLookup(cache, "page.example")
		time.Sleep(10 * time.Second)
		lookup.end()
		if !lookup.answered || lookup.duration != connectTime-time.Second {
			t.Errorf("answered %t after %v, want over the first dial after %v", lookup.answered, lookup.duration, connectTime-time.Second)
		}
	})
}

// Guard: of the dials to one server, whatever the order in which their lookups
// end, the two that started first go on and the others end. A dial that ends gives
// its place back, and one that ended just as its lookup did takes none.
func TestDohDialsThatStartedFirstGoOnInEveryOrder(t *testing.T) {
	const dialCount = 4
	const leftDialCount = 2
	const address = "192.0.2.71:443"
	orderCount := 0
	var check func(order []int)
	check = func(order []int) {
		if len(order) < dialCount {
			for index := range dialCount {
				if !slices.Contains(order, index) {
					check(append(slices.Clone(order), index))
				}
			}
			return
		}
		orderCount += 1
		leftDials := &dohLeftDials{}
		// each round is over the places that the one before it gave back
		for round := range 2 {
			ended := leftDials.start(address, func() {
				t.Errorf("order %v round %d: a dial was ended after its end", order, round)
			})
			leftDials.end(ended)
			leftDials.leave(ended)
			dials := []*dohLeftDial{}
			canceled := make([]bool, dialCount)
			for index := range dialCount {
				dials = append(dials, leftDials.start(address, func() {
					canceled[index] = true
				}))
			}
			for _, index := range order {
				leftDials.leave(dials[index])
			}
			for index := range dialCount {
				if goesOn := index < leftDialCount; canceled[index] == goesOn {
					t.Errorf("order %v round %d: dial %d goes on %t, want %t", order, round, index, !canceled[index], goesOn)
				}
			}
			for _, index := range order {
				leftDials.end(dials[index])
			}
			if count := len(leftDials.addressDials); count != 0 {
				t.Errorf("order %v round %d: the dials of %d servers are kept after they ended", order, round, count)
			}
		}
	}
	check(nil)
	if orderCount != 24 {
		t.Errorf("%d orders, want 24", orderCount)
	}
}

// Guard: lookups that end take nothing from the others. One that goes on keeps
// the dial it waits for, though earlier and later ones end.
func TestDohLookupsThatEndLeaveTheOthersTheirDials(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		servers := newTestDohLeftDialServers(testDohNeverConnects, 2*time.Second, testDohNeverConnects)
		cache := servers.cache(1, 8)
		defer cache.Close()
		earlier := startTestDohLeftLookup(cache, "earlier.example")
		staying := startTestDohLeftLookup(cache, "staying.example")
		later := startTestDohLeftLookup(cache, "later.example")
		if servers.startedCount != 3 {
			t.Fatalf("%d dials started, want one for each of 3 questions", servers.startedCount)
		}
		time.Sleep(time.Second)
		for _, lookup := range []*testDohLeftLookup{earlier, later} {
			lookup.end()
		}
		time.Sleep(10 * time.Second)
		staying.end()
		if !staying.answered || staying.duration != 2*time.Second {
			t.Errorf("the lookup that went on was answered %t after %v, want after the 2s its dial takes", staying.answered, staying.duration)
		}
	})
}

func testDohWireServers(dohUrls []string) []DohServer {
	servers := []DohServer{}
	for _, dohUrl := range dohUrls {
		servers = append(servers, DohServer{Url: dohUrl, Format: DohFormatWire})
	}
	return servers
}

// A left dial that the bound ends is no failure of its path: it writes no dial
// line, which would also hide the next real failure for the log interval.
func TestDohEndedLeftDialIsNotReported(t *testing.T) {
	log := &testDohCountingLog{Logger: NewNoopLogger()}
	dial := wrapDohDial(log, dohPathHost, func(ctx context.Context, _ string, _ string) (net.Conn, error) {
		return nil, ctx.Err()
	})
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(errDohLeftDial)
	dial(ctx, "tcp", "192.0.2.71:443")
	if count := log.count.Load(); count != 0 {
		t.Errorf("%d lines for an ended left dial", count)
	}
	ended, end := context.WithCancel(context.Background())
	end()
	dial(ended, "tcp", "192.0.2.71:443")
	if count := log.count.Load(); count != 1 {
		t.Errorf("%d lines for a canceled dial, want 1", count)
	}
}

type testDohCountingLog struct {
	Logger
	count atomic.Int32
}

func (self *testDohCountingLog) Infof(string, ...any) {
	self.count.Add(1)
}
