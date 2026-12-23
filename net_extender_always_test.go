package connect

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Always use extenders (ClientStrategy.SetAlwaysUseExtenders). Every test is
// deterministic: no sleeps decide a result, and no dial leaves the process.

func newTestAlwaysStrategy(t *testing.T) *ClientStrategy {
	t.Helper()
	settings := DefaultClientStrategySettings()
	ctx, cancel := context.WithCancel(context.Background())
	clientStrategy := NewClientStrategy(ctx, settings)
	t.Cleanup(func() {
		clientStrategy.Close()
		cancel()
	})
	return clientStrategy
}

func TestClientStrategyAlwaysUseExtendersDefaultsOffAndNotifies(t *testing.T) {
	clientStrategy := newTestAlwaysStrategy(t)
	if clientStrategy.AlwaysUseExtenders() {
		t.Fatal("always use extenders is on by default")
	}
	var onCount atomic.Int64
	unsubscribe := clientStrategy.addAlwaysUseExtendersListener(func() { onCount.Add(1) })

	clientStrategy.SetAlwaysUseExtenders(false)
	if onCount.Load() != 0 {
		t.Fatal("a listener ran with no change")
	}
	clientStrategy.SetAlwaysUseExtenders(true)
	clientStrategy.SetAlwaysUseExtenders(true)
	if !clientStrategy.AlwaysUseExtenders() || onCount.Load() != 1 {
		t.Fatalf("on=%v listener runs=%d, expected on and 1", clientStrategy.AlwaysUseExtenders(), onCount.Load())
	}
	clientStrategy.SetAlwaysUseExtenders(false)
	if clientStrategy.AlwaysUseExtenders() || onCount.Load() != 1 {
		t.Fatalf("on=%v listener runs=%d, expected off and no run on turning off", clientStrategy.AlwaysUseExtenders(), onCount.Load())
	}
	unsubscribe()
	unsubscribe()
	clientStrategy.SetAlwaysUseExtenders(true)
	if onCount.Load() != 1 {
		t.Fatal("a listener ran after it unsubscribed")
	}
}

func TestClientStrategyBareStrategyReadsOff(t *testing.T) {
	clientStrategy := &ClientStrategy{}
	if clientStrategy.AlwaysUseExtenders() {
		t.Fatal("a bare strategy reads on")
	}
	clientStrategy.SetAlwaysUseExtenders(true)
	clientStrategy.noteExtenderRoundFailed()
	if clientStrategy.AlwaysUseExtenders() {
		t.Fatal("a bare strategy turned on")
	}
}

// While on, an eval weighs its extender dialers alone.
func TestClientStrategyAlwaysUseExtendersDrawsOnlyExtenderDialers(t *testing.T) {
	clientStrategy := newTestAlwaysStrategy(t)
	settings := clientStrategy.settings
	extender := &clientDialer{
		minimumWeight:  settings.ExtenderMinimumWeight,
		priority:       100,
		extenderConfig: &ExtenderConfig{Ip: netip.MustParseAddr("192.0.2.40")},
		settings:       settings,
	}
	direct := &clientDialer{minimumWeight: 1, priority: 1, settings: settings}
	func() {
		clientStrategy.mutex.Lock()
		defer clientStrategy.mutex.Unlock()
		clientStrategy.dialers = map[*clientDialer]bool{extender: true, direct: true}
	}()

	weights := clientStrategy.dialerWeights()
	if _, ok := weights[direct]; !ok || len(weights) != 2 {
		t.Fatalf("off: %d dialers weighed, expected both", len(weights))
	}
	clientStrategy.SetAlwaysUseExtenders(true)
	weights = clientStrategy.dialerWeights()
	if _, ok := weights[direct]; ok || len(weights) != 1 {
		t.Fatalf("on: %d dialers weighed, expected the extender alone", len(weights))
	}
	if _, ok := weights[extender]; !ok {
		t.Fatal("on: the extender dialer is not weighed")
	}
	clientStrategy.SetAlwaysUseExtenders(false)
	if len(clientStrategy.dialerWeights()) != 2 {
		t.Fatal("off again: expected both dialers")
	}
}

// A complete round that reached no extender reads as unreachable, an extender's
// win clears it, and a direct win does not.
func TestClientStrategyExtenderUnreachableMonitor(t *testing.T) {
	clientStrategy := newTestAlwaysStrategy(t)
	monitor := clientStrategy.ExtenderUnreachableMonitor()
	extender := &clientDialer{extenderConfig: &ExtenderConfig{Ip: netip.MustParseAddr("192.0.2.41")}}
	direct := &clientDialer{}

	clientStrategy.noteExtenderRoundFailed()
	if monitor.Value() {
		t.Fatal("a failed round reads unreachable while the setting is off")
	}
	clientStrategy.SetAlwaysUseExtenders(true)
	clientStrategy.noteExtenderRoundFailed()
	if !monitor.Value() {
		t.Fatal("a failed round is not unreachable while on")
	}
	clientStrategy.noteExtenderReached(direct)
	if !monitor.Value() {
		t.Fatal("a direct win cleared unreachable")
	}
	clientStrategy.noteExtenderReached(extender)
	if monitor.Value() {
		t.Fatal("an extender win did not clear unreachable")
	}
	clientStrategy.noteExtenderRoundFailed()
	clientStrategy.SetAlwaysUseExtenders(false)
	if monitor.Value() {
		t.Fatal("turning the setting off did not clear unreachable")
	}
}

