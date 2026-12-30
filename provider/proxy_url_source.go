package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/urnetwork/connect"
	"golang.org/x/net/proxy"
)

// proxyURLMaxOverridePath returns ~/.urnetwork/proxy_url_max, a file an
// operator can write to cap the number of URL-sourced proxies at runtime.
func proxyURLMaxOverridePath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".urnetwork", "proxy_url_max"), nil
}

// resolveProxyURLMax checks the control-socket state first, then the legacy
// override file, then startupMax (the value from --proxy_url_max at process
// start). A missing, empty, or unparseable value at any layer falls through
// to the next.
func resolveProxyURLMax(startupMax int) int {
	if v, ok := globalControlState.get("proxy_url_max"); ok && v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return n
		}
	}

	path, err := proxyURLMaxOverridePath()
	if err != nil {
		return startupMax
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return startupMax
	}
	v := strings.TrimSpace(string(b))
	if v == "" {
		return startupMax
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return startupMax
	}
	return n
}

// resolveEffectiveProxyURLMax is the admit cap fetch cycles actually use:
// the configured ceiling, further limited by the AIMD-discovered target
// once the pool controller has established one. The target only constrains
// admission while self-heal is enabled; toggling self-heal off restores the
// configured ceiling immediately — a target discovered under transient
// pressure is not a durable truth about the box, and an operator who turns
// self-heal off has asked for stock behavior.
func resolveEffectiveProxyURLMax(startupMax int, selfHealEnabled bool) int {
	ceiling := resolveProxyURLMax(startupMax)
	if !resolveSelfHealEnabled(selfHealEnabled) {
		return ceiling
	}
	state, err := readProxyURLState()
	if err != nil || state.TargetPoolSize <= 0 {
		return ceiling
	}
	if ceiling == 0 || state.TargetPoolSize < ceiling {
		return state.TargetPoolSize
	}
	return ceiling
}

// proxyURLRefreshOverridePath returns ~/.urnetwork/proxy_url_refresh.
func proxyURLRefreshOverridePath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".urnetwork", "proxy_url_refresh"), nil
}

// resolveProxyURLRefresh checks the control-socket state first, then the
// legacy override file, then startupInterval.
func resolveProxyURLRefresh(startupInterval time.Duration) time.Duration {
	if v, ok := globalControlState.get("proxy_url_refresh"); ok && v != "" {
		if d, err := time.ParseDuration(v); err == nil && d >= 10*time.Second {
			return d
		}
	}

	path, err := proxyURLRefreshOverridePath()
	if err != nil {
		return startupInterval
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return startupInterval
	}
	v := strings.TrimSpace(string(b))
	if v == "" {
		return startupInterval
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 10*time.Second {
		return startupInterval
	}
	return d
}

// proxyCleanupScopeOverridePath returns ~/.urnetwork/proxy_dead_cleanup_scope.
func proxyCleanupScopeOverridePath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".urnetwork", "proxy_dead_cleanup_scope"), nil
}

// resolveProxyCleanupScope checks the control-socket state first, then the
// legacy override file, then startupScope.
func resolveProxyCleanupScope(startupScope string) string {
	if v, ok := globalControlState.get("proxy_dead_cleanup_scope"); ok && v != "" {
		return v
	}

	path, err := proxyCleanupScopeOverridePath()
	if err != nil {
		return startupScope
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return startupScope
	}
	v := strings.TrimSpace(string(b))
	if v == "" {
		return startupScope
	}
	return v
}

// proxyCleanupIntervalOverridePath returns ~/.urnetwork/proxy_dead_cleanup_interval.
func proxyCleanupIntervalOverridePath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".urnetwork", "proxy_dead_cleanup_interval"), nil
}

// resolveProxyCleanupInterval checks the control-socket state first, then
// the legacy override file, then startupInterval.
func resolveProxyCleanupInterval(startupInterval time.Duration) time.Duration {
	if v, ok := globalControlState.get("proxy_dead_cleanup_interval"); ok && v != "" {
		if d, err := time.ParseDuration(v); err == nil && d >= time.Minute {
			return d
		}
	}

	path, err := proxyCleanupIntervalOverridePath()
	if err != nil {
		return startupInterval
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return startupInterval
	}
	v := strings.TrimSpace(string(b))
	if v == "" {
		return startupInterval
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < time.Minute {
		return startupInterval
	}
	return d
}

// proxySelfHealOverridePath returns ~/.urnetwork/proxy_self_heal, a marker
// file for the `urnet-tools self-heal on|off` toggle. Absent means the
// startup default (off unless URNETWORK_SELF_HEAL=1); "on" enables;
// anything else disables. Follows the same pattern as fast_auth.
func proxySelfHealOverridePath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".urnetwork", "proxy_self_heal"), nil
}

// resolveSelfHealEnabled checks the control-socket state first, then the
// legacy override file, then startupEnabled (the value from
// URNETWORK_SELF_HEAL at process start). At either the socket or the file
// layer, "on" enables and any other non-empty value disables; a missing or
// empty value falls through to the next layer, and startupEnabled itself
// defaults to FALSE — self-heal is opt-in.
func resolveSelfHealEnabled(startupEnabled bool) bool {
	if v, ok := globalControlState.get("proxy_self_heal"); ok {
		return strings.EqualFold(v, "on")
	}

	path, err := proxySelfHealOverridePath()
	if err != nil {
		return startupEnabled
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return startupEnabled
	}
	v := strings.TrimSpace(string(b))
	if v == "" {
		return startupEnabled
	}
	return strings.EqualFold(v, "on")
}

// defaultAPIHost is the default target for the API reachability probe.
const defaultAPIHost = "api.bringyour.com"
const defaultAPIPort = 443

// removeDeadProxies removes the given proxies from whichever source they
// came from — a --proxy_file source, the internal config, or the URL
// cache — and triggers a hot-reload. addrsBySource groups proxy.state
// identity KEYS (address, or address+user for a credentialed proxy; see
// ProxySettings.Key()) by their Source tag ("file", "internal", or "url");
// unrecognized tags are ignored. File and internal removal match on the full
// identity so one account at a shared gateway is removed without the others;
// the URL cache is keyed by bare address, so it is cleared by the key's
// address part. Used by both the interactive `proxy remove-dead` command and
// the automatic scoped cleanup job, so removal logic only lives in one place.
// removeProxiesLocked applies removals across file, internal and URL stores.
// The caller must hold the proxy lock.
func removeProxiesLocked(state *ProxyState, addrsBySource map[string][]string) error {
	// Read first: a damaged internal config must fail before the file source
	// is edited.
	var proxyConfig *ProxyConfig
	if 0 < len(addrsBySource["internal"]) {
		var err error
		if proxyConfig, err = loadProxyConfigForEdit(); err != nil {
			return err
		}
	}

	if fileAddrs := addrsBySource["file"]; len(fileAddrs) > 0 {
		if state.Source == "" {
			tlog("[proxy] warning: %d proxies tagged source=file but no file source is configured; skipping\n", len(fileAddrs))
		} else if err := removeKeysFromFile(state.Source, fileAddrs); err != nil {
			return fmt.Errorf("could not update proxy file: %w", err)
		}
	}

	if internalAddrs := addrsBySource["internal"]; len(internalAddrs) > 0 {
		removeSet := map[string]bool{}
		for _, a := range internalAddrs {
			removeSet[a] = true
		}
		for proxyAddress, authKey := range proxyConfig.Servers {
			if removeSet[internalServerSettings(proxyConfig, proxyAddress, authKey).Key()] {
				delete(proxyConfig.Servers, proxyAddress)
			}
		}
		if err := saveProxyConfig(proxyConfig); err != nil {
			return fmt.Errorf("could not update proxy config: %w", err)
		}
	}

	if urlAddrs := addrsBySource["url"]; len(urlAddrs) > 0 {
		urlState, err := readProxyURLState()
		if err != nil {
			return fmt.Errorf("could not read proxy_url.json: %w", err)
		}
		// The URL cache is keyed by bare address; the names are identity keys.
		for _, k := range urlAddrs {
			addr, _ := connect.SplitProxyKey(k)
			delete(urlState.Cache, addr)
		}
		if err := writeProxyURLState(urlState); err != nil {
			return fmt.Errorf("could not write proxy_url.json: %w", err)
		}
	}
	return nil
}

// afterMatchRemovalHook runs inside the transaction once the matches are
// gone. Tests use it to run a competing writer at that exact point.
var afterMatchRemovalHook func()

// removeMatchingProxies is the transaction behind `proxy remove --match`. The
// proxy lock is held from the exclusion write through every removal, so a URL
// fetch cannot merge a matching address back between the two. The exclusion is
// written first: if the removal is interrupted, the pattern is already
// excluded and a rerun finishes the job. The matches are collected under the
// lock, so they reflect the stores as they are now rather than as the
// operator's preview saw them. The reload trigger is written after unlocking
// so the running provider can take the lock.
func removeMatchingProxies(pattern string) (int, error) {
	removed, err := removeMatchingProxiesLocked(pattern)
	if err != nil {
		return 0, err
	}
	if removed > 0 {
		triggerProxyReload()
	}
	return removed, nil
}

func removeMatchingProxiesLocked(pattern string) (int, error) {
	release, err := acquireProxyLockWithRetry()
	if err != nil {
		return 0, fmt.Errorf("could not acquire proxy lock: %w", err)
	}
	defer release()

	proxyConfig, err := loadProxyConfigForEdit()
	if err != nil {
		return 0, err
	}
	urlState, err := readProxyURLState()
	if err != nil {
		return 0, fmt.Errorf("could not read the exclude patterns, nothing removed: %w", err)
	}
	if addExcludePattern(urlState, pattern) {
		if err := writeProxyURLState(urlState); err != nil {
			return 0, fmt.Errorf("could not persist exclude pattern: %w", err)
		}
	}

	state, stateErr := readProxyState()
	if stateErr != nil {
		state = &ProxyState{}
	}
	addrsBySource, display := collectMatchingProxies(
		pattern, proxyConfig, state.Proxies, state.Source, urlState.Cache)
	if err := removeProxiesLocked(state, addrsBySource); err != nil {
		return 0, err
	}
	if afterMatchRemovalHook != nil {
		afterMatchRemovalHook()
	}
	return len(display), nil
}

