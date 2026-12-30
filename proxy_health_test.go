package connect

import (
	"fmt"
	"testing"
	"time"
)

// resetProxyHealthForTest clears global registry state between tests.
func resetProxyHealthForTest() {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	proxyHealthByIndex = map[int]*proxyHealth{}
	proxyRetiredV6 = ProxyBandwidthFamily{}
	retiredTraffic = ProxyBandwidthTraffic{}
	proxyRecoverEvents, proxyLossEvents = 0, 0
	proxyBaselineSet = false
}

// TestProxyHealthRegistry_SameAddressDifferentKey proves the registry
// itself is ready for two proxies that share one gateway address (a
// shared-gateway provider like Decodo — the account, not the address,
// decides the backend IP) as long as their callers register/look up with
// distinct identity keys, not the bare address. Nothing in the codebase
// computes those distinct keys yet (that lands with the reload-engine
// phase), but this locks the registry's own behavior down so that phase
// can build on it with confidence.
func TestProxyHealthRegistry_SameAddressDifferentKey(t *testing.T) {
	ResetProxyHealthForTesting()

	const addr = "dc.decodo.com:10058"
	const keyA = addr + "\x1fsppmr4vcnj"
	const keyB = addr + "\x1fuser-sppmr4vcnj-country-us-city-metro"

	RegisterProxy(100, addr, keyA)
	RegisterProxyBandwidth(100)
	RegisterProxy(101, addr, keyB)
	RegisterProxyBandwidth(101)

	if got := ProxyHealthCount(); got != 2 {
		t.Fatalf("count = %d, want 2 — one same-address registration must not shadow the other", got)
	}
	if ProxyBandwidthByKey(keyA) == nil {
		t.Error("keyA bandwidth missing after both registered")
	}
	if ProxyBandwidthByKey(keyB) == nil {
		t.Error("keyB bandwidth missing after both registered")
	}
	health := ProxyHealthByKey()
	if _, ok := health[keyA]; !ok {
		t.Error("keyA missing from ProxyHealthByKey()")
	}
	if _, ok := health[keyB]; !ok {
		t.Error("keyB missing from ProxyHealthByKey()")
	}

	// Unregistering one must not remove the other's entry (this is exactly
	// the bug the old address-keyed delete-on-unregister had: it deleted
	// whichever *proxyHealth pointer proxyHealthByAddr[address] happened to
	// hold, which could be the SURVIVING proxy's entry, not the one being
	// unregistered).
	UnregisterProxy(100)
	if ProxyBandwidthByKey(keyA) != nil {
		t.Error("keyA should be gone after UnregisterProxy(100)")
	}
	if ProxyBandwidthByKey(keyB) == nil {
		t.Fatal("keyB was deleted by unregistering the OTHER same-address proxy — the exact collision this test guards against")
	}
}

// TestProxyBandwidthSnapshotByKey locks down the identity-keyed bandwidth
// snapshot the provider's earnings store ingests: two accounts sharing one
// gateway address must appear under their own identity keys (never collide,
// never collapse to the bare address), and an unauthenticated proxy keys by
// its bare address. Deterministic by construction — fixed keys, no map
// iteration order involved.
func TestProxyBandwidthSnapshotByKey(t *testing.T) {
	ResetProxyHealthForTesting()

	const addr = "dc.decodo.com:10058"
	const keyA = addr + "\x1fsppmr4vcnj"
	const keyB = addr + "\x1fuser-sppmr4vcnj-country-us-city-metro"
	const plainAddr = "192.0.2.10:1080"

	RegisterProxy(100, addr, keyA)
	RegisterProxyBandwidth(100)
	RegisterProxy(101, addr, keyB)
	RegisterProxyBandwidth(101)
	RegisterProxy(102, plainAddr, plainAddr)
	RegisterProxyBandwidth(102)

	bw := ProxyBandwidthSnapshotByKey()
	if len(bw) != 3 {
		t.Fatalf("snapshot size = %d, want 3 (two identities at one address must both appear)", len(bw))
	}
	if _, ok := bw[keyA]; !ok {
		t.Error("keyA missing from identity-keyed bandwidth snapshot")
	}
	if _, ok := bw[keyB]; !ok {
		t.Error("keyB missing from identity-keyed bandwidth snapshot")
	}
	if _, ok := bw[plainAddr]; !ok {
		t.Error("unauthenticated proxy missing from identity-keyed bandwidth snapshot")
	}
	if _, ok := bw[addr]; ok {
		t.Fatal("bare address must never appear as a key when the identities are credentialed")
	}
}

func TestProxyHealthRegisterAndMark(t *testing.T) {
	resetProxyHealthForTest()

	RegisterProxy(0, "1.1.1.1:1081", "1.1.1.1:1081")
	RegisterProxy(1, "2.2.2.2:1081", "2.2.2.2:1081")
	if got := ProxyHealthCount(); got != 2 {
		t.Fatalf("count = %d, want 2", got)
	}

	// idempotent: re-register keeps the entry
	RegisterProxy(0, "1.1.1.1:1081", "1.1.1.1:1081")
	if got := ProxyHealthCount(); got != 2 {
		t.Fatalf("count after re-register = %d, want 2", got)
	}

	markProxyUp(0)
	proxyHealthMu.Lock()
	up := proxyHealthByIndex[0].currentlyUp
	ever := proxyHealthByIndex[0].everUp
	proxyHealthMu.Unlock()
	if !up || !ever {
		t.Fatalf("after markProxyUp: currentlyUp=%v everUp=%v, want true,true", up, ever)
	}

	markProxyDown(0)
	proxyHealthMu.Lock()
	up = proxyHealthByIndex[0].currentlyUp
	ever = proxyHealthByIndex[0].everUp
	downStamped := !proxyHealthByIndex[0].downSince.IsZero()
	proxyHealthMu.Unlock()
	if up || !ever || !downStamped {
		t.Fatalf("after markProxyDown: up=%v ever=%v downStamped=%v, want false,true,true", up, ever, downStamped)
	}

	// mark on unknown index is a no-op (must not panic)
	markProxyUp(999)
	markProxyDown(999)
}

