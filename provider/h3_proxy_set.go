package main

import (
	"context"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urnetwork/connect"
)

// Which proxied identities get the fallback transports (see h3Mode).
//
//	off, direct, on   none
//	<N>               the N best proxies: graded before ungraded, then by grade
//	                  score, then by decayed earnings, then by key for a stable
//	                  order. The direct identity never consumes one of the N.
//	all               the ranked set up to the memory-based ceiling
//	auto              the N the memory controller currently allows (see
//	                  h3_auto.go): from none up to h3AutoMaxProxies
//
// A set of N is sticky. Once chosen it keeps its members while they remain
// candidates, and only vacancies are filled from the ranking, so grades drifting
// a little never reconnect a working identity. A change of setting, or of the
// candidate set, relaunches only the identities whose eligibility changed, and
// does so a few at a time (reconnect storms are the thing to avoid on a node
// that runs hundreds of identities).

// h3RelaunchInterval is the pause between relaunches when a change of setting
// moves many proxies at once.
const h3RelaunchInterval = 300 * time.Millisecond

type h3Ranking struct {
	cap  int
	auto bool
	all  bool
	keys map[string]bool
}

var (
	h3RankingValue atomic.Pointer[h3Ranking]

	h3RerankMutex sync.Mutex
	h3Candidates  []*connect.ProxySettings

	// h3LaunchEligible is, per running proxy identity, whether it was launched
	// with the fallback transports.
	h3LaunchMutex     sync.Mutex
	h3LaunchEligible  = map[string]bool{}
	h3ConfiguredSlots = map[*proxySlotUdp]string{}
)

// h3ProxyEligible reports whether a proxied identity gets the fallback transports
// under a setting. Candidates not yet ranked are not eligible.
func h3ProxyEligible(setting h3Setting, key string) bool {
	ranking := h3RankingValue.Load()
	if ranking == nil {
		return false
	}
	switch setting.Mode {
	case h3ModeAll:
		return ranking.all && ranking.keys[key]
	case h3ModeTop:
		return !ranking.auto && !ranking.all && ranking.cap == setting.Cap && ranking.keys[key]
	case h3ModeAuto:
		return ranking.auto && ranking.keys[key]
	}
	return false
}

// rankH3Proxies picks n proxies, keeping previous members that are still
// candidates and filling vacancies from the ranking.
func rankH3Proxies(n int, previous map[string]bool, candidates []*connect.ProxySettings, state *ProxyState) map[string]bool {
	out := map[string]bool{}
	if n <= 0 {
		return out
	}
	type candidate struct {
		key      string
		graded   bool
		score    float64
		earnings float64
		kept     bool
	}
	now := time.Now()
	ranked := make([]candidate, 0, len(candidates))
	for _, settings := range candidates {
		key := settings.Key()
		c := candidate{key: key, earnings: proxyEarningsScore(key, now), kept: previous[key]}
		if state != nil {
			if entry, ok := state.Proxies[key]; ok {
				c.score = entry.Score
				c.graded = entry.Graded
			}
		}
		ranked = append(ranked, c)
	}
	sort.Slice(ranked, func(i, j int) bool {
		a, b := ranked[i], ranked[j]
		if a.graded != b.graded {
			return a.graded
		}
		if a.score != b.score {
			return a.score > b.score
		}
		if a.earnings != b.earnings {
			return a.earnings > b.earnings
		}
		return a.key < b.key
	})
	// members that stay, best first, then vacancies
	for _, c := range ranked {
		if c.kept && len(out) < n {
			out[c.key] = true
		}
	}
	for _, c := range ranked {
		if len(out) >= n {
			break
		}
		out[c.key] = true
	}
	return out
}

func sameKeySet(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for key := range a {
		if !b[key] {
			return false
		}
	}
	return true
}

// noteH3Candidates records and re-ranks the proxies the provider runs.
func noteH3Candidates(candidates []*connect.ProxySettings) (h3Setting, bool) {
	h3RerankMutex.Lock()
	defer h3RerankMutex.Unlock()
	// Startup and reload can sort the caller's slice in place while a
	// pressure sweep or control change reads our ranking input.
	h3Candidates = slices.Clone(candidates)
	setting := resolveH3Mode(globalControlState, currentProxyResolution())
	return setting, rerankH3Locked(setting)
}

// rerankH3Locked recomputes the ranked set with h3RerankMutex held. Serialize
// control changes, proxy reload and pressure sweeps so stale reads cannot
// readmit a slot after the operator switches it off.
func rerankH3Locked(setting h3Setting) bool {
	auto := setting.Mode == h3ModeAuto
	all := setting.Mode == h3ModeAll
	if !setting.proxiesMayUseTransports() {
		return applyH3Ranking(nil)
	}
	var n int
	if auto {
		n = int(h3AutoTarget.Load())
	} else {
		n = h3AutoCapacity(h3AutoMemoryLimit())
		if !all {
			n = min(n, setting.Cap)
		}
	}
	previous := h3RankingValue.Load()
	var previousKeys map[string]bool
	if previous != nil {
		previousKeys = previous.keys
	}
	var state *ProxyState
	if n > 0 {
		state, _ = readProxyState()
	}
	keys := rankH3Proxies(n, previousKeys, h3Candidates, state)
	if previous != nil && previous.auto == auto && previous.all == all &&
		previous.cap == setting.Cap && sameKeySet(previous.keys, keys) {
		return false
	}
	return applyH3Ranking(&h3Ranking{cap: setting.Cap, auto: auto, all: all, keys: keys})
}