// removeDeadProxies removes dead proxies across all sources under the proxy lock.
// The removed identities also leave proxy.state: one that is already gone from
// its source has no goroutine, and nothing else would drop its entry before the
// next reload — which never runs while the provider is stopped, and is skipped
// while proxy_url.json is unreadable.
func removeDeadProxies(state *ProxyState, addrsBySource map[string][]string) error {
	return removeProxiesAndReload(state, addrsBySource, true)
}

// shedProxiesFromSources takes proxies out of their sources like
// removeDeadProxies but keeps their proxy.state entries, because a shed proxy
// may come back with its ID and history.
func shedProxiesFromSources(state *ProxyState, addrsBySource map[string][]string) error {
	return removeProxiesAndReload(state, addrsBySource, false)
}

// forgetProxyStateEntries deletes removed identities from proxy.state and
// returns what it deleted. A file entry is only removed when there is a file
// source to remove it from. The caller holds the cross-process proxy lock,
// which also serializes the heartbeat's state write.
func forgetProxyStateEntries(fileSource string, addrsBySource map[string][]string) (map[string]ProxyEntry, error) {
	proxyStateMu.Lock()
	defer proxyStateMu.Unlock()
	state, err := readProxyState()
	if err != nil {
		return nil, err
	}
	forgotten := map[string]ProxyEntry{}
	for source, keys := range addrsBySource {
		switch {
		case source == "url" || source == "internal":
		case source == "file" && fileSource != "":
		default:
			continue
		}
		for _, key := range keys {
			if entry, ok := state.Proxies[key]; ok {
				forgotten[key] = entry
				delete(state.Proxies, key)
			}
		}
	}
	if len(forgotten) == 0 {
		return nil, nil
	}
	if err := writeProxyState(state); err != nil {
		return nil, err
	}
	return forgotten, nil
}

// restoreProxyStateEntries puts forgotten entries back, so that a removal the
// running provider was never told about can be run again. An entry a writer
// has put back in the meantime is left as that writer left it.
func restoreProxyStateEntries(entries map[string]ProxyEntry) error {
	if len(entries) == 0 {
		return nil
	}
	release, err := acquireProxyLockWithRetry()
	if err != nil {
		return fmt.Errorf("could not acquire proxy lock: %w", err)
	}
	defer release()
	proxyStateMu.Lock()
	defer proxyStateMu.Unlock()
	state, err := readProxyState()
	if err != nil {
		return err
	}
	if state.Proxies == nil {
		state.Proxies = map[string]ProxyEntry{}
	}
	for key, entry := range entries {
		if _, ok := state.Proxies[key]; !ok {
			state.Proxies[key] = entry
		}
	}
	return writeProxyState(state)
}

func notifyProxyReload() error {
	reloadPath, err := proxyReloadPath()
	if err != nil {
		return fmt.Errorf("could not determine reload path: %w", err)
	}
	return doWriteReloadTrigger(reloadPath)
}

func countProxyRemovalCandidates(bySource map[string][]string) int {
	count := 0
	for _, keys := range bySource {
		count += len(keys)
	}
	return count
}

// heldProxyAddresses projects held identity keys onto the address-keyed URL cache.
func heldProxyAddresses(held map[string]bool) map[string]bool {
	addresses := make(map[string]bool, len(held))
	for key := range held {
		address, _ := connect.SplitProxyKey(key)
		addresses[address] = true
	}
	return addresses
}

// removeProxiesAndReload filters protected identities out of addrsBySource
// before changing their sources.
func removeProxiesAndReload(state *ProxyState, addrsBySource map[string][]string, forget bool) error {
	release, err := acquireProxyLockWithRetry()
	if err != nil {
		return fmt.Errorf("could not acquire proxy lock: %w", err)
	}
	defer release()

	held, releaseHolds, err := lockProxyPlatformHolds()
	if err != nil {
		return fmt.Errorf("could not check platform holds: %w", err)
	}
	// The hold lock must be released before reload or recovery takes other locks.
	defer func() {
		if releaseHolds != nil {
			releaseHolds()
		}
	}()

	// Candidates may have been chosen before a hold was published. Filter
	// under the same lock the publisher uses, and keep it through removal.
	heldAddresses := heldProxyAddresses(held)
	for source, keys := range addrsBySource {
		addrsBySource[source] = slices.DeleteFunc(keys, func(key string) bool {
			if source == "url" {
				address, _ := connect.SplitProxyKey(key)
				return heldAddresses[address]
			}
			return held[key]
		})
	}
	if countProxyRemovalCandidates(addrsBySource) == 0 {
		return nil
	}

	if err := removeProxiesLocked(state, addrsBySource); err != nil {
		return err
	}
	var forgotten map[string]ProxyEntry
	if forget {
		if forgotten, err = forgetProxyStateEntries(state.Source, addrsBySource); err != nil {
			return fmt.Errorf("could not update proxy.state: %w", err)
		}
	} else {
		for _, key := range healthyKeys(addrsBySource["url"], connect.ProxyHealthByKey) {
			tlog("🧯 [proxy][pressure] shedding HEALTHY proxy %s (last resort, pool over target)\n", proxyKeyDisplay(key))
		}
		now := time.Now()
		for _, key := range addrsBySource["url"] {
			applyShedBackoff(key, now)
		}
	}

	releaseHolds()
	releaseHolds = nil

	// Release the lock before writing the reload trigger so the running
	// provider's reload() can acquire it. The deferred release is a no-op
	// (sync.Once idempotent guard in acquireProxyLockAt).
	release()
	if err := notifyProxyReload(); err != nil {
		// The running provider never heard about the removal. Put the
		// forgotten entries back, so running the command again finds them
		// and retries the whole removal.
		return errors.Join(err, restoreProxyStateEntries(forgotten))
	}
	return nil
}

// evictProxyURLAddress permanently removes address from the URL cache and
// records it in the persisted blacklist in the same write, so a future
// fetch (which is add-only by design) can never silently bring it back,
// even across process restarts. Triggers a hot-reload so the live fleet
// reflects the removal immediately. Used once a URL-sourced proxy has given
// up enough times (proxyURLGiveUpEvictAfterCycles) that retrying it is no
// longer worth an auth-rate-limiter slot.
func evictProxyURLAddress(address string) error {
	release, err := acquireProxyLockWithRetry()
	if err != nil {
		return fmt.Errorf("could not acquire proxy lock: %w", err)
	}
	defer release()

	held, releaseHolds, err := lockProxyPlatformHolds()
	if err != nil {
		return fmt.Errorf("could not check platform holds: %w", err)
	}
	defer func() {
		if releaseHolds != nil {
			releaseHolds()
		}
	}()
	if heldProxyAddresses(held)[address] {
		return fmt.Errorf("address has a client identity held by the platform")
	}

	state, err := readProxyURLState()
	if err != nil {
		return fmt.Errorf("could not read proxy_url.json: %w", err)
	}

	delete(state.Cache, address)
	if state.Blacklist == nil {
		state.Blacklist = map[string]time.Time{}
	}
	state.Blacklist[address] = time.Now().UTC()

	if err := writeProxyURLState(state); err != nil {
		return fmt.Errorf("could not write proxy_url.json: %w", err)
	}

	releaseHolds()
	releaseHolds = nil

	// Release the lock before the trigger (deferred release is idempotent).
	release()
	reloadPath, err := proxyReloadPath()
	if err != nil {
		return fmt.Errorf("could not determine reload path: %w", err)
	}
	return writeReloadTrigger(reloadPath)
}

// currentDesiredProxyAddresses returns every address currently desired by
// this provider: the primary source (file or internal config) merged with
// the URL cache. Used wherever "is this address still part of the fleet"
// needs to be independent of live health-registration state — a give-up'd
// proxy's goroutine unregisters immediately on exit, so it would otherwise
// look like it left the fleet for the entire wait window before its next
// requeue, even though it's still desired and will be relaunched.
func currentDesiredProxyAddresses() (map[string]bool, error) {
	state, err := readProxyState()
	if err != nil {
		return nil, fmt.Errorf("could not read proxy.state: %w", err)
	}

	var desired []*connect.ProxySettings
	if state.Source != "" {
		desired, err = readProxySettingsFromFile(state.Source)
		if err != nil {
			return nil, fmt.Errorf("could not read proxy file %s: %w", state.Source, err)
		}
	} else {
		desired, err = loadProxySettings()
		if err != nil {
			return nil, err
		}
	}

	addrs := make(map[string]bool, len(desired))
	for _, s := range desired {
		addrs[s.Address] = true
	}

	urlState, err := readProxyURLState()
	if err != nil {
		return nil, fmt.Errorf("could not read proxy_url.json: %w", err)
	}
	for addr := range urlState.Cache {
		addrs[addr] = true
	}

	return addrs, nil
}