func TestProxyHealthSnapshot(t *testing.T) {
	resetProxyHealthForTest()
	RegisterProxy(2, "c:1", "c:1") // dead (never up)
	RegisterProxy(0, "a:1", "a:1") // will be up
	RegisterProxy(1, "b:1", "b:1") // will be degraded

	markProxyUp(0)
	markProxyUp(1)
	markProxyDown(1) // up then down -> degraded

	up, dead, degraded, _, connecting := ProxyHealthSnapshot()
	if up != 1 {
		t.Fatalf("up = %d, want 1", up)
	}
	if len(dead) != 0 {
		t.Fatalf("dead = %v, want [] (RegisterProxy sets connecting=true)", dead)
	}
	if len(degraded) != 1 || degraded[0] != "proxy[1] (b:1)" {
		t.Fatalf("degraded = %v, want [proxy[1] (b:1)]", degraded)
	}
	if len(connecting) != 1 || connecting[0] != "proxy[2] (c:1)" {
		t.Fatalf("connecting = %v, want [proxy[2] (c:1)]", connecting)
	}

	// snapshot must NOT advance the baseline: lastSeenUp stays false everywhere
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	for idx, h := range proxyHealthByIndex {
		if h.lastSeenUp {
			t.Fatalf("snapshot advanced baseline for idx %d", idx)
		}
	}
}

func TestProxyHealthHeartbeatTransitions(t *testing.T) {
	resetProxyHealthForTest()
	RegisterProxy(0, "a:1", "a:1")
	RegisterProxy(1, "b:1", "b:1") // becomes dead after up→down
	RegisterProxy(2, "c:1", "c:1") // connecting (RegisterProxy sets connecting=true)

	// First call establishes the baseline: no transitions, no dead (confirmDead=false).
	r := ProxyHealthHeartbeat(false)
	if len(r.Recovered) != 0 || len(r.NewlyDegraded) != 0 || len(r.NewlyDead) != 0 {
		t.Fatalf("first call should have no events, got %+v", r)
	}
	if r.LifetimeRecovered != 0 || r.LifetimeLost != 0 {
		t.Fatalf("first call lifetime counters should be 0, got %+v", r)
	}

	// Proxy 0 comes up: a transition, but a first connection is no recovery.
	markProxyUp(0)
	r = ProxyHealthHeartbeat(false)
	if len(r.Recovered) != 1 || r.Recovered[0].Index != 0 {
		t.Fatalf("Recovered = %+v, want [idx 0]", r.Recovered)
	}
	if r.LifetimeRecovered != 0 {
		t.Fatalf("LifetimeRecovered = %d, want 0", r.LifetimeRecovered)
	}

	// Proxy 1 comes up then drops -> NewlyDegraded=1, lifetime_lost=1.
	markProxyUp(1)
	r = ProxyHealthHeartbeat(false)
	markProxyDown(1)
	r = ProxyHealthHeartbeat(false)
	if len(r.NewlyDegraded) != 1 || r.NewlyDegraded[0].Index != 1 {
		t.Fatalf("NewlyDegraded = %+v, want [idx 1]", r.NewlyDegraded)
	}
	if r.LifetimeLost != 1 || r.LifetimeRecovered != 0 {
		t.Fatalf("lifetime = (rec %d, lost %d), want (0,1)", r.LifetimeRecovered, r.LifetimeLost)
	}

	// confirmDead=true: proxy 1 (was up, now down, everUp=true) is degraded, not dead.
	// proxy 2 (connecting, never up) is not dead either (still connecting).
	// No proxy matches the dead criteria (everUp=false, connecting=false).
	r = ProxyHealthHeartbeat(true)
	if len(r.NewlyDead) != 0 {
		t.Fatalf("NewlyDead = %+v, want [] (no dead proxies)", r.NewlyDead)
	}
	if len(r.Dead) != 0 {
		t.Fatalf("Dead = %+v, want []", r.Dead)
	}
}

func TestUnregisterProxy_RemovesFromRegistry(t *testing.T) {
	resetProxyHealthForTest()

	RegisterProxy(99, "1.2.3.4:1080", "1.2.3.4:1080")
	if ProxyHealthCount() != 1 {
		t.Fatal("expected 1 proxy registered")
	}

	UnregisterProxy(99)
	if got := ProxyHealthCount(); got != 0 {
		t.Fatalf("expected 0 proxies after unregister, got %d", got)
	}
}

func TestUnregisterProxy_NoopIfNotRegistered(t *testing.T) {
	resetProxyHealthForTest()

	// Must not panic
	UnregisterProxy(42)
}

func TestProxyHealthHeartbeatFlappingCountsTwice(t *testing.T) {
	resetProxyHealthForTest()
	RegisterProxy(0, "a:1", "a:1")
	ProxyHealthHeartbeat(false) // baseline

	markProxyUp(0)
	ProxyHealthHeartbeat(false) // recovered #1
	markProxyDown(0)
	ProxyHealthHeartbeat(false) // lost #1
	markProxyUp(0)
	r := ProxyHealthHeartbeat(false) // recovered #2

	if r.LifetimeRecovered != 1 || r.LifetimeLost != 1 {
		t.Fatalf("lifetime = (rec %d, lost %d), want (1,1)", r.LifetimeRecovered, r.LifetimeLost)
	}
}

func TestDegradedProxies_EmptyWhenAllUp(t *testing.T) {
	resetProxyHealthForTest()
	RegisterProxy(0, "a:1", "a:1")
	markProxyUp(0)

	dps := DegradedProxies()
	if len(dps) != 0 {
		t.Fatalf("DegradedProxies = %d, want 0 (all up)", len(dps))
	}
}