func applyH3Ranking(ranking *h3Ranking) bool {
	h3LaunchMutex.Lock()
	defer h3LaunchMutex.Unlock()
	previous := h3RankingValue.Swap(ranking)
	var keys map[string]bool
	if ranking != nil {
		keys = ranking.keys
	}
	// Close displaced carriers even when their identities are too busy to
	// restart. Revoke before widening so old relays cannot overlap the cap.
	for slot, key := range h3ConfiguredSlots {
		if !keys[key] {
			slot.setH3Selected(false)
		}
	}
	for slot, key := range h3ConfiguredSlots {
		if keys[key] {
			slot.setH3Selected(true)
		}
	}
	return previous != ranking
}

func configureH3Slot(setting h3Setting, key string, slot *proxySlotUdp) bool {
	h3LaunchMutex.Lock()
	defer h3LaunchMutex.Unlock()
	eligible := h3ProxyEligible(setting, key)
	h3LaunchEligible[key] = eligible
	if eligible && slot != nil {
		for previous, previousKey := range h3ConfiguredSlots {
			if previous != slot && previousKey == key {
				previous.setH3Selected(false)
				delete(h3ConfiguredSlots, previous)
			}
		}
		h3ConfiguredSlots[slot] = key
		slot.setH3Selected(true)
	}
	return eligible
}

func forgetH3Slot(slot *proxySlotUdp) {
	h3LaunchMutex.Lock()
	defer h3LaunchMutex.Unlock()
	delete(h3ConfiguredSlots, slot)
}

func h3ProxyModeCounts() (selected, ready int) {
	h3LaunchMutex.Lock()
	defer h3LaunchMutex.Unlock()
	if ranking := h3RankingValue.Load(); ranking != nil {
		selected = len(ranking.keys)
	}
	for slot := range h3ConfiguredSlots {
		if slot.h3Allowed() {
			ready++
		}
	}
	return
}

func forgetH3Launch(key string) {
	h3LaunchMutex.Lock()
	delete(h3LaunchEligible, key)
	h3LaunchMutex.Unlock()
}

// h3ProxiesToRelaunch is the running proxies whose launch eligibility differs
// from what the setting says now, sorted for a stable order.
func h3ProxiesToRelaunch(setting h3Setting) []string {
	// Compare with the ranking in force for this setting.
	h3LaunchMutex.Lock()
	launchedByKey := make(map[string]bool, len(h3LaunchEligible))
	for key, launched := range h3LaunchEligible {
		launchedByKey[key] = launched
	}
	h3LaunchMutex.Unlock()
	var keys []string
	for key, launched := range launchedByKey {
		if launched != h3ProxyEligible(setting, key) {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}

// h3RelaunchRetryInterval is how long a pass waits before retrying the proxies
// it left alone because they had clients.
const h3RelaunchRetryInterval = time.Minute

// h3RelaunchMaxPasses bounds the retries (an hour), so a proxy that always has
// a client is not chased forever; it picks the new setting up whenever it next
// restarts for any other reason.
const h3RelaunchMaxPasses = 60

// detachProxyForRelaunch stops one running proxy so the reload pass starts it
// again under the current setting. A proxy goroutine does not remove its own
// entry when it exits, only the reload's removal path does, so the entry is
// taken out here the same way (the proxy's state, ID and grade stay), and the
// launch generation lets the old goroutine unwind beside its replacement.
// It reports false when the proxy is not running.
func (r *ProxyReloader) detachProxyForRelaunch(key string) bool {
	r.cancelMapMu.Lock()
	cancel, running := r.cancelMap[key]
	if running {
		delete(r.cancelMap, key)
		delete(r.runningAuth, key)
	}
	r.cancelMapMu.Unlock()
	if !running {
		return false
	}
	cancel()
	return true
}

// proxyHasClients reports whether a proxy is serving clients right now.
func proxyHasClients(key string) bool {
	bw := connect.ProxyBandwidthByKey(key)
	return bw != nil && 0 < bw.Clients.Load()
}

// relaunchH3Proxies restarts, a few at a time, the proxies whose eligibility
// changed so they pick up the current setting. A proxy with clients is left
// alone and retried later: widening the transport set must never cut a live
// session. A newer setting ends this pass, because its own pass takes over.
func (r *ProxyReloader) relaunchH3Proxies(ctx context.Context, setting h3Setting) {
	for pass := 0; pass < h3RelaunchMaxPasses; pass++ {
		if resolveH3Mode(globalControlState, currentProxyResolution()) != setting {
			return
		}
		keys := h3ProxiesToRelaunch(setting)
		if len(keys) == 0 {
			return
		}
		if pass == 0 {
			tlog("[h3] %s: relaunching %d proxies whose transport set changed\n", setting, len(keys))
		}
		relaunched, busy := 0, 0
		for _, key := range keys {
			if proxyHasClients(key) {
				busy++
				continue
			}
			if r.detachProxyForRelaunch(key) {
				relaunched++
			}
			forgetH3Launch(key)
			select {
			case <-ctx.Done():
				return
			case <-time.After(h3RelaunchInterval):
			}
			if relaunched%8 == 0 {
				triggerProxyReload()
			}
		}
		if 0 < relaunched {
			triggerProxyReload()
		}
		if busy == 0 {
			return
		}
		tlog("[h3] %s: %d proxies have clients, retrying in %s\n", setting, busy, h3RelaunchRetryInterval)
		select {
		case <-ctx.Done():
			return
		case <-time.After(h3RelaunchRetryInterval):
		}
	}
}

func relaunchH3ProxiesNow(setting h3Setting) {
	if r := activeProxyReloader.Load(); r != nil {
		r.relaunchH3Proxies(r.parentCtx, setting)
	}
}