// currentDesiredProxyIdentities is currentDesiredProxyAddresses' identity-
// keyed counterpart (ProxySettings.Key(): address, or address+user for a
// shared-gateway proxy). Used where a caller must distinguish between two
// accounts sharing one address — e.g. "was THIS SPECIFIC identity re-added
// while draining", where address-only precision would re-trigger a reload
// for the wrong identity's re-add. URL cache entries are included using
// their own address+credentials the same way mergeProxyURLCache builds them.
func currentDesiredProxyIdentities() (map[string]bool, error) {
	state, err := readProxyState()
	if err != nil {
		return nil, fmt.Errorf("could not read proxy.state: %w", err)
	}

	var desired []*connect.ProxySettings
	var nullLogins map[string]string
	if state.Source != "" {
		desired, err = readProxySettingsFromFile(state.Source)
		if err != nil {
			return nil, fmt.Errorf("could not read proxy file %s: %w", state.Source, err)
		}
	} else {
		desired, nullLogins, err = loadProxySettingsAndNullLogins()
		if err != nil {
			return nil, err
		}
	}

	keys := make(map[string]bool, len(desired))
	for _, s := range desired {
		keys[s.Key()] = true
	}
	for _, s := range internalStateProxies(state.Proxies) {
		if _, ok := nullLogins[s.Address]; ok {
			keys[s.Key()] = true // may still run with its earlier login
		}
	}

	urlState, err := readProxyURLState()
	if err != nil {
		return nil, fmt.Errorf("could not read proxy_url.json: %w", err)
	}
	for addr, entry := range urlState.Cache {
		settings := &connect.ProxySettings{Network: "tcp", Address: addr}
		if entry.User != "" || entry.Password != "" {
			settings.Auth = &proxy.Auth{User: entry.User, Password: entry.Password}
		}
		keys[settings.Key()] = true
	}

	return keys, nil
}

// desiredAddressesForHistoryPruning extends currentDesiredProxyIdentities
// with in-backoff identities: a self-heal shed deletes the address from the
// URL cache (unlike a give-up, which leaves it in place), so without this a
// shed proxy's history would get pruned before its backoff even elapses.
// The keep-set MUST be identity keys (ProxySettings.Key()): the failure
// history and proven-proxy stores this feeds are identity-keyed, and an
// address-only keep-set would drop every credentialed proxy's history on
// every prune.
func desiredAddressesForHistoryPruning() (map[string]bool, error) {
	keys, err := currentDesiredProxyIdentities()
	if err != nil {
		return nil, err
	}
	for k := range globalProxyFailureHistory.AddressesInBackoff(time.Now()) {
		keys[k] = true
	}
	return keys, nil
}

var fetchMu sync.Mutex

// fetchAndMergeProxyURLs fetches every configured source, merges newly
// discovered addresses into the persisted cache (add-only — existing entries
// are never removed here), and triggers a hot-reload if anything new was
// found. A fetch failure for one URL logs a warning and is skipped; it never
// clears already-cached entries from that source.
//
// Only one fetch cycle may run at a time — if an earlier cycle's probing
// phase outlasts the refresh interval, the next tick's call returns
// immediately rather than racing on the same file.
// readURLStateForMerge reads the persisted URL state for a merge cycle, or
// reports false when the file cannot be read. Callers must SKIP the cycle on
// false rather than substitute an empty state: an unreadable file is not an
// empty one, and merging against a fabricated empty state then writing it back
// wipes the cache, every grade, and the permanent blacklist.
func readURLStateForMerge() (*ProxyURLState, bool) {
	state, err := readProxyURLState()
	if err != nil {
		// Unparseable content is not a transient read error: skipping would
		// repeat forever (every other reader returns early too, so nothing ever
		// rewrites the file) and the URL pipeline would stay off. Keep the bad
		// file as evidence and start from an empty cache, as 32.7 did.
		if isProxyURLStateCorrupt(err) {
			dest, qerr := quarantineProxyURLState()
			if qerr == nil {
				importantLogf("[proxy][url] proxy_url.json is corrupt (%v); kept as %s and starting from an empty cache", err, dest)
				// The corrupt file cannot supply its configuration and nothing
				// else records it, so start from the last configuration seen:
				// an empty cache, but the sources, the permanent blacklist and
				// the exclude patterns survive into the next write.
				return rememberedURLStateConfig(), true
			}
			tlog("[proxy][url] warning: proxy_url.json is corrupt (%v) and could not be moved aside (%v), skipping this merge cycle\n", err, qerr)
			return nil, false
		}
		tlog("[proxy][url] warning: could not read proxy_url.json, skipping this merge cycle to protect the cache: %v\n", err)
		return nil, false
	}
	return state, true
}

// logURLCycleCancelled records a shutdown without reporting a source failure.
func logURLCycleCancelled(ctx context.Context, done, total int) {
	tlog("[proxy][url] fetch cycle cancelled after %d of %d sources: %v\n", done, total, context.Cause(ctx))
}