func TestDegradedProxies_IncludesDegradedOnly(t *testing.T) {
	resetProxyHealthForTest()
	RegisterProxy(0, "a:1", "a:1") // up
	RegisterProxy(1, "b:1", "b:1") // degraded
	RegisterProxy(2, "c:1", "c:1") // connecting (never up, never down)

	markProxyUp(0)
	markProxyUp(1)
	markProxyDown(1)

	dps := DegradedProxies()
	if len(dps) != 1 {
		t.Fatalf("DegradedProxies = %d, want 1", len(dps))
	}
	if dps[0].Address != "b:1" {
		t.Fatalf("degraded address = %q, want %q", dps[0].Address, "b:1")
	}
	if dps[0].DownFor <= 0 {
		t.Fatal("DownFor should be positive")
	}
}

func TestDegradedProxies_ExcludesConnectingAndDead(t *testing.T) {
	resetProxyHealthForTest()
	RegisterProxy(0, "a:1", "a:1") // connecting (never up)
	RegisterProxy(1, "b:1", "b:1") // dead (never up, connecting=false)

	// Set proxy 1 to dead: it was registered with connecting=true,
	// set connecting=false without ever marking up
	proxyHealthMu.Lock()
	if h, ok := proxyHealthByIndex[1]; ok {
		h.connecting = false
	}
	proxyHealthMu.Unlock()

	dps := DegradedProxies()
	if len(dps) != 0 {
		t.Fatalf("DegradedProxies = %d, want 0 (no everUp proxies)", len(dps))
	}
}

func TestDegradedProxies_BandwidthPopulated(t *testing.T) {
	resetProxyHealthForTest()
	RegisterProxy(0, "a:1", "a:1")
	markProxyUp(0)

	bw := RegisterProxyBandwidth(0)
	bw.TotalRx.Store(1000)
	bw.TotalTx.Store(2000)

	markProxyDown(0)

	dps := DegradedProxies()
	if len(dps) != 1 {
		t.Fatalf("DegradedProxies = %d, want 1", len(dps))
	}
	if dps[0].TotalRxBytes != 1000 {
		t.Fatalf("TotalRxBytes = %d, want 1000", dps[0].TotalRxBytes)
	}
	if dps[0].TotalTxBytes != 2000 {
		t.Fatalf("TotalTxBytes = %d, want 2000", dps[0].TotalTxBytes)
	}
}

func TestDegradedProxies_NilBandwidth(t *testing.T) {
	resetProxyHealthForTest()
	RegisterProxy(0, "a:1", "a:1")
	markProxyUp(0)
	markProxyDown(0)

	// Don't call RegisterProxyBandwidth — bw stays nil
	dps := DegradedProxies()
	if len(dps) != 1 {
		t.Fatalf("DegradedProxies = %d, want 1", len(dps))
	}
	if dps[0].TotalRxBytes != 0 || dps[0].TotalTxBytes != 0 {
		t.Fatalf("expected zero bandwidth when bw is nil, got rx=%d tx=%d",
			dps[0].TotalRxBytes, dps[0].TotalTxBytes)
	}
}

func TestDegradedProxies_DownSinceStamped(t *testing.T) {
	resetProxyHealthForTest()
	RegisterProxy(0, "a:1", "a:1")
	markProxyUp(0)
	markProxyDown(0)

	dps := DegradedProxies()
	if len(dps) != 1 {
		t.Fatalf("DegradedProxies = %d, want 1", len(dps))
	}
	if dps[0].DownFor <= 0 {
		t.Fatal("DownFor should be positive after markProxyDown")
	}
}

func TestDegradedProxies_NotSorted(t *testing.T) {
	resetProxyHealthForTest()
	RegisterProxy(0, "a:1", "a:1") // will be degraded last
	RegisterProxy(1, "b:1", "b:1") // will be degraded first

	markProxyUp(0)
	markProxyUp(1)
	markProxyDown(1)

	time.Sleep(time.Millisecond)

	markProxyDown(0)

	dps := DegradedProxies()
	if len(dps) != 2 {
		t.Fatalf("DegradedProxies = %d, want 2", len(dps))
	}
	// Should NOT be sorted — order is from map iteration
	// Just verify both addresses are present
	addrs := map[string]bool{}
	for _, d := range dps {
		addrs[d.Address] = true
	}
	if !addrs["a:1"] || !addrs["b:1"] {
		t.Fatal("both degraded addresses should be present")
	}
}

func TestIsDegraded_TrueWhenDegraded(t *testing.T) {
	resetProxyHealthForTest()
	RegisterProxy(10, "degraded:1", "degraded:1")
	markProxyUp(10)
	markProxyDown(10)

	if !IsDegraded("degraded:1") {
		t.Fatal("expected degraded:1 to be reported as degraded")
	}
}

func TestIsDegraded_FalseWhenCurrentlyUp(t *testing.T) {
	resetProxyHealthForTest()
	RegisterProxy(11, "up:1", "up:1")
	markProxyUp(11)

	if IsDegraded("up:1") {
		t.Fatal("expected up:1 (currentlyUp) to not be reported as degraded")
	}
}

func TestIsDegraded_FalseWhenUnregistered(t *testing.T) {
	resetProxyHealthForTest()

	if IsDegraded("nonexistent:1") {
		t.Fatal("expected an unregistered address to not be reported as degraded")
	}
}

func TestIsDegraded_FalseWhenRecoveredAfterDown(t *testing.T) {
	resetProxyHealthForTest()
	RegisterProxy(12, "recovered:1", "recovered:1")
	markProxyUp(12)
	markProxyDown(12)

	if !IsDegraded("recovered:1") {
		t.Fatal("expected recovered:1 to be degraded before recovery")
	}

	markProxyUp(12)
	if IsDegraded("recovered:1") {
		t.Fatal("expected recovered:1 to no longer be degraded after reconnecting")
	}
}