// With a strategy that names no extender for the carrier, an h3 mode waits
// while the setting is on and goes on when it turns off.
func TestPlatformTransportWaitH3ExtenderPath(t *testing.T) {
	clientStrategy := newTestAlwaysStrategy(t)
	transport := &PlatformTransport{clientStrategy: clientStrategy, log: NewNoopLogger()}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if waited, ok := transport.waitH3ExtenderPath(ctx, TransportModeH3); waited || !ok {
		t.Fatalf("off: waited=%v ok=%v, expected neither wait nor stop", waited, ok)
	}

	clientStrategy.SetAlwaysUseExtenders(true)
	type waitResult struct{ waited, ok bool }
	done := make(chan waitResult, 1)
	go func() {
		waited, ok := transport.waitH3ExtenderPath(ctx, TransportModeH3)
		done <- waitResult{waited, ok}
	}()
	// the worker is parked in the wait before the setting turns off
	for deadline := time.Now().Add(10 * time.Second); transport.h3ExtenderWaiters.Load() == 0; {
		if time.Now().After(deadline) {
			t.Fatal("the worker never entered the wait")
		}
		select {
		case result := <-done:
			t.Fatalf("returned %v while every dial goes through an extender", result)
		case <-time.After(time.Millisecond):
		}
	}
	clientStrategy.SetAlwaysUseExtenders(false)
	select {
	case result := <-done:
		if !result.waited || !result.ok {
			t.Fatalf("result %v, expected waited and ok", result)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the wait did not end when the setting turned off")
	}

	clientStrategy.SetAlwaysUseExtenders(true)
	cancelled, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	if _, ok := transport.waitH3ExtenderPath(cancelled, TransportModeH3); ok {
		t.Fatal("a cancelled context did not stop the wait")
	}
}

// While on, the hint is never read through a direct strategy: with no extender
// to carry it the read sends nothing from this host.
func TestGetExtenderHintAlwaysUseExtendersSendsNothingDirect(t *testing.T) {
	var requestCount atomic.Int64
	server := newFamilyHttptestServer(t, 4, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"continent_code":"EU","country_code":"fi","platform_coordinates":{"lat":37.5,"lon":-122}}`))
	}))
	defer server.Close()

	clientStrategy := newTestAlwaysStrategy(t)
	clientStrategy.SetAlwaysUseExtenders(true)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if result, err := GetExtenderHint(ctx, clientStrategy, server.URL); err == nil {
		t.Fatalf("read the hint %v with no extender", result)
	}
	if count := requestCount.Load(); count != 0 {
		t.Fatalf("%d requests reached the operator directly", count)
	}

	// off, the read goes direct as before
	clientStrategy.SetAlwaysUseExtenders(false)
	ctx2, cancel2 := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel2()
	result, err := GetExtenderHint(ctx2, clientStrategy, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	if result.CountryCode != "fi" || requestCount.Load() != 1 {
		t.Fatalf("off: country %q requests %d, expected fi and 1", result.CountryCode, requestCount.Load())
	}
}

// A connection that finished dialing after the setting turned on reads the same
// answer the wait reads, so it closes itself instead of staying on a direct
// path the strategy rules out.
func TestPlatformTransportH3DirectPathRuledOutFollowsTheSetting(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	clientStrategy := NewClientStrategy(ctx, DefaultClientStrategySettings())
	defer clientStrategy.Close()
	transport := &PlatformTransport{clientStrategy: clientStrategy, log: NewNoopLogger()}
	if transport.h3DirectPathRuledOut() {
		t.Fatal("ruled out while the setting is off")
	}
	clientStrategy.SetAlwaysUseExtenders(true)
	if !transport.h3DirectPathRuledOut() {
		t.Fatal("not ruled out while every dial goes through an extender")
	}
	clientStrategy.SetAlwaysUseExtenders(false)
	if transport.h3DirectPathRuledOut() {
		t.Fatal("still ruled out after the setting turned off")
	}
	// a failed round after the setting turned off publishes nothing
	clientStrategy.noteExtenderRoundFailed()
	if clientStrategy.ExtenderUnreachableMonitor().Value() {
		t.Fatal("a failed round published unreachable while the setting is off")
	}
	if (&PlatformTransport{}).h3DirectPathRuledOut() {
		t.Fatal("a transport with no strategy is ruled out")
	}
}

// Turning the setting on closes the direct connections an earlier request
// left pooled, so no direct connection to the platform outlives the change,
// and the next request goes through the extender on a connection of its own.
func TestClientStrategyAlwaysUseExtendersClosesThePooledDirectConnections(t *testing.T) {
	// the server's last state of each connection, by its client address
	var stateLock sync.Mutex
	connStates := map[string]http.ConnState{}
	stateChanged := NewMonitor()
	server := newFamilyHttptestUnstartedServer(t, 4, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{}`)
	}))
	server.Config.ConnState = func(conn net.Conn, state http.ConnState) {
		stateLock.Lock()
		defer stateLock.Unlock()
		connStates[conn.RemoteAddr().String()] = state
		stateChanged.NotifyAll()
	}
	server.Start()
	defer server.Close()
	serverAddr := server.Listener.Addr().String()

	// the local address of every direct connection the strategy dialed
	var directAddrs sync.Map
	var directDialCount atomic.Int64
	settings := DefaultClientStrategySettings()
	settings.Log = NewNoopLogger()
	settings.ConnectSettings.Log = NewNoopLogger()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	clientStrategy := NewClientStrategy(ctx, settings)
	defer clientStrategy.Close()
	dialDirect := func(ctx context.Context, network string, addr string) (net.Conn, error) {
		directDialCount.Add(1)
		conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err == nil {
			directAddrs.Store(conn.LocalAddr().String(), true)
		}
		return conn, err
	}
	for dialer := range clientStrategy.dialerWeights() {
		dialer.HttpClient().Transport.(*http.Transport).DialContext = dialDirect
		if dialer.plainHTTPTransport != nil {
			dialer.plainHTTPTransport.DialContext = dialDirect
		}
	}

	if _, err := HttpGetWithStrategyRaw(ctx, clientStrategy, server.URL+"/status", ""); err != nil {
		t.Fatal(err)
	}
	if directDialCount.Load() == 0 {
		t.Fatal("off: the request was served without a direct dial")
	}
	// the direct connections that served the request and stay pooled. Wait
	// until the server has recorded the idle transition, which happens after
	// the response is flushed.
	pooledAddrsSnapshot := func() ([]string, chan struct{}) {
		stateLock.Lock()
		defer stateLock.Unlock()
		update := stateChanged.NotifyChannel()
		addrs := []string{}
		directAddrs.Range(func(key any, _ any) bool {
			if addr := key.(string); connStates[addr] == http.StateIdle {
				addrs = append(addrs, addr)
			}
			return true
		})
		return addrs, update
	}
	var pooledAddrs []string
	poolDeadline := time.After(5 * time.Second)
	for {
		var update chan struct{}
		pooledAddrs, update = pooledAddrsSnapshot()
		if len(pooledAddrs) > 0 {
			break
		}
		select {
		case <-update:
		case <-poolDeadline:
			t.Fatal("off: the request left no direct connection pooled")
		}
	}

	// a stand-in extender whose plain dial reaches the same server
	var extenderDialCount atomic.Int64
	extenderDialer := &clientDialer{
		minimumWeight: settings.ExtenderMinimumWeight,
		priority:      100,
		lastErrorTime: time.Now(),
		extenderConfig: &ExtenderConfig{
			Ip:      netip.MustParseAddr("192.0.2.44"),
			Profile: ExtenderProfile{ConnectMode: ExtenderConnectModeTcpTls},
		},
		settings: settings,
	}
	extenderDial := func(ctx context.Context, network string, addr string) (net.Conn, error) {
		extenderDialCount.Add(1)
		return (&net.Dialer{}).DialContext(ctx, "tcp", serverAddr)
	}
	extenderDialer.HttpClient().Transport.(*http.Transport).DialContext = extenderDial
	if extenderDialer.plainHTTPTransport != nil {
		extenderDialer.plainHTTPTransport.DialContext = extenderDial
	}
	func() {
		clientStrategy.mutex.Lock()
		defer clientStrategy.mutex.Unlock()
		clientStrategy.dialers[extenderDialer] = true
	}()

	clientStrategy.SetAlwaysUseExtenders(true)
	for {
		openCount, update := func() (int, chan struct{}) {
			stateLock.Lock()
			defer stateLock.Unlock()
			update := stateChanged.NotifyChannel()
			openCount := 0
			for _, addr := range pooledAddrs {
				if connStates[addr] != http.StateClosed {
					openCount += 1
				}
			}
			return openCount, update
		}()
		if openCount == 0 {
			break
		}
		select {
		case <-update:
		case <-ctx.Done():
			t.Fatalf("on: %d of the %d pooled direct connections stayed open after every dial went through an extender", openCount, len(pooledAddrs))
		}
	}

	directDialCount.Store(0)
	if _, err := HttpGetWithStrategyRaw(ctx, clientStrategy, server.URL+"/status", ""); err != nil {
		t.Fatal(err)
	}
	if count := directDialCount.Load(); count != 0 {
		t.Fatalf("on: %d direct dials, expected none", count)
	}
	if extenderDialCount.Load() == 0 {
		t.Fatal("on: the request did not go through the extender")
	}
}