func fetchAndMergeProxyURLs(ctx context.Context, urls []string, maxTotal int, apiHost string, apiPort uint16) {
	if len(urls) == 0 {
		return
	}

	if !fetchMu.TryLock() {
		return
	}
	defer fetchMu.Unlock()

	// Fetching from the network can be slow; do it before taking the lock so
	// we don't hold it across HTTP requests. Only the read-modify-write of
	// proxy_url.json below needs to be serialized against removeDeadProxies.
	fetched := make([][]string, len(urls))
	// grades accumulates the stage-1 result per address so the merge loop
	// can persist score/failed alongside ProbeOK.
	grades := make(map[string]proxyURLGrade)
	// tierCounts breaks down this cycle's grades for the per-source log.
	tierCounts := map[string]int{}
	// countedGrade dedupes the breakdown by ADDRESS across sources: the same
	// address listed in two sources (bare + credentialed, or duplicated)
	// must count once, matching admittedByTier.
	countedGrade := map[string]bool{}
	probeCfg := resolveProxyTableProbeConfig()
	// The confirmation floor is a PAID-only concept. The admission gate and the
	// reaper must keep their exact dial profile, so zero it explicitly here
	// rather than relying on nobody setting the global key.
	probeCfg.MinConfirmDials = 0
	tlog("[proxy][url] stage-1 table probe config: %s\n", describeProxyTableProbeConfig(probeCfg))
	// Advance the rotation once per FETCH CYCLE (not once per source URL):
	// with N sources, the same address probed from two sources in one cycle
	// must be graded against the same block, and consecutive cycles must
	// walk the table one block at a time (finding M1).
	tableProbePassCounter.Add(1)

	// Probe ONLY addresses not already cached. A cached proxy already has a
	// grade; re-probing it every fetch cycle is redundant because most don't
	// change, and at aggressive refresh (5-15m) it turns the probe itself
	// into a suspicious traffic pattern through the same egress IPs. Quality
	// refresh of cached entries is the reaper's job (its stale sweep
	// re-probes once-good entries and now refreshes the stage-1 grade). The
	// cache snapshot is read once up front; the merge re-reads it under the
	// lock later, so any race just means a proxy gets probed once more.
	cached := cachedProxyAddresses(mustReadProxyURLState())
	// probed is LIVE across sources: an address listed in source A AND
	// source B must be table-probed ONCE per cycle, not once per source —
	// the same address circulating across free lists is the norm, and
	// re-probing it per source defeats the new-only filter's whole purpose
	// (finding MEDIUM #2). The first source to list an address probes it;
	// every later source skips it, and its grade comes from that one pass.
	probed := map[string]bool{}
	skippedCached := 0
	// What each source did this cycle, for the per-source lines and the headline.
	labels := urlSourceLabels(urls)
	perSource := make([]urlSourceStats, len(urls))
	for i := range perSource {
		perSource[i].Label = labels[i]
	}
	for i, url := range urls {
		if ctx.Err() != nil {
			logURLCycleCancelled(ctx, i, len(urls))
			break
		}
		// Say which source is being downloaded before the request: a slow or
		// large list otherwise looks like nothing is happening at all.
		tlog("[proxy][url] fetching %s ...\n", labels[i])
		fetchStart := time.Now()
		lines, err := fetchProxyURLLines(ctx, url)
		if err != nil {
			if ctx.Err() != nil {
				logURLCycleCancelled(ctx, i, len(urls))
				break
			}
			perSource[i].Failed = true
			label := labels[i]
			tlog("[proxy][url] fetch failed for %s: %v (skipping this cycle)\n", label, err)
			setProxyResolutionStatus(proxyResolutionFailed, fmt.Sprintf("%s: %v", label, err))
			warnProxySourceFailure(label, err.Error())
			continue
		}
		tlog("[proxy][url] downloaded %d line(s) from %s in %s\n", len(lines), labels[i], time.Since(fetchStart).Round(time.Millisecond))
		// Free public proxy lists are mostly dead entries. The staged probe
		// checks TCP reachability, SOCKS5 protocol compliance, API CONNECT
		// (stage 0), and — for survivors — a sampled table probe of real
		// destinations (stage 1), before anything ever enters the cache or
		// consumes an auth-rate-limiter slot. Only stage-1-qualified proxies
		// (score >= pass bar) are admitted.
		var probeLines []string
		skippedThisSource := 0
		for _, line := range lines {
			addr, _, _, ok := parseProxyURLLine(line)
			if !ok {
				continue
			}
			perSource[i].Lines++
			if cached[addr] || probed[addr] {
				skippedCached++
				skippedThisSource++
				continue
			}
			probed[addr] = true
			probeLines = append(probeLines, line)
		}
		perSource[i].Known = skippedThisSource
		lineGrades := probeAndGradeProxyURLLines(ctx, probeLines, apiHost, apiPort, probeCfg)
		// Count each NEW address once: dropped as dead, or graded but below the
		// bar. (A duplicate line within one source was skipped as known above.)
		for _, line := range probeLines {
			addr, _, _, _ := parseProxyURLLine(line)
			switch g, ok := lineGrades[addr]; {
			case !ok:
				perSource[i].Dead++
			case !g.Qualified:
				perSource[i].Rejected++
			}
		}
		var qualified, belowBar, socks5Only []string
		for _, line := range lines {
			addr, _, _, ok := parseProxyURLLine(line)
			if !ok {
				continue
			}
			g, ok := lineGrades[addr]
			if !ok {
				continue // probeDead: dropped entirely
			}
			grades[addr] = g
			countThisAddr := !countedGrade[addr]
			countedGrade[addr] = true
			switch {
			case g.Qualified:
				qualified = append(qualified, line)
				if g.Decidable {
					if countThisAddr {
						tierCounts[proxyGradeTier(g.Score)]++
					}
				} else {
					// Kill-switch-disabled or otherwise ungraded but admitted.
					if countThisAddr {
						tierCounts["ungraded"]++
					}
				}
			case g.Socks5Only:
				socks5Only = append(socks5Only, line)
				if countThisAddr {
					tierCounts["socks5-only"]++
				}
			default:
				belowBar = append(belowBar, line)
				if g.Decidable {
					if countThisAddr {
						tierCounts[proxyGradeTier(g.Score)]++
					}
				} else {
					// No verdict this cycle (cancelled/DNS-down): the entry
					// keeps its prior grade and is simply not admitted now.
					if countThisAddr {
						tierCounts["undecidable"]++
					}
				}
			}
		}
		// Qualified lines are cached with ProbeOK=true; below-bar and
		// socks5-only lines with ProbeOK=false so the background reaper can
		// retry them (they may have had a transient routing issue). The
		// auth-time gate re-checks the recorded score, so a below-bar entry
		// that the reaper later revives still cannot spend auth slots.
		fetched[i] = append(append(qualified, belowBar...), socks5Only...)
		// N3 must measure against the NEW lines actually probed, not the
		// fetched count: in the steady state every address is cached, so
		// all three buckets are empty on the healthiest possible cycle, and
		// gating on len(lines) fires a false "all unparseable or dead" on
		// every source (finding MEDIUM #1).
		if len(qualified) == 0 && len(belowBar) == 0 && len(socks5Only) == 0 && len(probeLines) > 0 && ctx.Err() == nil {
			// The fetch itself succeeded but every NEW line was unparseable
			// or dead — distinct from the fetch-failed case above (N3).
			// A cancelled probe reports lines dead during shutdown, not source failure.
			tlog("[proxy][url] %s: fetched %d lines, %d new, all unparseable or dead\n", labels[i], len(lines), len(probeLines))
			warnProxySourceFailure(labels[i], fmt.Sprintf("fetched %d lines, %d new, all unparseable or dead", len(lines), len(probeLines)))
		}
		tlog("[proxy][url] probed %s: %d/%d new qualified (%d cached, skipped), %d below-bar, %d socks5-only\n",
			labels[i], len(qualified), len(probeLines), skippedThisSource, len(belowBar), len(socks5Only))
		// A cancel that landed while this source was read or probed ends the
		// cycle here and says why. Without this check the last source would end
		// the loop with no cancellation line. The results above are still merged.
		if ctx.Err() != nil {
			logURLCycleCancelled(ctx, i+1, len(urls))
			break
		}
	}
	if skippedCached > 0 {
		// Cached-skip is the main efficiency change of this PR; the
		// operator should see how many addresses were skipped — grade
		// refresh is the reaper's job. One AGGREGATE line
		// after the loop: the counter is cumulative across sources, so
		// logging it inside the loop would read as per-source figures
		// (finding LOW).
		tlog("[proxy][url] skipped %d already-cached addresses this cycle (grade refresh is the reaper's job)\n", skippedCached)
	}

	release, err := acquireProxyLock()
	if err != nil {
		tlog("[proxy][url] warning: could not acquire proxy lock: %v\n", err)
		return
	}
	defer release()

	state, ok := readURLStateForMerge()
	if !ok {
		// Skipping the cycle is deliberate. Continuing with an empty state and
		// writing it back would destroy every cached entry not re-listed this
		// cycle, every persisted Score/Graded/LastProbe, and the entire
		// Blacklist map, which a fetch never repopulates (it is add-only by
		// design). That silently undoes permanent evictions and loses every
		// grade earned so far, all because of one transient read error. A
		// failed merge is recoverable; a wiped cache is not. Matches
		// removeDeadProxies, which hard-returns the same way.
		return
	}

	totalAdded := 0
	dirty := false

	// Best-overall admission: pool every candidate across ALL sources, rank
	// by tier (A first), and merge in that order. The cache fills with the
	// highest-tier proxies first; lower tiers fill only remaining slots.
	// This is the A→B→C→D funnel — we add the best, not the first.
	rankAddr := func(addr string) int {
		if g, ok := grades[addr]; ok {
			return rankFromGrade(g)
		}
		return -1
	}
	gradeFor := func(addr string) (proxyURLGrade, bool) {
		g, ok := grades[addr]
		return g, ok
	}
	cands := collectRankedCandidates(fetched, grades)
	admittedByTier := map[string]int{}
	var admittedLines []string
	for _, c := range cands {
		admittedLines = append(admittedLines, c.line)
	}
	// apiOKCount is 0 because gradeFor decides ProbeOK for every candidate
	// (each admitted line has a grade): the pool is ordered by tier RANK,
	// not by Qualified, so the positional fallback (ProbeOK = i < apiOKCount)
	// would be wrong if a candidate ever reached the merge without a grade —
	// a kill-switch-disabled admission (Qualified=true, Decidable=false)
	// ranks last while a decidable F ranks first.
	existingBefore := cachedProxyAddresses(state)
	added := mergeProxyURLEntries(state, admittedLines, 0, maxTotal, rankAddr, gradeFor)
	totalAdded += added
	// admittedByTier counts what actually entered the cache this cycle, per
	// letter grade. The same address can appear in multiple sources' fetched
	// lists (bare + credentialed, or listed twice), so count each address
	// ONCE — the merge itself dedupes (existing addresses are skipped), and
	// the counters must match the cache, not the pooled line count.
	countedTier := map[string]bool{}
	for _, c := range cands {
		if countedTier[c.address] {
			continue
		}
		if _, exists := state.Cache[c.address]; exists && c.grade.Qualified {
			countedTier[c.address] = true
			if c.grade.Decidable {
				admittedByTier[proxyGradeTier(c.grade.Score)]++
			} else {
				// Kill-switch-disabled or otherwise ungraded but admitted:
				// count into the "ungraded" bucket so the important marker
				// still fires when stage-1 is off — that is exactly when an
				// operator debugging admission most needs the record
				// (finding LOW).
				admittedByTier["ungraded"]++
			}
		}
	}
	if len(admittedByTier) > 0 {
		parts := make([]string, 0, len(admittedByTier))
		for _, tier := range []string{"A", "B", "C", "D", "F", "ungraded"} {
			if n := admittedByTier[tier]; n > 0 {
				parts = append(parts, fmt.Sprintf("%s=%d", tier, n))
			}
		}
		importantLogf("[proxy][url] admitted by tier: %s (cap %d, total cached %d)\n",
			strings.Join(parts, " "), maxTotal, len(state.Cache))
	}

	markedAPI := 0
	markedSocks5 := 0
	// Dedupe by address so a cross-source duplicate is persisted and counted
	// once — the counters reflect distinct cached addresses, not pooled
	// lines.
	seen := map[string]bool{}
	for _, c := range cands {
		if seen[c.address] {
			continue
		}
		seen[c.address] = true
		addr := c.address
		if entry, exists := state.Cache[addr]; exists {
			entry.LastProbe = time.Now()
			// Persist the stage-1 grade alongside ProbeOK so the
			// auth-time gate and fleet grading can consume it.
			//
			// Graded is set ONLY for a genuine stage-1 verdict
			// (g.Decidable). A socks5-only line never reached stage 1,
			// and a pass that could not ask anything (cancelled context,
			// resolver outage) produced no evidence — persisting either
			// as "graded, score 0.0" would convict a proxy the probe
			// never actually tested (findings C1 and C2). Such entries
			// keep their prior grade (or the ungraded state).
			if g, ok := grades[addr]; ok {
				applyProxyGradeToEntry(&entry, g, time.Now())
			}
			if c.grade.Qualified {
				entry.ProbeOK = true
				entry.ProbeFails = 0
				markedAPI++
			} else {
				entry.ProbeOK = false
				markedSocks5++
			}
			state.Cache[addr] = entry
			dirty = true
		}
	}
	if markedSocks5 > 0 || markedAPI > 0 {
		tlog("[proxy][url] %d qualified entries saved, %d below-bar/socks5-only entries marked for reaper\n", markedAPI, markedSocks5)
	}

	// Attribute each newly cached address to the first source that listed it:
	// qualified ones were added to the pool, the rest are held for the reaper.
	attributed := map[string]bool{}
	for i, lines := range fetched {
		for _, line := range lines {
			addr, _, _, ok := parseProxyURLLine(line)
			if !ok || existingBefore[addr] || attributed[addr] {
				continue
			}
			entry, in := state.Cache[addr]
			if !in {
				continue
			}
			attributed[addr] = true
			if entry.ProbeOK {
				perSource[i].Added++
			} else {
				perSource[i].Held++
			}
		}
	}

	// One line per source, then the cycle headline. The headline is printed
	// before the early return below so a cycle where every address was already
	// known, or every source failed, says so too: those are the cycles the
	// detail lines used to bury.
	cycle := urlCycleStats{Sources: len(urls), PoolCached: len(state.Cache)}
	for _, ps := range perSource {
		importantLogf("%s\n", ps)
		if ps.Failed {
			cycle.Failed++
			continue
		}
		cycle.Admitted += ps.Added
		cycle.Held += ps.Held
		cycle.AlreadyKnown += ps.Known
		cycle.Rejected += ps.Rejected + ps.Dead
	}
	for _, entry := range state.Cache {
		if entry.ProbeOK {
			cycle.PoolQualified++
		}
	}
	if cycle.Failed >= len(urls) {
		tlog("%s\n", cycle)
	} else {
		importantLogf("%s\n", cycle)
	}

	// Grade breakdown is printed every cycle that produced any grade, even
	// when nothing was newly added (N1: the old code's early return below
	// skipped it entirely on no-change cycles). Letters are what the probe
	// FOUND this cycle (A>=0.9 .. F<0.6), plus the non-grade buckets.
	if len(tierCounts) > 0 {
		parts := make([]string, 0, len(tierCounts))
		for _, tier := range []string{"A", "B", "C", "D", "F", "ungraded", "undecidable", "socks5-only"} {
			if n := tierCounts[tier]; n > 0 {
				parts = append(parts, fmt.Sprintf("%s=%d", tier, n))
			}
		}
		importantLogf("[proxy][url] probe grade breakdown: %s\n", strings.Join(parts, " "))
	}

	if totalAdded == 0 && !dirty {
		return
	}
	if err := writeProxyURLState(state); err != nil {
		tlog("[proxy][url] warning: could not write proxy_url.json: %v\n", err)
		return
	}
	if reloadPath, err := proxyReloadPath(); err == nil {
		if err := writeReloadTrigger(reloadPath); err != nil {
			tlog("[proxy][url] warn: reload trigger write failed: %v\n", err)
		}
	}
}