func TestIsDegraded_FalseWhileRespawnConnecting(t *testing.T) {
	// RegisterProxy reuses the
	// existing *proxyHealth struct for an index rather than resetting it, so
	// a freshly respawned instance inherits its predecessor's stale everUp/
	// downSince fields. Without the `connecting` check, IsDegraded would
	// report a brand-new instance as "degraded" before it had ever attempted
	// to connect — exactly the gap that let the reaper cancel a replacement
	// instance instead of the stuck one a decision was actually made about.
	resetProxyHealthForTest()
	RegisterProxy(13, "respawn:1", "respawn:1")
	markProxyUp(13)
	markProxyDown(13)

	if !IsDegraded("respawn:1") {
		t.Fatal("expected respawn:1 to be degraded before respawn")
	}

	// Simulate hot-reload tearing down and respawning a fresh instance at
	// the same index/address: RegisterProxy sets connecting=true and reuses
	// the struct, leaving everUp/downSince stale until the new instance
	// reports its own first transition.
	RegisterProxy(13, "respawn:1", "respawn:1")

	if IsDegraded("respawn:1") {
		t.Fatal("expected respawn:1 to not be degraded while the respawned instance is still connecting")
	}
}

func TestDegradedProxiesExcludesConnecting(t *testing.T) {
	resetProxyHealthForTest()
	RegisterProxy(20, "degraded-conn:1", "degraded-conn:1")
	markProxyUp(20)
	markProxyDown(20)

	found := false
	for _, e := range DegradedProxies() {
		if e.Index == 20 {
			found = true
		}
	}
	if !found {
		t.Fatal("expected index 20 to appear in DegradedProxies before respawn")
	}

	// Respawn at the same index: RegisterProxy sets connecting=true and reuses
	// the struct, so the stale everUp/downSince must not make it read degraded.
	RegisterProxy(20, "degraded-conn:1", "degraded-conn:1")
	for _, e := range DegradedProxies() {
		if e.Index == 20 {
			t.Fatal("expected index 20 to be excluded from DegradedProxies while connecting")
		}
	}
}

func TestProxyHealthByAddressReportsConnectingOnRespawn(t *testing.T) {
	resetProxyHealthForTest()
	RegisterProxy(21, "respawn-addr:2", "respawn-addr:2")
	markProxyUp(21)
	markProxyDown(21)

	status := ProxyHealthByKey()
	if s, ok := status["respawn-addr:2"]; !ok || s.Health == "connecting" || s.Health == "up" || s.Health == "dead" {
		t.Fatalf("expected a degraded tier before respawn, got %q", s.Health)
	}

	RegisterProxy(21, "respawn-addr:2", "respawn-addr:2")
	status = ProxyHealthByKey()
	if s, ok := status["respawn-addr:2"]; !ok || s.Health != "connecting" {
		t.Fatalf("expected connecting after respawn, got %q", s.Health)
	}
}

func TestProxyHealthByAddressUpWinsOverConnecting(t *testing.T) {
	resetProxyHealthForTest()
	RegisterProxy(22, "up-wins:3", "up-wins:3")
	markProxyUp(22)

	// Re-register while still up: connecting=true, but currentlyUp must win.
	RegisterProxy(22, "up-wins:3", "up-wins:3")
	status := ProxyHealthByKey()
	if s, ok := status["up-wins:3"]; !ok || s.Health != "up" {
		t.Fatalf("expected up to win over connecting, got %q", s.Health)
	}
}

func TestProxyHealthByAddress_Dead(t *testing.T) {
	resetProxyHealthForTest()
	RegisterProxy(30, "dead-addr:1", "dead-addr:1")

	// Force out of the connecting state without ever coming up, simulating
	// a proxy that gave up before its first successful connection.
	proxyHealthMu.Lock()
	proxyHealthByIndex[30].connecting = false
	proxyHealthMu.Unlock()

	status := ProxyHealthByKey()
	if s, ok := status["dead-addr:1"]; !ok || s.Health != "dead" {
		t.Fatalf("expected dead, got %q", s.Health)
	}
}

func TestProxyHealthByAddress_ConnectingFresh(t *testing.T) {
	resetProxyHealthForTest()
	RegisterProxy(31, "connecting-addr:1", "connecting-addr:1")

	// Freshly registered, never up, never down: should read as connecting
	// (unchanged behavior, but now reached via the switch statement).
	status := ProxyHealthByKey()
	if s, ok := status["connecting-addr:1"]; !ok || s.Health != "connecting" {
		t.Fatalf("expected connecting, got %q", s.Health)
	}
}

func TestProxyHealthByAddress_DegradedTier(t *testing.T) {
	resetProxyHealthForTest()
	RegisterProxy(32, "degraded-tier:1", "degraded-tier:1")
	markProxyUp(32)
	markProxyDown(32)

	// everUp branch must still be reachable after the if/else-if -> switch
	// conversion: not currentlyUp, not connecting, but everUp.
	status := ProxyHealthByKey()
	s, ok := status["degraded-tier:1"]
	if !ok {
		t.Fatal("expected an entry for degraded-tier:1")
	}
	if s.Health != "recently_offline" {
		t.Fatalf("expected recently_offline tier, got %q", s.Health)
	}
}

func TestProxyHealthByAddress_AllHealthStatesTogether(t *testing.T) {
	resetProxyHealthForTest()
	RegisterProxy(40, "up:1", "up:1")
	RegisterProxy(41, "connecting:1", "connecting:1")
	RegisterProxy(42, "degraded:1", "degraded:1")
	RegisterProxy(43, "dead:1", "dead:1")

	markProxyUp(40)

	markProxyUp(42)
	markProxyDown(42)

	proxyHealthMu.Lock()
	proxyHealthByIndex[43].connecting = false
	proxyHealthMu.Unlock()

	status := ProxyHealthByKey()
	want := map[string]string{
		"up:1":         "up",
		"connecting:1": "connecting",
		"degraded:1":   "recently_offline",
		"dead:1":       "dead",
	}
	for addr, expected := range want {
		s, ok := status[addr]
		if !ok {
			t.Fatalf("missing entry for %q", addr)
		}
		if s.Health != expected {
			t.Fatalf("health[%q] = %q, want %q", addr, s.Health, expected)
		}
	}
}

func TestDegradedProxies_MixedConnectingAndDegraded(t *testing.T) {
	resetProxyHealthForTest()

	// idx 50: genuinely degraded, no respawn involved.
	RegisterProxy(50, "genuine-degraded:1", "genuine-degraded:1")
	markProxyUp(50)
	markProxyDown(50)

	// idx 51: was degraded, then respawned at the same index/address -> must
	// be excluded despite the stale everUp/downSince it inherited.
	RegisterProxy(51, "respawned:1", "respawned:1")
	markProxyUp(51)
	markProxyDown(51)
	RegisterProxy(51, "respawned:1", "respawned:1")

	dps := DegradedProxies()
	if len(dps) != 1 {
		t.Fatalf("DegradedProxies = %d, want 1", len(dps))
	}
	if dps[0].Address != "genuine-degraded:1" {
		t.Fatalf("degraded address = %q, want %q", dps[0].Address, "genuine-degraded:1")
	}
}

func TestDegradedProxies_RespawnThenRedown(t *testing.T) {
	resetProxyHealthForTest()
	RegisterProxy(52, "respawn-redown:1", "respawn-redown:1")
	markProxyUp(52)
	markProxyDown(52)

	// Respawn: connecting=true, must be excluded.
	RegisterProxy(52, "respawn-redown:1", "respawn-redown:1")
	dps := DegradedProxies()
	if len(dps) != 0 {
		t.Fatalf("DegradedProxies = %d, want 0 while connecting", len(dps))
	}

	// The new instance reports its own up->down transition: connecting is
	// cleared by markProxyUp/markProxyDown, so it should now count again.
	markProxyUp(52)
	markProxyDown(52)
	dps = DegradedProxies()
	if len(dps) != 1 {
		t.Fatalf("DegradedProxies = %d, want 1 after the respawned instance reports its own down", len(dps))
	}
	if dps[0].Address != "respawn-redown:1" {
		t.Fatalf("degraded address = %q, want %q", dps[0].Address, "respawn-redown:1")
	}
}

func TestConnectingStateExpiresToDegraded(t *testing.T) {
	resetProxyHealthForTest()
	RegisterProxy(23, "stale-conn:1", "stale-conn:1")
	markProxyUp(23)
	markProxyDown(23)
	RegisterProxy(23, "stale-conn:1", "stale-conn:1")

	// Fresh connecting: reported as connecting, not degraded.
	if s, ok := ProxyHealthByKey()["stale-conn:1"]; !ok || s.Health != "connecting" {
		t.Fatalf("expected connecting while fresh, got %q", s.Health)
	}
	if IsDegraded("stale-conn:1") {
		t.Fatal("expected not degraded while connecting fresh")
	}

	// Backdate connectingSince past the stale threshold.
	proxyHealthMu.Lock()
	proxyHealthByIndex[23].connectingSince = time.Now().Add(-(connectingStaleAfter + time.Minute))
	proxyHealthMu.Unlock()

	// Stale connecting: falls back to a degraded tier.
	if s, ok := ProxyHealthByKey()["stale-conn:1"]; !ok || s.Health != "recently_offline" {
		t.Fatalf("expected recently_offline once connecting stale, got %q", s.Health)
	}
	if !IsDegraded("stale-conn:1") {
		t.Fatal("expected degraded once connecting stale")
	}
}

func TestDegradedProxiesIncludesStaleConnecting(t *testing.T) {
	resetProxyHealthForTest()
	RegisterProxy(24, "stale-conn:2", "stale-conn:2")
	markProxyUp(24)
	markProxyDown(24)
	RegisterProxy(24, "stale-conn:2", "stale-conn:2")

	if len(DegradedProxies()) != 0 {
		t.Fatal("expected no degraded entries while connecting fresh")
	}

	proxyHealthMu.Lock()
	proxyHealthByIndex[24].connectingSince = time.Now().Add(-(connectingStaleAfter + time.Minute))
	proxyHealthMu.Unlock()

	found := false
	for _, e := range DegradedProxies() {
		if e.Index == 24 {
			found = true
		}
	}
	if !found {
		t.Fatal("expected stale-connecting proxy to appear in DegradedProxies")
	}
}

func TestConnectingStateResetsOnUpAndDown(t *testing.T) {
	resetProxyHealthForTest()
	RegisterProxy(25, "reset-conn:3", "reset-conn:3")

	// Up clears connecting and connectingSince.
	markProxyUp(25)
	proxyHealthMu.Lock()
	h := proxyHealthByIndex[25]
	proxyHealthMu.Unlock()
	if h.connecting || !h.connectingSince.IsZero() {
		t.Fatal("expected connecting/connectingSince cleared after markProxyUp")
	}

	// Down also clears them.
	markProxyDown(25)
	proxyHealthMu.Lock()
	h = proxyHealthByIndex[25]
	proxyHealthMu.Unlock()
	if h.connecting || !h.connectingSince.IsZero() {
		t.Fatal("expected connecting/connectingSince cleared after markProxyDown")
	}
}