// capFailedList bounds the persisted Failed list so a wide sample_width
// cannot inflate the hot proxy_url.json file unboundedly (finding L4).
const maxFailedStored = 8

func capFailedList(hosts []string) []string {
	if len(hosts) <= maxFailedStored {
		return hosts
	}
	out := make([]string, maxFailedStored)
	copy(out, hosts[:maxFailedStored])
	return out
}

// reaperProbeTarget holds a single candidate address and a snapshot of its
// probe state, collected under the lock then probed outside it.
type reaperProbeTarget struct {
	addr       string
	entry      ProxyURLEntry
	wasProbeOK bool
}

// runURLProxyReaper iterates the URL cache and re-probes entries whose
// ProbeOK is false (socks5-only from a previous fetch, or entries added
// before the probe fields existed). Entries that fail proxyAPIMaxFails
// consecutive probes are moved to the persistent Blacklist. Runs every
// proxyReaperInterval. Exits when ctx is cancelled.
func runURLProxyReaper(ctx context.Context, apiHost string, apiPort uint16) {
	ticker := time.NewTicker(proxyReaperInterval)
	defer ticker.Stop()

	for {
		// Publish the countdown BEFORE the pass so the first cycle is not
		// "unknown" and the estimate is not systematically late by the
		// pass duration.
		setNextGradeRefreshAt(time.Now().Add(proxyReaperInterval))
		select {
		case <-ctx.Done():
			// Clear the published refresh estimate on shutdown so the
			// summary countdown does not go stale.
			setNextGradeRefreshAt(time.Time{})
			return
		case <-ticker.C:
		}
		startUDPProbeTick(&urlUDPProbeRunning, ctx, runURLUDPProbeTick)
		runURLProxyReaperOnce(ctx, apiHost, apiPort)
	}
}

// runURLProxyReaperOnce performs a single reaper pass: collect candidates,
// probe them, apply results. Split out from runURLProxyReaper so it can be
// exercised directly in tests without waiting on proxyReaperInterval.
//
// Probing happens outside the proxy lock so a large batch of dead entries
// doesn't block concurrent reloads, fetches, or removeDeadProxies calls.
// The lock is held only while collecting candidates and while applying the
// results atomically.
func runURLProxyReaperOnce(ctx context.Context, apiHost string, apiPort uint16) {
	// Collect candidates under the lock, then probe outside it.
	var candidates []reaperProbeTarget
	func() {
		release, err := acquireProxyLock()
		if err != nil {
			return
		}
		defer release()

		state, err := readProxyURLState()
		if err != nil {
			return
		}
		for addr, entry := range state.Cache {
			if !entry.ProbeOK {
				// Unproven or previously-failed proxy: re-probe if due.
				if !entry.LastProbe.IsZero() && time.Since(entry.LastProbe) < proxyReaperInterval {
					continue
				}
				candidates = append(candidates, reaperProbeTarget{addr: addr, entry: entry})
				continue
			}
			// Once-good proxy: re-probe only when stale, so dead-but-cached
			// entries don't accumulate invisibly until the give-up pipeline
			// evicts them. Without this, the reaper has no exit for proxies
			// that passed the initial probe then died later.
			staleAfter := reaperStaleThreshold(currentPressure())
			if !entry.LastProbe.IsZero() && time.Since(entry.LastProbe) < staleAfter {
				continue
			}
			candidates = append(candidates, reaperProbeTarget{
				addr: addr, entry: entry, wasProbeOK: true,
			})
		}
	}()

	if len(candidates) == 0 {
		return
	}

	// Order the probe loop so the 32/cycle grade-refresh budget lands on the
	// genuinely oldest grades, not a random map-order slice (finding MEDIUM
	// #3). Liveness-only candidates (ProbeOK=false) do not spend refresh
	// budget, so they go first regardless of age. Among the stale once-good
	// candidates, oldest LastProbe first: when a fresh fill of the cache
	// births a herd of entries with synchronized LastProbe, this ordering
	// (plus skipping the re-stamp for budget losers, below) is what breaks
	// the herd — without it the same random 32 of 200 get refreshed every
	// stale window and the rest never desynchronize.
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].wasProbeOK != candidates[j].wasProbeOK {
			return !candidates[i].wasProbeOK // liveness-only first, they don't spend budget
		}
		return candidates[i].entry.LastProbe.Before(candidates[j].entry.LastProbe)
	})

	// Probe every candidate outside the lock. Serial probing caps total
	// cycle time but no longer blocks concurrent proxy operations, which
	// was the critical problem — a 5-minute stale-lock age window would
	// let a reload steal the lock mid-cycle and race on proxy_url.json.
	// For once-good entries (stale re-probe), the stage-1 table probe also
	// runs so the QUALITY grade is refreshed, not just liveness — a proxy
	// that degraded (or recovered) gets its letter grade updated on the
	// stale cadence (~6h), giving live proxies a few re-probe chances a
	// day without hammering them every fetch cycle.
	probeCfg := resolveProxyTableProbeConfig()
	// The confirmation floor is a PAID-only concept. The admission gate and the
	// reaper must keep their exact dial profile, so zero it explicitly here
	// rather than relying on nobody setting the global key.
	probeCfg.MinConfirmDials = 0
	type probeResultEntry struct {
		addr       string
		result     probeResult
		wasProbeOK bool
		lastProbe  time.Time
		table      tableProbeResult
		// tableProbed records whether the stage-1 table probe actually ran
		// for this entry (as opposed to being skipped because the 32/cycle
		// refresh budget was exhausted). The apply step uses it to decide
		// whether to re-stamp LastProbe (finding MEDIUM #3).
		tableProbed bool
	}
	// Grade refresh is bounded per cycle: each stale once-good candidate
	// that passes stage 0 would otherwise run a serial table probe of
	// sample_width destinations, and a large cache could stretch the reaper
	// cycle past its own tick. Liveness probing is
	// unaffected; only the quality refresh is capped. Candidates are sorted
	// above so the budget lands on the OLDEST grades first; budget losers
	// keep their stale LastProbe and are first in line next tick, so the
	// whole once-good cache is re-graded over a few cycles (finding MEDIUM
	// #3).
	const proxyReaperMaxGradeRefresh = 32
	refreshBudget := proxyReaperMaxGradeRefresh
	results := make([]probeResultEntry, 0, len(candidates))
	for _, c := range candidates {
		res := probeProxy(ctx, c.addr, c.entry.User, c.entry.Password, apiHost, apiPort)
		entry := probeResultEntry{
			addr:       c.addr,
			result:     res,
			wasProbeOK: c.wasProbeOK,
			lastProbe:  c.entry.LastProbe,
		}
		// Quality refresh on the stale re-probe of once-good entries: the
		// table probe runs on the same 1-3h stale cadence as liveness (the
		// reaperStaleCalm/Hot window). Upstream re-probes idle exits every
		// 10 minutes, so a 1-3h grade refresh is comfortably conservative —
		// a degraded proxy gets re-ranked a few times a day, never hammered.
		// Credentials are carried through so credentialed entries are
		// re-graded fairly.
		//
		// The refresh is gated on the kill switch, mirroring the fetch-side
		// invariant ("a full skip of the table probe, not just a gate
		// bypass"): with enabled:false the operator has turned stage-1 off
		// because the table probes themselves are the problem (egress abuse
		// detection), and the reaper must not keep running them on the stale
		// cadence.
		if c.wasProbeOK && res == probeAPIReachable && probeCfg.Enabled && refreshBudget > 0 {
			entry.table = probeTableThroughProxy(ctx, c.addr, c.entry.User, c.entry.Password, "", 0, probeCfg)
			entry.tableProbed = true
			refreshBudget--
		}
		results = append(results, entry)
	}

	// Re-acquire the lock and atomically apply all results.
	func() {
		release, err := acquireProxyLockWithRetry()
		if err != nil {
			return
		}
		defer release()

		held, releaseHolds, err := lockProxyPlatformHolds()
		if err != nil {
			tlog("[proxy][url] reaper: could not check platform holds: %v\n", err)
			return
		}
		defer releaseHolds()
		heldAddresses := heldProxyAddresses(held)

		state, err := readProxyURLState()
		if err != nil {
			return
		}

		changed := false
		// Grade-refresh counters for the per-cycle summary: the per-address
		// important line fires only on a LETTER TIER change, and one summary
		// line is emitted after the loop, so a large cache does not turn the
		// important buffer into a per-proxy stream.
		refreshedGrades := 0
		tierChanges := 0
		frozen := degradedReaperFrozen()
		liveHealth := liveProxyHealthByKey()
		heldBack := 0
		defer func() {
			if 0 < heldBack {
				outageEvictionHoldLog(fmt.Sprintf("url reaper (%d probe results ignored)", heldBack))
			}
		}()
		for _, r := range results {
			entry, ok := state.Cache[r.addr]
			if !ok {
				continue // removed by a concurrent writer
			}
			if entry.LastProbe.After(r.lastProbe) {
				continue // updated by a concurrent fetch or another reaper cycle
			}
			if heldAddresses[r.addr] && r.result != probeAPIReachable {
				continue
			}
			// A failed API probe means nothing while the backend is failing (the
			// API stage fails through every proxy), and nothing for a proxy that is
			// still connecting or parked waiting its turn under the attempt budget.
			// Demoting or blacklisting then, with a 24h cooldown, would empty the
			// pool just when it is needed. The outage guard does not cover TLS failures.
			if (r.result == probeSocks5Only || r.result == probeDead) &&
				(frozen || proxyHeldOrConnecting(entry, r.addr, liveHealth)) {
				heldBack++
				continue
			}
			if r.wasProbeOK {
				// Stale re-probe of a once-good entry: demote on failure,
				// or refresh timestamp on success.
				switch r.result {
				case probeAPIReachable:
					entry.ProbeOK = true
					entry.ProbeFails = 0
					// Quality refresh: the table probe re-graded the proxy
					// on the stale cadence. Persist the fresh grade so a
					// degraded proxy is re-ranked (and, if it fell below
					// the bar, is no longer spawned by mergeProxyURLCache),
					// and a recovered proxy gets a fair new chance. The
					// Decidable guard keeps C1/C2 semantics: an empty or
					// cancelled pass leaves the prior grade intact.
					if r.table.Decidable {
						oldTier := ""
						oldScore := entry.Score
						wasGraded := entry.Graded // capture BEFORE the write below
						if entry.Graded {
							oldTier = proxyGradeTier(entry.Score)
						}
						newTier := proxyGradeTier(r.table.Score)
						entry.Score = r.table.Score
						entry.Graded = true
						entry.Failed = capFailedList(r.table.Failed)
						// Genuine stage-1 refresh — advance the grade clock so
						// the hub dashboard's last_graded reflects this re-grade
						// (mirrors applyProxyGradeToEntry on the fetch path).
						entry.LastGraded = time.Now()
						refreshedGrades++
						if oldTier != newTier {
							tierChanges++
							importantLogf("[proxy][url] reaper: refreshed grade for %s -> %s (%.2f, %d/%d)\n",
								r.addr, newTier, r.table.Score, r.table.OK, r.table.SampleWidth)
							// Per-address delta line (grades.log history), matching
							// the paid-grader convention for URL proxies.
							emitProxyGradeDelta(r.addr, oldTier, newTier, oldScore, r.table.Score, wasGraded)
						}
					}
					// Re-stamp the staleness clock ONLY when the quality
					// refresh actually ran. A budget loser (stage-0 liveness
					// passed but the 32/cycle table-probe budget was
					// exhausted) keeps its stale LastProbe, so it sorts
					// first next tick and gets refreshed then — without
					// this, the once-good herd re-stamps as a block every
					// cycle and never desynchronizes (finding MEDIUM #3).
					if r.tableProbed {
						entry.LastProbe = time.Now()
					}
					state.Cache[r.addr] = entry
					changed = true
				case probeSocks5Only, probeDead:
					entry.LastProbe = time.Now()
					entry.ProbeOK = false
					entry.ProbeFails = 1
					state.Cache[r.addr] = entry
					tlog("[proxy][url] reaper: demoted %s from ProbeOK after stale re-probe\n", r.addr)
					changed = true
				case probeTLSFailed:
					// A once-good proxy that now fails TLS verification has
					// turned hostile (MITM/interceptor). Demote it on the
					// stale re-probe exactly like a dead/socks5-only result —
					// a hostile node must not stay in the pool even though
					// it was admitted earlier (no isLive escape exists on
					// this path by construction).
					entry.LastProbe = time.Now()
					entry.ProbeOK = false
					entry.ProbeFails = 1
					state.Cache[r.addr] = entry
					tlog("[proxy][url] reaper: demoted %s from ProbeOK after stale TLS-verify failure\n", r.addr)
					changed = true
				}
				continue
			}

			entry.LastProbe = time.Now()

			// liveHealth is keyed by proxy IDENTITY (address+user for a
			// credentialed entry), while r.addr is the URL cache's bare
			// address. Look the entry up under its real identity key or a
			// live credentialed proxy reads as dead and accrues ProbeFails
			// until it is wrongly blacklisted.
			liveKey := r.addr
			if entry.User != "" {
				liveKey = (&connect.ProxySettings{Network: "tcp", Address: r.addr, Auth: &proxy.Auth{User: entry.User}}).Key()
			}
			isLive := false
			if h, ok := liveHealth[liveKey]; ok && h.Health == "up" {
				isLive = true
			}

			switch r.result {
			case probeAPIReachable:
				entry.ProbeOK = true
				entry.ProbeFails = 0
				state.Cache[r.addr] = entry
				changed = true

			case probeSocks5Only, probeDead:
				if isLive {
					entry.ProbeOK = true
					entry.ProbeFails = 0
					state.Cache[r.addr] = entry
					changed = true
					break
				}

				entry.ProbeOK = false
				entry.ProbeFails++
				state.Cache[r.addr] = entry
				if entry.ProbeFails >= proxyAPIMaxFails {
					if state.Blacklist == nil {
						state.Blacklist = map[string]time.Time{}
					}
					state.Blacklist[r.addr] = time.Now().UTC()
					delete(state.Cache, r.addr)
					reason := "socks5-only"
					if r.result == probeDead {
						reason = "dead"
					}
					tlog("[proxy][url] reaper: blacklisted %s (%s, %d fails)\n", r.addr, reason, entry.ProbeFails)
				}
				changed = true

			case probeTLSFailed:
				// TLS verification through the proxy failed — the proxy
				// intercepts/terminates TLS (MITM) instead of relaying it.
				// This is a hard rejection: a hostile node must not stay in
				// the pool even if it currently relays client traffic, so
				// unlike probeSocks5Only there is NO isLive escape here.
				entry.ProbeOK = false
				entry.ProbeFails++
				state.Cache[r.addr] = entry
				if entry.ProbeFails >= proxyAPIMaxFails {
					if state.Blacklist == nil {
						state.Blacklist = map[string]time.Time{}
					}
					state.Blacklist[r.addr] = time.Now().UTC()
					delete(state.Cache, r.addr)
					tlog("[proxy][url] reaper: blacklisted %s (tls-verify, %d fails)\n", r.addr, entry.ProbeFails)
				}
				changed = true
			}
		}

		if refreshedGrades > 0 {
			importantLogf("[proxy][url] reaper: refreshed grades for %d stale entries (%d tier changes)\n",
				refreshedGrades, tierChanges)
		}

		if changed {
			if err := writeProxyURLState(state); err != nil {
				tlog("[proxy][url] reaper: could not write proxy_url.json: %v\n", err)
			}
			if reloadPath, err := proxyReloadPath(); err == nil {
				if err := writeReloadTrigger(reloadPath); err != nil {
					tlog("[proxy][url] warn: reload trigger write failed: %v\n", err)
				}
			}
		}
	}()
}