func TestNeverUpProxyReadsDeadAfterConnectingStale(t *testing.T) {
	resetProxyHealthForTest()
	RegisterProxy(60, "never-up:1", "never-up:1")

	// Fresh connecting: reads as connecting, not dead.
	if s, ok := ProxyHealthByKey()["never-up:1"]; !ok || s.Health != "connecting" {
		t.Fatalf("expected connecting while fresh, got %q", s.Health)
	}

	// Backdate connectingSince past the stale threshold. This is the behavior
	// #320 introduced: a never-up proxy whose connecting state goes stale falls
	// through to "dead" instead of reporting "connecting" forever. Whether that
	// is a regression depends on connectingStaleAfter vs deadConfirmDelay; this
	// test locks in the mechanical behavior only.
	proxyHealthMu.Lock()
	proxyHealthByIndex[60].connectingSince = time.Now().Add(-(connectingStaleAfter + time.Minute))
	proxyHealthMu.Unlock()

	if s, ok := ProxyHealthByKey()["never-up:1"]; !ok || s.Health != "dead" {
		t.Fatalf("expected dead once connecting stale, got %q", s.Health)
	}
}

func TestNewlyDeadFiresForNeverUpProxyAfterConnectingStale(t *testing.T) {
	resetProxyHealthForTest()
	RegisterProxy(61, "never-up-newly-dead:1", "never-up-newly-dead:1")

	// First heartbeat establishes the baseline; fresh connecting means no
	// NewlyDead yet.
	r := ProxyHealthHeartbeat(true)
	if len(r.NewlyDead) != 0 {
		t.Fatalf("expected no NewlyDead while connecting fresh, got %d", len(r.NewlyDead))
	}

	// Backdate past the stale threshold, then confirm dead: the never-up
	// proxy's stale connecting no longer shields it, so NewlyDead fires.
	proxyHealthMu.Lock()
	proxyHealthByIndex[61].connectingSince = time.Now().Add(-(connectingStaleAfter + time.Minute))
	proxyHealthMu.Unlock()

	r = ProxyHealthHeartbeat(true)
	if len(r.NewlyDead) != 1 {
		t.Fatalf("expected 1 NewlyDead event, got %d", len(r.NewlyDead))
	}
	if r.NewlyDead[0].Index != 61 {
		t.Fatalf("NewlyDead index = %d, want 61", r.NewlyDead[0].Index)
	}

	// deadLogged pins the event: a later heartbeat must not re-emit it.
	r = ProxyHealthHeartbeat(true)
	if len(r.NewlyDead) != 0 {
		t.Fatalf("expected no repeated NewlyDead event, got %+v", r.NewlyDead)
	}
}

func TestRespawnedEverUpProxyNotDegradedWhileConnecting(t *testing.T) {
	resetProxyHealthForTest()
	RegisterProxy(62, "respawn-everup:1", "respawn-everup:1")
	markProxyUp(62)
	markProxyDown(62)
	RegisterProxy(62, "respawn-everup:1", "respawn-everup:1")

	// Previously up, now respawning: the inherited everUp must not classify it
	// as degraded while its fresh connection attempt is still running.
	r := ProxyHealthHeartbeat(true)
	want := "proxy[62] (respawn-everup:1)"
	for _, e := range r.Degraded {
		if e == want {
			t.Fatalf("respawned proxy reported degraded while connecting: %q", e)
		}
	}
	for _, e := range r.Dead {
		if e == want {
			t.Fatalf("respawned proxy reported dead while connecting: %q", e)
		}
	}
	if r.Up != 0 {
		t.Fatalf("Up = %d, want 0", r.Up)
	}

	// Same precedence applies to the snapshot: it must list the proxy as
	// connecting, not dead or degraded.
	_, dead, degraded, _, connecting := ProxyHealthSnapshot()
	for _, e := range dead {
		if e == want {
			t.Fatalf("snapshot listed respawning proxy as dead: %q", e)
		}
	}
	for _, e := range degraded {
		if e == want {
			t.Fatalf("snapshot listed respawning proxy as degraded: %q", e)
		}
	}
	found := false
	for _, e := range connecting {
		if e == want {
			found = true
		}
	}
	if !found {
		t.Fatalf("snapshot did not list respawning proxy as connecting: %v", connecting)
	}
}

// TestConnectingStaleAfterIsOneHourlyPulseCycle pins the exact constant value
// this PR changed (15m -> 65m). connectingStaleAfter must keep matching the
// provider's deadConfirmDelay (provider/main.go) per the doc comment above the
// constant, so a silent regression back to 15m (or any other drift) fails loudly.
func TestConnectingStaleAfterIsOneHourlyPulseCycle(t *testing.T) {
	if connectingStaleAfter != 65*time.Minute {
		t.Fatalf("connectingStaleAfter = %v, want 65m", connectingStaleAfter)
	}
}

// TestConnectingRemainsActiveBeyondOldFifteenMinuteBound is a regression test
// for the behavior this PR restores: at 20 minutes old, a never-up proxy's
// connecting state would have gone stale under the previous 15-minute bound,
// but must stay "connecting" (not dead/degraded) under the current 65-minute
// bound, since it's still well within a single hourly retry pulse.
func TestConnectingRemainsActiveBeyondOldFifteenMinuteBound(t *testing.T) {
	resetProxyHealthForTest()
	RegisterProxy(70, "beyond-old-bound:1", "beyond-old-bound:1")

	proxyHealthMu.Lock()
	proxyHealthByIndex[70].connectingSince = time.Now().Add(-20 * time.Minute)
	proxyHealthMu.Unlock()

	if s, ok := ProxyHealthByKey()["beyond-old-bound:1"]; !ok || s.Health != "connecting" {
		t.Fatalf("expected connecting at 20m under the 65m bound, got %q", s.Health)
	}
	if IsDegraded("beyond-old-bound:1") {
		t.Fatal("expected not degraded at 20m under the 65m bound")
	}
	for _, e := range DegradedProxies() {
		if e.Index == 70 {
			t.Fatal("expected proxy not to appear in DegradedProxies at 20m under the 65m bound")
		}
	}
}