// pruneURLProxyBlacklist removes blacklist entries older than
// proxyBlacklistCooldown, giving previously-dead addresses a chance to
// re-enter via a fresh fetch cycle. Runs every proxyBlacklistPruneInterval.
func pruneURLProxyBlacklist(ctx context.Context) {
	ticker := time.NewTicker(proxyBlacklistPruneInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		release, err := acquireProxyLock()
		if err != nil {
			continue
		}

		state, err := readProxyURLState()
		if err != nil {
			release()
			continue
		}

		cutoff := time.Now().UTC().Add(-proxyBlacklistCooldown)
		pruned := 0
		for addr, when := range state.Blacklist {
			if when.Before(cutoff) {
				delete(state.Blacklist, addr)
				pruned++
			}
		}

		if pruned > 0 {
			tlog("[proxy][url] pruned %d blacklist entries older than %s\n", pruned, proxyBlacklistCooldown)
			if err := writeProxyURLState(state); err != nil {
				tlog("[proxy][url] pruner: could not write proxy_url.json: %v\n", err)
			}
		}

		release()
	}
}

// runProxyURLFetcher periodically fetches configured proxy list URLs and
// merges new entries into the running proxy set. The first fetch runs
// immediately; subsequent fetches run every refreshInterval. Exits when ctx
// is cancelled. A no-op if urls is empty.
//
// The fetch interval stretches proportionally to system pressure (up to 8x
// at high pressure), so a drowning box adds probe/auth/reload work more
// slowly instead of stopping dead. A near-empty cache is never stretched,
// so a fresh box under load still bootstraps.
func runProxyURLFetcher(ctx context.Context, urls []string, refreshInterval time.Duration, maxTotal int, apiHost string, apiPort uint16, selfHealEnabled bool) {
	if len(urls) == 0 {
		// Publish why the countdown line will stay zero forever: nothing
		// to fetch (LA1 defect 5 — descriptive state, not "fetcher idle").
		setURLFetcherState("none")
		return
	}
	setURLFetcherState("pending")

	// Wait for file-proxy warmup to finish before the first fetch, so URL-
	// sourced proxies never compete for auth rate-limiter slots with the
	// operator-curated file proxies during the initial ramp. The wait is
	// bounded by urlWarmupHold, so a node whose file pool never reaches the
	// warmup bar still refreshes its URL list instead of parking forever.
	for urlWarmupHold() {
		select {
		case <-ctx.Done():
			// CR #5: cancelled during warmup — publish a distinct
			// "inactive" state so countdownLine() doesn't keep showing
			// the stale "pending" it was set to above.
			setURLFetcherState("inactive")
			return
		case <-time.After(5 * time.Second):
		}
	}

	// Startup cooldown: a process that crash-loops (bad binary, SELinux
	// exec trap, OOM) must NOT re-fetch + re-probe the URL lists on every
	// 5s restart — that is the probe-amplification loop. The first fetch is
	// deferred until the process has been alive probeStartupCooldown, so a
	// crash-looping box can never reach it. A healthy box waits a few
	// seconds, then fetches once as normal.
	select {
	case <-ctx.Done():
		// CR #5: cancelled during the startup cooldown — publish a
		// distinct "inactive" state so countdownLine() doesn't keep
		// showing the stale "pending".
		setURLFetcherState("inactive")
		return
	case <-time.After(probeStartupCooldown):
	}

	// The initial fetch is always allowed (cold-start / starvation escape).
	fetchAndMergeProxyURLs(ctx, urls, resolveEffectiveProxyURLMax(maxTotal, selfHealEnabled), apiHost, apiPort)
	lastFetch := time.Now()

	activeInterval := resolveProxyURLRefresh(refreshInterval)
	// Publish the initial next-fetch estimate WITH the pressure stretch
	// applied, mirroring the loop's own math below (the
	// initial estimate was unstretched).
	initialCache := readURLCacheSize()
	initialNext := activeInterval
	if initialCache >= 50 {
		initialNext = time.Duration(float64(activeInterval) * fetchStretch(currentPressure()))
	}
	setNextFetchProbeAt(lastFetch.Add(initialNext))
	ticker := time.NewTicker(activeInterval)
	// A plain `defer ticker.Stop()` binds the ticker *value* at defer time;
	// once the loop below reassigns `ticker` on an interval change, that
	// defer only ever stops the original, now-discarded ticker. Deferring a
	// closure reads the current value of `ticker` when the function
	// actually returns.
	defer func() { ticker.Stop() }()
	for {
		select {
		case <-ctx.Done():
			// Same CR #5 contract as the fetcher's other two exits: clear
			// the published schedule so countdownLine() cannot keep showing
			// a stale "next fetch probe in Xs" after shutdown.
			setNextFetchProbeAt(time.Time{})
			setURLFetcherState("inactive")
			return
		case <-ticker.C:
			// Re-check runtime overrides on every tick
			if ni := resolveProxyURLRefresh(refreshInterval); ni != activeInterval {
				ticker.Stop()
				ticker = time.NewTicker(ni)
				activeInterval = ni
				tlog("[proxy][url] refresh interval changed to %s\n", ni)
			}

			// Pressure-proportional pacing: under load the effective interval
			// stretches up to 8× so a drowning box adds probe/auth/reload work
			// more slowly instead of stopping dead (old binary gate).
			// currentPressure() is 0 when self-heal is off ⇒ no stretching.
			pressure := currentPressure()
			cacheSize := readURLCacheSize()
			if !shouldFetchNow(time.Since(lastFetch), activeInterval, pressure, cacheSize) {
				tlog("[proxy][url] fetch deferred: pressure=%.2f stretch=%.1fx elapsed=%s cache=%d\n",
					pressure, fetchStretch(pressure), formatDuration(time.Since(lastFetch)), cacheSize)
				continue
			}
			lastFetch = time.Now()
			fetchAndMergeProxyURLs(ctx, urls, resolveEffectiveProxyURLMax(maxTotal, selfHealEnabled), apiHost, apiPort)
			// Publish the next-fetch estimate for the grade summary
			// countdown, mirroring shouldFetchNow's stretch math exactly
			// (reuse cacheSize read above) and anchored to
			// lastFetch (set at fetch start), the same reference shouldFetchNow
			// measures against.
			effectiveNext := activeInterval
			if cacheSize >= 50 {
				effectiveNext = time.Duration(float64(activeInterval) * fetchStretch(currentPressure()))
			}
			setNextFetchProbeAt(lastFetch.Add(effectiveNext))
		}
	}
}