// TestConnectingActiveBoundary exercises connectingActive's strict "<" cutoff
// right at, just before, and just after connectingStaleAfter, so the boundary
// behavior around the new 65-minute value is locked in precisely.
func TestConnectingActiveBoundary(t *testing.T) {
	now := time.Now()

	justBefore := &proxyHealth{connecting: true, connectingSince: now.Add(-(connectingStaleAfter - time.Second))}
	if !justBefore.connectingActive(now) {
		t.Fatal("expected connectingActive true just before the connectingStaleAfter boundary")
	}

	atBoundary := &proxyHealth{connecting: true, connectingSince: now.Add(-connectingStaleAfter)}
	if atBoundary.connectingActive(now) {
		t.Fatal("expected connectingActive false exactly at the connectingStaleAfter boundary")
	}

	justAfter := &proxyHealth{connecting: true, connectingSince: now.Add(-(connectingStaleAfter + time.Second))}
	if justAfter.connectingActive(now) {
		t.Fatal("expected connectingActive false just after the connectingStaleAfter boundary")
	}
}

// TestConnectingActiveFalseWhenNotConnecting ensures connectingActive short-
// circuits on h.connecting regardless of how connectingSince is set.
func TestConnectingActiveFalseWhenNotConnecting(t *testing.T) {
	h := &proxyHealth{connecting: false, connectingSince: time.Now()}
	if h.connectingActive(time.Now()) {
		t.Fatal("expected connectingActive false when connecting is false, regardless of connectingSince")
	}
}

// TestConnectingActiveTrueWhenNeverStamped covers the never-stamped
// (zero-value connectingSince) fallback: pre-bound state or a bandwidth-only
// init via RegisterProxyBandwidth must not be retroactively treated as stale.
func TestConnectingActiveTrueWhenNeverStamped(t *testing.T) {
	h := &proxyHealth{connecting: true}
	if !h.connectingActive(time.Now()) {
		t.Fatal("expected connectingActive true when connectingSince has never been stamped")
	}
}

// ProxyBandwidthTotals feeds live throughput at 100ms, so it must sum the
// counters without the sorting and string formatting ProxyHealthSnapshot does.
func TestProxyBandwidthTotals(t *testing.T) {
	resetProxyHealthForTest()
	if b, tot := ProxyBandwidthTotals(); b != 0 || tot != 0 {
		t.Fatalf("empty registry = %d/%d, want 0/0", b, tot)
	}

	a := RegisterProxyBandwidth(1)
	a.BillableRx.Store(100)
	a.BillableTx.Store(50)
	a.TotalRx.Store(400)
	a.TotalTx.Store(200)
	b := RegisterProxyBandwidth(2)
	b.BillableRx.Store(1)
	b.TotalTx.Store(9)
	RegisterProxy(3, "10.0.0.3:1080", "10.0.0.3:1080")

	billable, total := ProxyBandwidthTotals()
	if billable != 151 || total != 609 {
		t.Fatalf("totals = %d billable / %d total, want 151 / 609", billable, total)
	}

	// Billable traffic is a subset of total: the two counters stay separate.
	if billable > total {
		t.Fatalf("billable %d exceeds total %d", billable, total)
	}
}

// ProxyBandwidthDirectionTotals sums each lane separately and stays equal to the
// sums reported by ProxyBandwidthTotals.
func TestProxyBandwidthDirectionTotals(t *testing.T) {
	resetProxyHealthForTest()
	if bRx, bTx, tRx, tTx := ProxyBandwidthDirectionTotals(); bRx != 0 || bTx != 0 || tRx != 0 || tTx != 0 {
		t.Fatalf("empty registry direction totals = %d/%d/%d/%d, want 0/0/0/0", bRx, bTx, tRx, tTx)
	}

	a := RegisterProxyBandwidth(1)
	a.BillableRx.Store(100)
	a.BillableTx.Store(50)
	a.TotalRx.Store(400)
	a.TotalTx.Store(200)
	b := RegisterProxyBandwidth(2)
	b.BillableRx.Store(1)
	b.BillableTx.Store(9)
	b.TotalRx.Store(900)
	b.TotalTx.Store(1800)
	RegisterProxy(3, "10.0.0.3:1080", "10.0.0.3:1080")

	bRx, bTx, tRx, tTx := ProxyBandwidthDirectionTotals()
	if bRx != 101 || bTx != 59 || tRx != 1300 || tTx != 2000 {
		t.Fatalf("direction totals = %d/%d/%d/%d, want 101/59/1300/2000", bRx, bTx, tRx, tTx)
	}

	// The lane sums equal the values ProxyBandwidthTotals reports.
	if billable, total := ProxyBandwidthTotals(); billable != bRx+bTx || total != tRx+tTx {
		t.Fatalf("sums = %d/%d, direction lanes = %d/%d", billable, total, bRx+bTx, tRx+tTx)
	}

	// Billable is a subset of total: each lane stays below its counterpart.
	if bRx > tRx {
		t.Fatalf("billable %d exceeds total %d", bRx, tRx)
	}
}

// A removed proxy drops its directional totals while the remaining ones stay,
// so the aggregate dips until the reader resets its window — readers must skip
// decreases rather than treat them as negative traffic.
func TestProxyBandwidthDirectionTotalsDropOnRemovedProxy(t *testing.T) {
	resetProxyHealthForTest()
	a := RegisterProxyBandwidth(1)
	a.BillableRx.Store(100)
	a.BillableTx.Store(50)
	a.TotalRx.Store(400)
	a.TotalTx.Store(200)

	bRx, bTx, tRx, tTx := ProxyBandwidthDirectionTotals()
	if bRx != 100 || bTx != 50 || tRx != 400 || tTx != 200 {
		t.Fatalf("direction totals = %d/%d/%d/%d, want 100/50/400/200", bRx, bTx, tRx, tTx)
	}

	UnregisterProxy(1)

	bRx, bTx, tRx, tTx = ProxyBandwidthDirectionTotals()
	if bRx != 0 || bTx != 0 || tRx != 0 || tTx != 0 {
		t.Fatalf("after removal direction totals = %d/%d/%d/%d, want 0/0/0/0", bRx, bTx, tRx, tTx)
	}
}