// shouldFetchNow decides whether enough time has passed since the last URL
// fetch, given the pressure-stretched effective interval. The starvation
// floor is kept from the old gate: a near-empty cache (<50) is never
// stretched, so a fresh box under load still bootstraps.
func shouldFetchNow(sinceLast, base time.Duration, pressure float64, cacheSize int) bool {
	// 1s slack absorbs ticker/handler scheduling jitter so a calm box is
	// never deferred a whole interval by landing microseconds short.
	const slack = time.Second
	if cacheSize < 50 {
		return sinceLast >= base-slack
	}
	effective := time.Duration(float64(base) * fetchStretch(pressure))
	return sinceLast >= effective-slack
}

// readURLCacheSize reads the current URL proxy cache size from proxy_url.json.
// Returns 0 on error (fetch will not be gated).
func readURLCacheSize() int {
	release, err := acquireProxyLock()
	if err != nil {
		return 0
	}
	defer release()
	state, err := readProxyURLState()
	if err != nil {
		return 0
	}
	return len(state.Cache)
}

// cleanupWriteState persists the pass's down_since edits. A var so a test can
// fail the write without depending on filesystem permissions.
var cleanupWriteState = writeProxyState

var restartLiveProxyHealthDownClock = connect.RestartLiveProxyHealthDownClock

// stampLegacyDownSince gives every degraded entry that has no down_since the
// pass's single timestamp, and reports whether it changed anything. LastGraded
// must never stand in: it says when a member last worked, not when it went
// down. The caller holds the state locks.
func stampLegacyDownSince(state *ProxyState, at time.Time) bool {
	stamp := at.UTC().Format(time.RFC3339)
	changed := false
	for k, e := range state.Proxies {
		if isDegradedHealth(e.Health) && e.DownSince == "" {
			e.DownSince = stamp
			state.Proxies[k] = e
			changed = true
		}
	}
	return changed
}

// overlayLiveProxyHealth copies the live health registry into proxies (used
// before ranking or reporting so decisions see live health rather than stale
// disk state) and reports how many entries changed.
func overlayLiveProxyHealth(proxies map[string]ProxyEntry) int {
	if len(proxies) == 0 {
		return 0
	}
	liveHealth := liveProxyHealthByKey()
	if len(liveHealth) == 0 {
		return 0
	}
	changed := 0
	for key, entry := range proxies {
		live, ok := liveHealth[key]
		if !ok {
			continue
		}
		health := live.Health
		downSince := ""
		if !live.DownSince.IsZero() {
			downSince = live.DownSince.Format(time.RFC3339)
		} else if isDegradedHealth(health) {
			// The registry has no clock: a release from a reap hold cleared it
			// on purpose (resetLiveProxyHealthDownClock). Keep the persisted
			// stamp for the state copy and leave the registry alone, so an
			// overlay cannot restart a clock that only a new failure may start.
			downSince = entry.DownSince
		}
		if entry.Health == health && entry.DownSince == downSince && entry.AuthFailures == live.AuthFailures {
			continue
		}
		entry.Health = health
		entry.DownSince = downSince
		entry.AuthFailures = live.AuthFailures
		proxies[key] = entry
		changed++
	}
	return changed
}

// cleanupTrimHeld returns the members admission would hold back right now. It
// asks startupTrimHeldKeys, the function admission itself uses, with the same
// inputs: the desired identities, persisted state with the live health overlay
// applied (to a copy, so the overlay is never persisted), the grade resolver
// and the decayed earnings.
func cleanupTrimHeld(state *ProxyState, desired map[string]bool, trimCap int, now time.Time) map[string]bool {
	if trimCap <= 0 || len(desired) <= trimCap {
		return nil
	}
	ranked := make(map[string]ProxyEntry, len(state.Proxies))
	for k, e := range state.Proxies {
		ranked[k] = e
	}
	overlayLiveProxyHealth(ranked)
	urlState, _ := readProxyURLState()
	keys := make([]string, 0, len(desired))
	for k := range desired {
		keys = append(keys, k)
	}
	return startupTrimHeldKeys(keys, trimCap, ranked, buildTrimGradeResolver(state, urlState),
		func(key string) float64 { return proxyEarningsScore(key, now) })
}

// restartHeldDownClock sets down_since to at for every held degraded member and
// reports whether it changed anything.
func restartHeldDownClock(state *ProxyState, held map[string]bool, at time.Time) bool {
	stamp := at.UTC().Format(time.RFC3339)
	changed := false
	for k := range held {
		e, ok := state.Proxies[k]
		if !ok || !isDegradedHealth(e.Health) || e.DownSince == stamp {
			continue
		}
		e.DownSince = stamp
		state.Proxies[k] = e
		changed = true
	}
	return changed
}

// restartDegradedDownClocks restarts the down clock of every degraded member in
// scope to at, in one locked read-modify-write, and mirrors it into the live
// health registry so the next health write does not put the older stamp back.
// It runs on every frozen pass: while the backend is failing no member can
// recover, so that time must not count toward a retirement window. A member
// genuinely down before the freeze, with the freeze outlasting the window,
// therefore starts a fresh window on release rather than being collected in
// the first unfrozen pass. That is intended.
func restartDegradedDownClocks(scope string, at time.Time) {
	release, err := acquireProxyLock()
	if err != nil {
		tlog("[proxy][cleanup] warning: could not acquire proxy lock: %v\n", err)
		return
	}
	defer release()
	proxyStateMu.Lock()
	defer proxyStateMu.Unlock()
	state, err := readProxyState()
	if err != nil {
		tlog("[proxy][cleanup] warning: could not read proxy.state: %v\n", err)
		return
	}
	keys := map[string]bool{}
	for k, e := range state.Proxies {
		if e.Source == "" || (scope == "url" && e.Source != "url") {
			continue
		}
		if isDegradedHealth(e.Health) {
			keys[k] = true
		}
	}
	if len(keys) == 0 {
		return
	}
	liveKeys := make([]string, 0, len(keys))
	for k := range keys {
		liveKeys = append(liveKeys, k)
	}
	restartLiveProxyHealthDownClock(liveKeys, at)
	if restartHeldDownClock(state, keys, at) {
		if err := cleanupWriteState(state); err != nil {
			tlog("[proxy][cleanup] warning: could not persist down_since changes to proxy.state: %v\n", err)
		}
	}
}

// runProxyURLCleanupOnce removes dead/inactive/degraded proxies whose source
// matches scope ("url" removes only url-sourced proxies; "all" removes any
// source; any other value, including "none", removes nothing and returns 0).
// When ProxyURLState.DegradedCleanupThreshold is set, URL-sourced proxies
// offline longer than that threshold are also removed. The threshold is
// read from proxy_url.json every cycle, so changes take effect without a
// restart. Returns the number of proxies removed.
func runProxyURLCleanupOnce(scope string) (removed int) {
	if scope != "url" && scope != "all" {
		return 0
	}

	// While the backend is failing every proxy reads dead or offline, so nothing
	// in the persisted health says anything about the proxy itself: removing
	// then would empty the pool of good proxies. Hold off until it heals.
	if degradedReaperFrozen() {
		outageEvictionHoldLog("url cleanup")
		restartDegradedDownClocks(scope, time.Now())
		return 0
	}

	// For degraded cleanup, require the provider to have been running
	// long enough to avoid killing proxies that just haven't authed yet
	// during this startup cycle.
	const minUptime = 65 * time.Minute

	// Degraded eviction is opt-in. An unset threshold means degraded members are
	// never removed automatically: only dead and inactive ones are, as before.
	// Removing a degraded member is the operator's decision to make explicitly,
	// because a member that cannot recover while the trim cap holds it would
	// otherwise be deleted for the pool's own configuration. When a window is
	// set, it is honoured as given.
	var degradedThreshold time.Duration
	if urlState, err := readProxyURLState(); err == nil && urlState.DegradedCleanupThreshold != "" {
		d, err := time.ParseDuration(urlState.DegradedCleanupThreshold)
		if err != nil || d <= 0 {
			tlog("[proxy][cleanup] warning: unparseable or negative degraded_cleanup_threshold %q, leaving degraded eviction off\n",
				urlState.DegradedCleanupThreshold)
		} else {
			degradedThreshold = d
		}
	}

	// Inputs to the held set that need no state lock: the cap and the desired
	// identities admission would rank. A cap with no readable desired set
	// cannot say which members admission runs, so degraded eviction sits this
	// tick out rather than guess.
	trimCap, _, _ := effectiveTrimCapSource()
	var desired map[string]bool
	heldUnknown := false
	if trimCap > 0 {
		var derr error
		if desired, derr = currentDesiredProxyIdentities(); derr != nil {
			tlog("[proxy][cleanup] warning: trim cap %d is set but the desired set is unreadable (%v), skipping degraded eviction this pass\n", trimCap, derr)
			heldUnknown = true
		}
	}

	// One locked read-modify-write per pass, taken the way removeDeadProxies
	// takes it: the cross-process lock, then proxyStateMu. Everything that
	// edits proxy.state in this pass happens here, so no read path ever writes.
	release, lockErr := acquireProxyLock()
	if lockErr != nil {
		tlog("[proxy][cleanup] warning: could not acquire proxy lock: %v\n", lockErr)
		return 0
	}
	proxyStateMu.Lock()
	state, err := readProxyState()
	if err != nil {
		proxyStateMu.Unlock()
		release()
		tlog("[proxy][cleanup] warning: could not read proxy.state: %v\n", err)
		return 0
	}
	passAt := time.Now()
	dirty := stampLegacyDownSince(state, passAt)
	var heldMembers map[string]bool
	if trimCap > 0 && !heldUnknown {
		heldMembers = cleanupTrimHeld(state, desired, trimCap, passAt)
		// Downtime accrues only while a member could serve. A held member is
		// not running, so its clock restarts every pass instead of freezing:
		// raising the cap later gives it a full fresh window.
		if restartHeldDownClock(state, heldMembers, passAt) {
			dirty = true
		}
	}
	if dirty {
		if err := cleanupWriteState(state); err != nil {
			tlog("[proxy][cleanup] warning: could not persist down_since changes to proxy.state: %v\n", err)
		}
	}
	proxyStateMu.Unlock()
	release()

	uptime := time.Since(state.StartedAt)

	addrsBySource := map[string][]string{}
	liveHealth := liveProxyHealthByKey()
	for addr, e := range state.Proxies {
		if liveHealth[addr].Health == "held" {
			continue
		}
		// Skip untagged entries (pre-source-tagging)
		if e.Source == "" {
			continue
		}
		if scope == "url" && e.Source != "url" {
			continue
		}

		// Dead: apply the same uptime guard as degraded to avoid evicting
		// proxies that simply haven't authed yet during warmup. The health
		// system reports "dead" before the first auth completes, so without
		// this guard the startup cleanup pass would mass-evict warming URL
		// proxies. Inactive (7+ days unseen) is always safe to remove.
		if e.Health == "dead" {
			if uptime > minUptime {
				addrsBySource[e.Source] = append(addrsBySource[e.Source], addr)
				removed++
			}
			continue
		}
		if e.Health == "inactive" {
			addrsBySource[e.Source] = append(addrsBySource[e.Source], addr)
			removed++
			continue
		}

		// Degraded: only remove if:
		//   1. A threshold is configured
		//   2. The provider has been running long enough (>65 min)
		//   3. DownSince is set AND the proxy has been down past the threshold
		// This prevents killing proxies that are still warming up or whose
		// DownSince is stale from a prior provider session.
		if degradedThreshold > 0 && uptime > minUptime && isDegradedHealth(e.Health) && !heldUnknown && !heldMembers[addr] {
			if e.DownSince != "" {
				if ds, err := time.Parse(time.RFC3339, e.DownSince); err == nil && time.Since(ds) >= degradedThreshold {
					addrsBySource[e.Source] = append(addrsBySource[e.Source], addr)
					removed++
					continue
				}
			}
		}
	}

	if removed == 0 {
		return 0
	}

	if err := removeDeadProxies(state, addrsBySource); err != nil {
		tlog("[proxy][cleanup] warning: %v\n", err)
		return 0
	}
	removed = countProxyRemovalCandidates(addrsBySource)
	if removed == 0 {
		return 0
	}
	tlog("[proxy][cleanup] automatically removed %d dead/inactive/degraded proxies (scope=%s, degraded_threshold=%s)\n", removed, scope, degradedThreshold)
	return removed
}

// cleanupTickInterval is the fixed check cadence for runProxyURLCleanup.
// The actual cleanup cadence is the pressure-scaled effective interval
// computed each tick (see cleanupIntervalScale); this just bounds how often
// that effective interval is re-evaluated. Var (not const) so tests can
// shorten it instead of waiting on the real 15-minute cadence.
var cleanupTickInterval = 15 * time.Minute

// runProxyURLCleanup runs runProxyURLCleanupOnce on a pressure-scaled
// interval until ctx is cancelled: cleanup sheds load, so overload is when
// it should run MORE often, not less (6h base shrinks to 1h at pressure
// ≥0.8 — see cleanupIntervalScale). Checked every cleanupTickInterval. When
// scope is "none" or another disabling value the loop still runs so that
// runtime toggles (off→on) work live — it just skips the cleanup call until
// scope becomes active again.
func runProxyURLCleanup(ctx context.Context, scope string, interval time.Duration, selfHealEnabled bool) {
	lastRun := time.Time{} // zero value ⇒ immediate first pass, same gating as before
	ticker := time.NewTicker(cleanupTickInterval)
	defer ticker.Stop()
	for {
		effective := time.Duration(float64(resolveProxyCleanupInterval(interval)) * cleanupIntervalScale(currentPressure()))
		if time.Since(lastRun) >= effective {
			if activeScope := resolveProxyCleanupScope(scope); activeScope == "url" || activeScope == "all" {
				runProxyURLCleanupOnce(activeScope)
			}
			lastRun = time.Now()
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// liveProxyHealthByKey is the live per-proxy health, a variable so tests can
// supply their own.
var liveProxyHealthByKey = connect.ProxyHealthByKey

// proxyHeldOrConnecting reports whether the proxy is still connecting or parked
// waiting its turn under the reconnect attempt budget, so a failed probe says
// nothing about it. A credentialed entry is looked up under its real identity key.
func proxyHeldOrConnecting(entry ProxyURLEntry, addr string, liveHealth map[string]connect.ProxyHealthStatus) bool {
	key := addr
	if entry.User != "" {
		key = (&connect.ProxySettings{Network: "tcp", Address: addr, Auth: &proxy.Auth{User: entry.User}}).Key()
	}
	h, ok := liveHealth[key]
	return ok && (h.Health == "connecting" || h.Health == "held")
}

type holdLogGate struct {
	mu    sync.Mutex
	every time.Duration
	last  time.Time
}

// Allow reports whether enough time has passed since the last allowed call.
func (g *holdLogGate) Allow(now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.last.IsZero() && now.Sub(g.last) < g.every {
		return false
	}
	g.last = now
	return true
}

var outageEvictionHoldLogThrottle = &holdLogGate{every: 10 * time.Minute}

// outageEvictionHoldLog says, at most every ten minutes, that an automatic
// eviction pass held off because the backend is failing.
func outageEvictionHoldLog(what string) {
	if outageEvictionHoldLogThrottle.Allow(time.Now()) {
		importantLogf("[proxy][outage] %s held off: the backend is degraded, so proxy failures are not evidence; no proxy will be removed or blacklisted until it heals\n", what)
	}
}

// proxyGiveUpMayCount reports whether a failed authentication counts toward
// evicting the proxy. During an outage every proxy fails to authenticate, so it
// must not.
func proxyGiveUpMayCount() bool { return !degradedReaperFrozen() }

// healthyKeys returns the keys whose proxy is up. It reads the health map once:
// every read copies the whole registry under its lock.
func healthyKeys(keys []string, health func() map[string]connect.ProxyHealthStatus) []string {
	if len(keys) == 0 {
		return nil
	}
	live := health()
	var up []string
	for _, key := range keys {
		if live[key].Health == "up" {
			up = append(up, key)
		}
	}
	return up
}