// A big node has thousands of proxies. Live throughput polls the totals ten
// times a second, so its cost has to stay far below the snapshot build it
// replaces.
func benchmarkRegistry(n int) {
	resetProxyHealthForTest()
	for i := 1; i <= n; i++ {
		addr := "10.0." + itoa(i/250) + "." + itoa(i%250) + ":1080"
		RegisterProxy(i, addr, addr)
		bw := RegisterProxyBandwidth(i)
		bw.BillableRx.Store(uint64(i))
		bw.TotalRx.Store(uint64(i) * 2)
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b [12]byte
	p := len(b)
	for i > 0 {
		p--
		b[p] = byte('0' + i%10)
		i /= 10
	}
	return string(b[p:])
}

func BenchmarkProxyBandwidthTotals5000(b *testing.B) {
	benchmarkRegistry(5000)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ProxyBandwidthTotals()
	}
}

func BenchmarkProxyHealthSnapshot5000(b *testing.B) {
	benchmarkRegistry(5000)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ProxyHealthSnapshot()
	}
}

func TestRetiredProxyLateTrafficIsTaken(t *testing.T) {
	ResetProxyHealthForTesting()
	t.Cleanup(ResetProxyHealthForTesting)
	RegisterProxy(123, "proxy", "proxy")
	bw := RegisterProxyBandwidth(123)
	bw.BillableRx.Add(3)
	bw.TotalRx.Add(5)
	UnregisterProxy(123)
	bw.BillableRx.Add(7)
	bw.TotalRx.Add(11)
	billable, moved := TakeProxyBandwidthDeltas()
	if billable != 10 || moved != 16 {
		t.Fatalf("late traffic = %d/%d, want 10/16", billable, moved)
	}
	billable, moved = TakeProxyBandwidthDeltas()
	if billable != 0 || moved != 0 {
		t.Fatalf("duplicate traffic = %d/%d", billable, moved)
	}
}

func TestRetiredProxyTrafficAfterFirstTake(t *testing.T) {
	for _, byKey := range []bool{false, true} {
		t.Run(fmt.Sprintf("byKey=%t", byKey), func(t *testing.T) {
			ResetProxyHealthForTesting()
			t.Cleanup(ResetProxyHealthForTesting)
			RegisterProxy(987654, "proxy", "proxy")
			bw := RegisterProxyBandwidth(987654)
			if byKey {
				UnregisterProxyByKey("proxy")
			} else {
				UnregisterProxy(987654)
			}
			TakeProxyBandwidthDeltas()
			bw.addTraffic(&bw.TotalRx, &bw.TotalRxV6, 11, false)
			if _, moved := TakeProxyBandwidthDeltas(); moved != 11 {
				t.Fatalf("moved = %d, want 11", moved)
			}
		})
	}
}

func TestRetiredProxyPartialTake(t *testing.T) {
	ResetProxyHealthForTesting()
	t.Cleanup(ResetProxyHealthForTesting)
	RegisterProxy(1, "proxy", "proxy")
	bw := RegisterProxyBandwidth(1)
	bw.BillableRx.Add(3)
	bw.TotalRx.Add(5)
	TakeProxyBandwidthDeltas()
	bw.BillableRx.Add(7)
	bw.TotalRx.Add(11)
	UnregisterProxy(1)
	if b, m := TakeProxyBandwidthDeltas(); b != 7 || m != 11 {
		t.Fatalf("retirement = %d/%d, want 7/11", b, m)
	}
	bw.BillableRx.Add(2)
	bw.TotalRx.Add(4)
	if b, m := TakeProxyBandwidthDeltas(); b != 2 || m != 4 {
		t.Fatalf("late = %d/%d, want 2/4", b, m)
	}
	if b, m := TakeProxyBandwidthDeltas(); b != 0 || m != 0 {
		t.Fatalf("duplicate = %d/%d", b, m)
	}
}

func TestRetiredProxyIdleEviction(t *testing.T) {
	ResetProxyHealthForTesting()
	t.Cleanup(ResetProxyHealthForTesting)
	RegisterProxy(1, "proxy", "proxy")
	bw := RegisterProxyBandwidth(1)
	UnregisterProxy(1)
	for i := 0; i < retiredProxyIdleTakes-1; i++ {
		TakeProxyBandwidthDeltas()
	}
	if len(proxyRetiredBandwidth) != 1 {
		t.Fatal("record evicted too early")
	}
	bw.TotalRx.Add(1)
	TakeProxyBandwidthDeltas()
	for i := 0; i < retiredProxyIdleTakes-1; i++ {
		TakeProxyBandwidthDeltas()
	}
	if len(proxyRetiredBandwidth) != 1 {
		t.Fatal("traffic did not reset idle window")
	}
	TakeProxyBandwidthDeltas()
	if len(proxyRetiredBandwidth) != 0 {
		t.Fatal("idle record not evicted")
	}
}

// The events count from process start, before the first heartbeat sets its
// baseline, include a flap inside one tick, and leave out the direct slot.
func TestProxyConnectionEventsCountStartupAndFlaps(t *testing.T) {
	ResetProxyHealthForTesting()
	t.Cleanup(ResetProxyHealthForTesting)
	RegisterProxy(0, "direct", "direct")
	RegisterProxy(1, "192.0.2.1:1080", "p1")
	markProxyUp(0)
	markProxyUp(1)
	ProxyHealthHeartbeat(false)
	markProxyDown(1)
	markProxyDown(1)
	markProxyUp(1)
	markProxyDown(0)
	if up, down := ProxyConnectionEvents(); up != 2 || down != 1 {
		t.Fatalf("events = %d/%d, want 2/1", up, down)
	}
}
