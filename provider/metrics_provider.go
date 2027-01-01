package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urnetwork/connect"
)

// --- Operational counters (in-process, exposed via /metrics) ---

var (
	controlCmdsAcked atomic.Int64
	controlCmdsSet   atomic.Int64
	controlCmdsGet   atomic.Int64
	controlCmdsClear atomic.Int64
)

// IncrControlCmd increments the appropriate counter based on the command type.
func IncrControlCmd(cmd string) {
	controlCmdsAcked.Add(1)
	switch cmd {
	case "set":
		controlCmdsSet.Add(1)
	case "get":
		controlCmdsGet.Add(1)
	case "clear":
		controlCmdsClear.Add(1)
	}
}

// --- Startup diagnostics (crash/restart/upgrade detection) ---

var providerStartTime = time.Now()

type startupDiagnostics struct {
	mu               sync.Mutex
	loaded           bool
	previousVersion  string
	cleanShutdown    bool   // was the previous shutdown clean?
	restartReason    string // why this process started; see classifyRestart
	previousVersion_ string // stored on disk
}

var startupDiag = &startupDiagnostics{}

// markCleanShutdown writes a marker file so next startup knows this was clean.
func markCleanShutdown() {
	markCleanShutdownIn(mustStateDir())
}

// markCleanShutdownIn is markCleanShutdown against an explicit state dir, so a
// test can exercise the marker without touching the real one.
func markCleanShutdownIn(stateDir string) {
	if stateDir == "" {
		return
	}
	path := filepath.Join(stateDir, ".clean-shutdown")
	if err := os.WriteFile(path, []byte(time.Now().UTC().Format(time.RFC3339)), 0600); err != nil {
		tlog("[metrics] failed to write shutdown marker: %v\n", err)
	}
}

// readCleanShutdown reports whether the state dir carries a clean-shutdown
// marker. It does not remove it: detectStartup deletes the marker right after
// reading it, so the marker is consumed once per start and a crash, which never
// runs the clean-exit path, can never be mislabelled clean by a stale file.
func readCleanShutdown(stateDir string) bool {
	if stateDir == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(stateDir, ".clean-shutdown"))
	return err == nil
}

// detectStartup reads the shutdown marker and version file, then removes the
// shutdown marker (next clean exit will re-create it).
func detectStartup() {
	startupDiag.mu.Lock()
	defer startupDiag.mu.Unlock()
	if startupDiag.loaded {
		return
	}
	startupDiag.loaded = true

	stateDir := mustStateDir()
	if stateDir == "" {
		return
	}

	// Check for clean-shutdown marker, then CONSUME it.
	//
	// The marker means "the process that just exited did so cleanly", and it is
	// only true until the next start reads it. An earlier revision left it on
	// disk to tell a plain restart from a crash, but that is unworkable: the
	// marker survives a crash (an OOM kill or SIGKILL never runs the clean-exit
	// path, so nothing rewrites or removes it), so once one clean shutdown had
	// happened every later crash was reported as "clean". Caught in review and
	// reproduced; see the TODO below.
	//
	// Cost of consuming it: `systemctl restart` and an OOM kill both skip the
	// clean-exit path, so both leave the file absent and both read "unclean".
	// That is a mislabelled restart, which is the right way round: a wrong label
	// on a restart is a cosmetic inaccuracy, a missing crash is a blind spot.
	startupDiag.cleanShutdown = readCleanShutdown(stateDir)
	os.Remove(filepath.Join(stateDir, ".clean-shutdown"))

	// TODO(owner): tell a plain `systemctl restart` from a crash without
	// breaking crash detection. The inputs are already on disk and unused: the
	// running process persists StartedAt in proxy.state, and the marker file
	// carries an RFC3339 timestamp that readCleanShutdown discards today. If the
	// marker's timestamp is NEWER than the previous StartedAt, the previous
	// process genuinely started and then exited cleanly; older or absent means
	// it did not. That needs no tuning window and cannot mask a crash at any
	// uptime, which is why it was not done inline. Deferred by the operator
	// 2026-09-29 pending time to review it properly.

	// Check for version change (upgrade detection)
	versionPath := filepath.Join(stateDir, ".provider_version")
	if data, err := os.ReadFile(versionPath); err == nil {
		startupDiag.previousVersion = strings.TrimSpace(string(data))
	}
	// Write current version
	currentVersion := RequireVersion()
	os.WriteFile(versionPath, []byte(currentVersion), 0600)

	// The restart marker is consumed the same way: read, then deleted, so it
	// only ever describes the restart that just happened.
	marker := consumeRestartMarker(stateDir, time.Now())
	startupDiag.restartReason = classifyRestart(marker, startupDiag.cleanShutdown, startupDiag.previousVersion, currentVersion)
}

// mustStateDir returns ~/.urnetwork or "" on error.
func mustStateDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".urnetwork")
}

// --- Persistent error counts ---

type persistentErrors struct {
	mu     sync.Mutex
	counts map[string]uint64
	path   string
	dirty  uint64 // new errors since last flush
}

var persistentErrStore *persistentErrors

// errorFlushTrigger signals the periodic flush goroutine when many errors
// have accumulated. Buffered so IncrPersistentError never blocks.
var errorFlushTrigger = make(chan uint64, 1)

func initPersistentErrors() {
	stateDir := mustStateDir()
	if stateDir == "" {
		return
	}
	path := filepath.Join(stateDir, "error_counts.json")
	pe := &persistentErrors{counts: map[string]uint64{}, path: path}

	// Load with checksum recovery (primary → .bak → quarantine)
	var loaded map[string]uint64
	if ok, err := loadJSONWithRecovery(path, &loaded); ok {
		pe.counts = loaded
	} else if err != nil {
		tlog("[metrics] error loading error counts: %v\n", err)
	}

	persistentErrStore = pe
	go pe.periodicFlush()
}

// IncrPersistentError increments a category's persistent error count.
func IncrPersistentError(cat string) {
	if persistentErrStore == nil {
		return
	}
	persistentErrStore.mu.Lock()
	persistentErrStore.counts[cat]++
	persistentErrStore.dirty++
	dirty := persistentErrStore.dirty
	persistentErrStore.mu.Unlock()

	// Signal flush goroutine if threshold reached (non-blocking)
	if dirty > 100 {
		select {
		case errorFlushTrigger <- dirty:
		default:
		}
	}
}

// periodicFlush writes error_counts.json every 5 minutes or when 100+
// new errors have accumulated, using atomic writes for crash safety.
func (pe *persistentErrors) periodicFlush() {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			pe.flushAtomic()
		case <-errorFlushTrigger:
			pe.flushAtomic()
		}
	}
}

// flushAtomic writes error counts using atomicWriteJSON. Resets dirty counter.
func (pe *persistentErrors) flushAtomic() {
	pe.mu.Lock()
	if pe.dirty == 0 {
		pe.mu.Unlock()
		return
	}
	snapshot := make(map[string]uint64, len(pe.counts))
	for k, v := range pe.counts {
		snapshot[k] = v
	}
	pe.dirty = 0
	pe.mu.Unlock()

	if err := atomicWriteJSON(pe.path, snapshot); err != nil {
		tlog("[metrics] periodic error flush failed: %v\n", err)
	}
}

// FlushPersistentErrors writes error counts to disk atomically (call on shutdown).
func FlushPersistentErrors() {
	if persistentErrStore == nil {
		return
	}
	persistentErrStore.mu.Lock()
	snapshot := make(map[string]uint64, len(persistentErrStore.counts))
	for k, v := range persistentErrStore.counts {
		snapshot[k] = v
	}
	persistentErrStore.dirty = 0
	persistentErrStore.mu.Unlock()

	if err := atomicWriteJSON(persistentErrStore.path, snapshot); err != nil {
		tlog("[metrics] shutdown error flush failed: %v\n", err)
	}
}

// snapshotErrors returns a copy of the persistent error counts.
func snapshotErrors() map[string]uint64 {
	if persistentErrStore == nil {
		return nil
	}
	persistentErrStore.mu.Lock()
	defer persistentErrStore.mu.Unlock()
	out := make(map[string]uint64, len(persistentErrStore.counts))
	for k, v := range persistentErrStore.counts {
		out[k] = v
	}
	return out
}

// readHotswapDeclinesFromDisk reads the hotswap decline/success counters
// that the urnet-tools CLI writes to <stateDir>/.hotswap_declines.json.
// Returns nil when the file is absent or unreadable (normal: no updates
// have been attempted on this provider yet).
func readHotswapDeclinesFromDisk() map[string]int64 {
	stateDir := mustStateDir()
	if stateDir == "" {
		return nil
	}
	path := filepath.Join(stateDir, ".hotswap_declines.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var dc struct {
		Counts map[string]int64 `json:"counts"`
	}
	if err := json.Unmarshal(data, &dc); err != nil || dc.Counts == nil {
		return nil
	}
	return dc.Counts
}

// providerExtraMetrics generates the Prometheus text-format lines that only
// the provider can supply. Called by connect.PrometheusHandler on every scrape.
// writePQESessionMetrics writes the PQE/classical session families: active and
// windowed session counts, the handshake stages that lead to a session, and the
// negotiated-curve histogram. Split out from providerExtraMetrics so the
// exposition can be tested with synthesized counts instead of a live manager.
func writePQESessionMetrics(b *strings.Builder, pq connect.PQECounts) {
	fmt.Fprintf(b, "# HELP urnet_sessions_pqe Active PQE sessions.\n")
	fmt.Fprintf(b, "# TYPE urnet_sessions_pqe gauge\n")
	fmt.Fprintf(b, "urnet_sessions_pqe %d\n", pq.ActivePQE)

	fmt.Fprintf(b, "# HELP urnet_sessions_classical Active classical sessions.\n")
	fmt.Fprintf(b, "# TYPE urnet_sessions_classical gauge\n")
	fmt.Fprintf(b, "urnet_sessions_classical %d\n", pq.ActiveClas)

	// Live peers served now with no verified end to end session. A gauge,
	// and a separate family from the session counts because the unit is peers.
	fmt.Fprintf(b, "# HELP urnet_peers_tls_only Served peers with no verified end to end session now (TLS only).\n")
	fmt.Fprintf(b, "# TYPE urnet_peers_tls_only gauge\n")
	fmt.Fprintf(b, "urnet_peers_tls_only %d\n", pq.ActiveTLSOnly)

	// Hour/day/week are sliding windows and go down as sessions age out, so
	// they are gauges. Only the lifetime count is a counter; rate() over a
	// value that decreases reads every drop as a counter reset.
	fmt.Fprintf(b, "# HELP urnet_sessions_opened_total Sessions opened over the provider's lifetime.\n")
	fmt.Fprintf(b, "# TYPE urnet_sessions_opened_total counter\n")
	fmt.Fprintf(b, "urnet_sessions_opened_total{encryption=\"pqe\"} %d\n", pq.PQELifetime)
	fmt.Fprintf(b, "urnet_sessions_opened_total{encryption=\"classical\"} %d\n", pq.ClasLifetime)

	// A separate family because the unit is peers, not sessions.
	fmt.Fprintf(b, "# HELP urnet_peers_tls_only_total Finished peer visits without a verified end to end session (TLS only).\n")
	fmt.Fprintf(b, "# TYPE urnet_peers_tls_only_total counter\n")
	fmt.Fprintf(b, "urnet_peers_tls_only_total %d\n", pq.TLSOnlyLifetime)

	fmt.Fprintf(b, "# HELP urnet_sessions_opened_recent Sessions opened in the last hour, day, or week.\n")
	fmt.Fprintf(b, "# TYPE urnet_sessions_opened_recent gauge\n")
	fmt.Fprintf(b, "urnet_sessions_opened_recent{window=\"hour\",encryption=\"pqe\"} %d\n", pq.PQEHour)
	fmt.Fprintf(b, "urnet_sessions_opened_recent{window=\"day\",encryption=\"pqe\"} %d\n", pq.PQEDay)
	fmt.Fprintf(b, "urnet_sessions_opened_recent{window=\"week\",encryption=\"pqe\"} %d\n", pq.PQEWeek)
	fmt.Fprintf(b, "urnet_sessions_opened_recent{window=\"hour\",encryption=\"classical\"} %d\n", pq.ClasHour)
	fmt.Fprintf(b, "urnet_sessions_opened_recent{window=\"day\",encryption=\"classical\"} %d\n", pq.ClasDay)
	fmt.Fprintf(b, "urnet_sessions_opened_recent{window=\"week\",encryption=\"classical\"} %d\n", pq.ClasWeek)

	// Handshake stages and negotiated curves: the stage counters bracket the
	// path to a session (attempts minus tls_ok is failed TLS handshakes,
	// identity_failed is a completed handshake whose peer proof did not
	// verify), and the curve histogram shows which key-exchange group peers
	// actually negotiated, which is the only way to see a fallback to a
	// classical group.
	fmt.Fprintf(b, "# HELP urnet_sessions_handshake_total Handshake events over the provider's lifetime.\n")
	fmt.Fprintf(b, "# TYPE urnet_sessions_handshake_total counter\n")
	fmt.Fprintf(b, "urnet_sessions_handshake_total{stage=\"attempts\"} %d\n", pq.Attempts)
	fmt.Fprintf(b, "urnet_sessions_handshake_total{stage=\"tls_ok\"} %d\n", pq.Established)
	fmt.Fprintf(b, "urnet_sessions_handshake_total{stage=\"verified\"} %d\n", pq.Verified)
	fmt.Fprintf(b, "urnet_sessions_handshake_total{stage=\"identity_failed\"} %d\n", pq.IdentityFailed)
	if 0 < len(pq.Curves) {
		fmt.Fprintf(b, "# HELP urnet_sessions_curve_total Established handshakes by negotiated key-exchange curve.\n")
		fmt.Fprintf(b, "# TYPE urnet_sessions_curve_total counter\n")
		for _, cc := range pq.Curves {
			fmt.Fprintf(b, "urnet_sessions_curve_total{curve=%s} %d\n", connect.PrometheusLabelValue(cc.Curve), cc.Count)
		}
	}
}

var clientLimitMetricsNow = time.Now

func providerExtraMetrics() string {
	detectStartup()
	var b strings.Builder
	writeVitalsMetrics(&b)
	b.WriteString(authOutcomeMetrics())
	heldClients, holdRemaining := clientLimitHoldMetrics(clientLimitMetricsNow())
	udpSlots := proxyUDPSlotCounts()
	fmt.Fprintf(&b, "# HELP urnet_proxy_udp_circuit Proxy slots by UDP circuit state.\n# TYPE urnet_proxy_udp_circuit gauge\nurnet_proxy_udp_circuit{state=\"ok\"} %d\nurnet_proxy_udp_circuit{state=\"failed\"} %d\nurnet_proxy_udp_circuit{state=\"unchecked\"} %d\n", udpSlots[0], udpSlots[1], udpSlots[2])
	fmt.Fprintf(&b, "# HELP urnet_client_limit_held_clients Live clients with an active client limit hold.\n# TYPE urnet_client_limit_held_clients gauge\nurnet_client_limit_held_clients %d\n", heldClients)
	fmt.Fprintf(&b, "# HELP urnet_client_limit_hold_remaining_seconds Longest remaining live client limit hold.\n# TYPE urnet_client_limit_hold_remaining_seconds gauge\nurnet_client_limit_hold_remaining_seconds %g\n", holdRemaining)

	// --- Provider info (version) ---
	// A gauge fixed at 1 that carries the version as a label. The classic
	// text format this handler serves has no "info" type, and Prometheus
	// rejects the entire scrape on one. Uptime and the proxy count are their
	// own metrics (urnet_uptime_seconds, urnet_proxy_pool_size); as labels
	// they changed on every scrape and created a new series each time.
	proxyVersion := RequireVersion()
	writeGovernMetrics(&b)
	writeWindowMetrics(&b, connect.TransferWindowStatsNow())
	writeTlsCancellationMetrics(&b)
	writeEnforcementMetrics(&b)
	writeDiskBenchMetrics(&b)
	writeFamilyTransportMetrics(&b)
	writeH1PlusMetrics(&b)
	writePeerKeyCrosscheckMetrics(&b)

	fmt.Fprintf(&b, "# HELP urnet_info Provider identity: the version label, value always 1.\n")
	fmt.Fprintf(&b, "# TYPE urnet_info gauge\n")
	fmt.Fprintf(&b, "urnet_info{version=%s} 1\n", connect.PrometheusLabelValue(proxyVersion))
	// The TLS ClientHello new connections present and the Chrome release the
	// Chrome profile follows. A mode change or a binary upgrade starts a new
	// series, and nothing else varies, so the cardinality stays at one.
	tlsHello, tlsHelloChromeVersion := connect.TlsClientHelloInfo()
	fmt.Fprintf(&b, "# HELP urnet_tls_hello_info The TLS ClientHello new connections present (hello: chrome or go) and the Chrome release the Chrome profile follows (chrome_version), value always 1.\n")
	fmt.Fprintf(&b, "# TYPE urnet_tls_hello_info gauge\n")
	fmt.Fprintf(&b, "urnet_tls_hello_info{hello=%s,chrome_version=%s} 1\n", connect.PrometheusLabelValue(tlsHello), connect.PrometheusLabelValue(strconv.Itoa(tlsHelloChromeVersion)))

	writePlatformAuthMetrics(&b)

	// --- Startup diagnostics (crash/restart/upgrade) ---
	startupDiag.mu.Lock()
	wasClean := startupDiag.cleanShutdown
	prevVersion := startupDiag.previousVersion
	startupDiag.mu.Unlock()
	wasCleanStr := "0"
	if wasClean {
		wasCleanStr = "1"
	}
	restarted := "0"
	if !wasClean && prevVersion != "" {
		restarted = "1" // had a previous run that didn't shut down cleanly
	}
	upgraded := "0"
	if prevVersion != "" && prevVersion != proxyVersion {
		upgraded = "1"
	}
	fmt.Fprintf(&b, "# HELP urnet_startup_clean_shutdown Whether the previous shutdown was clean.\n")
	fmt.Fprintf(&b, "# TYPE urnet_startup_clean_shutdown gauge\n")
	fmt.Fprintf(&b, "urnet_startup_clean_shutdown %s\n", wasCleanStr)

	fmt.Fprintf(&b, "# HELP urnet_startup_restarted Whether the provider restarted (dirty or clean).\n")
	fmt.Fprintf(&b, "# TYPE urnet_startup_restarted gauge\n")
	fmt.Fprintf(&b, "urnet_startup_restarted %s\n", restarted)

	fmt.Fprintf(&b, "# HELP urnet_startup_upgraded Whether the version changed since last run.\n")
	fmt.Fprintf(&b, "# TYPE urnet_startup_upgraded gauge\n")
	fmt.Fprintf(&b, "urnet_startup_upgraded %s\n", upgraded)

	if prevVersion != "" {
		fmt.Fprintf(&b, "# HELP urnet_startup_previous_version Version before last upgrade.\n")
		fmt.Fprintf(&b, "# TYPE urnet_startup_previous_version gauge\n")
		fmt.Fprintf(&b, "urnet_startup_previous_version{version=%s} 1\n", connect.PrometheusLabelValue(prevVersion))
	}

	// --- Control socket commands ---
	fmt.Fprintf(&b, "# HELP urnet_control_commands_total Lifetime control socket commands acked.\n")
	fmt.Fprintf(&b, "# TYPE urnet_control_commands_total counter\n")
	fmt.Fprintf(&b, "urnet_control_commands_total{cmd=\"get\"} %d\n", controlCmdsGet.Load())
	fmt.Fprintf(&b, "urnet_control_commands_total{cmd=\"set\"} %d\n", controlCmdsSet.Load())
	fmt.Fprintf(&b, "urnet_control_commands_total{cmd=\"clear\"} %d\n", controlCmdsClear.Load())
	fmt.Fprintf(&b, "urnet_control_commands_total{cmd=\"any\"} %d\n", controlCmdsAcked.Load())

	// --- Proxy audit ---
	// Counts only; proxy addresses stay on the control socket. Emitted at zero
	// before the first tick so panels and alerts have a stable series.
	audit := proxyAuditStatusSnapshot()
	if audit == nil {
		audit = &proxyAuditStatus{}
	}
	b2i := func(v bool) int {
		if v {
			return 1
		}
		return 0
	}
	fmt.Fprintf(&b, "# HELP urnet_proxy_audit_acting 1 when proxy audit executes parks, 0 when it only observes.\n")
	fmt.Fprintf(&b, "# TYPE urnet_proxy_audit_acting gauge\n")
	fmt.Fprintf(&b, "urnet_proxy_audit_acting %d\n", b2i(audit.Acting))
	fmt.Fprintf(&b, "# HELP urnet_proxy_audit_parked Proxies the proxy audit engine is currently holding out.\n")
	fmt.Fprintf(&b, "# TYPE urnet_proxy_audit_parked gauge\n")
	fmt.Fprintf(&b, "urnet_proxy_audit_parked %d\n", len(audit.Parked))
	fmt.Fprintf(&b, "# HELP urnet_proxy_audit_would_park Proxies proxy audit would park now (observe mode).\n")
	fmt.Fprintf(&b, "# TYPE urnet_proxy_audit_would_park gauge\n")
	fmt.Fprintf(&b, "urnet_proxy_audit_would_park %d\n", audit.WouldPark)
	fmt.Fprintf(&b, "# HELP urnet_proxy_audit_distrusted 1 when the last pass tripped the correlated-failure breaker.\n")
	fmt.Fprintf(&b, "# TYPE urnet_proxy_audit_distrusted gauge\n")
	fmt.Fprintf(&b, "urnet_proxy_audit_distrusted %d\n", b2i(audit.Distrusted))
	fmt.Fprintf(&b, "# HELP urnet_proxy_audit_thin_pass 1 when too few proxies could be graded to trust the last pass.\n")
	fmt.Fprintf(&b, "# TYPE urnet_proxy_audit_thin_pass gauge\n")
	fmt.Fprintf(&b, "urnet_proxy_audit_thin_pass %d\n", b2i(audit.Thin))
	fmt.Fprintf(&b, "# HELP urnet_proxy_audit_parks_24h Parks counted against the rolling 24h budget.\n")
	fmt.Fprintf(&b, "# TYPE urnet_proxy_audit_parks_24h gauge\n")
	fmt.Fprintf(&b, "urnet_proxy_audit_parks_24h %d\n", audit.Parks24h)

	// --- Supervised background loops ---
	b.WriteString(supervisedLoopMetrics())

	packetRx, packetTx := connect.PrometheusBillablePacketTotals()
	fmt.Fprintf(&b, "# HELP urnet_billable_packets_total Billable IP packets across registered proxies by direction.\n")
	fmt.Fprintf(&b, "# TYPE urnet_billable_packets_total counter\n")
	fmt.Fprintf(&b, "urnet_billable_packets_total{dir=\"rx\"} %d\nurnet_billable_packets_total{dir=\"tx\"} %d\n", packetRx, packetTx)

	// --- IPv6 traffic share ---
	// The counter includes proxies that have left the pool, so a removal never
	// rewinds the series between scrapes.
	fam := connect.ProxyBandwidthFamilyTotalsMonotonic()
	fmt.Fprintf(&b, "# HELP urnet_traffic_v6_bytes_total IPv6 traffic bytes across proxies seen by this provider by kind and direction.\n")
	fmt.Fprintf(&b, "# TYPE urnet_traffic_v6_bytes_total counter\n")
	fmt.Fprintf(&b, "urnet_traffic_v6_bytes_total{kind=\"billable\",dir=\"rx\"} %d\n", fam.BillableRx)
	fmt.Fprintf(&b, "urnet_traffic_v6_bytes_total{kind=\"billable\",dir=\"tx\"} %d\n", fam.BillableTx)
	fmt.Fprintf(&b, "urnet_traffic_v6_bytes_total{kind=\"total\",dir=\"rx\"} %d\n", fam.TotalRx)
	fmt.Fprintf(&b, "urnet_traffic_v6_bytes_total{kind=\"total\",dir=\"tx\"} %d\n", fam.TotalTx)

	// --- clients' IPv6 dials through proxies ---
	capable, other := connect.ClientIpv6Dials()
	fmt.Fprintf(&b, "# HELP urnet_client_ipv6_dials_total Clients' IPv6 dials through a proxy by proxy class and result.\n")
	fmt.Fprintf(&b, "# TYPE urnet_client_ipv6_dials_total counter\n")
	for _, c := range []struct {
		class string
		n     connect.ClientIpv6DialCounts
	}{{"capable", capable}, {"other", other}} {
		fmt.Fprintf(&b, "urnet_client_ipv6_dials_total{proxy=\"%s\",result=\"ok\"} %d\n", c.class, c.n.OK)
		fmt.Fprintf(&b, "urnet_client_ipv6_dials_total{proxy=\"%s\",result=\"failed\"} %d\n", c.class, c.n.Failed)
	}
	fmt.Fprintf(&b, "# HELP urnet_client_ipv6_would_refuse_total Clients' IPv6 dials the former per-proxy rule would have refused.\n")
	fmt.Fprintf(&b, "# TYPE urnet_client_ipv6_would_refuse_total counter\n")
	fmt.Fprintf(&b, "urnet_client_ipv6_would_refuse_total{proxy=\"capable\"} %d\nurnet_client_ipv6_would_refuse_total{proxy=\"other\"} %d\n", capable.WouldRefuse, other.WouldRefuse)
	fmt.Fprintf(&b, "# HELP urnet_client_ipv6_rescued_total Refused-before dials that connected.\n")
	fmt.Fprintf(&b, "# TYPE urnet_client_ipv6_rescued_total counter\n")
	fmt.Fprintf(&b, "urnet_client_ipv6_rescued_total{proxy=\"capable\"} %d\nurnet_client_ipv6_rescued_total{proxy=\"other\"} %d\n", capable.Rescued, other.Rescued)

	// --- Lifetime persisted metrics ---
	if lm := lifetimeStore; lm != nil {
		pqe, clas, up, deny, recov, lost, bill := lm.Snapshot()
		fmt.Fprintf(&b, "# HELP urnet_lifetime_sessions_total Lifetime sessions opened (persists across restarts).\n")
		fmt.Fprintf(&b, "# TYPE urnet_lifetime_sessions_total counter\n")
		fmt.Fprintf(&b, "urnet_lifetime_sessions_total{encryption=\"pqe\"} %d\n", pqe)
		fmt.Fprintf(&b, "urnet_lifetime_sessions_total{encryption=\"classical\"} %d\n", clas)
		fmt.Fprintf(&b, "# HELP urnet_lifetime_peers_tls_only_total Lifetime finished TLS only peer visits (persists across restarts).\n")
		fmt.Fprintf(&b, "# TYPE urnet_lifetime_peers_tls_only_total counter\n")
		fmt.Fprintf(&b, "urnet_lifetime_peers_tls_only_total %d\n", lm.TLSOnlyTotal())

		fmt.Fprintf(&b, "# HELP urnet_lifetime_contracts_total Lifetime contract outcomes.\n")
		fmt.Fprintf(&b, "# TYPE urnet_lifetime_contracts_total counter\n")
		fmt.Fprintf(&b, "urnet_lifetime_contracts_total{result=\"acquired\"} %d\n", up)
		fmt.Fprintf(&b, "urnet_lifetime_contracts_total{result=\"denied\"} %d\n", deny)

		fmt.Fprintf(&b, "# HELP urnet_lifetime_proxies_total Lifetime proxy transitions.\n")
		fmt.Fprintf(&b, "# TYPE urnet_lifetime_proxies_total counter\n")
		fmt.Fprintf(&b, "urnet_lifetime_proxies_total{event=\"recovered\"} %d\n", recov)
		fmt.Fprintf(&b, "urnet_lifetime_proxies_total{event=\"lost\"} %d\n", lost)

		fmt.Fprintf(&b, "# HELP urnet_lifetime_billable_bytes_total Lifetime billable bytes transferred.\n")
		fmt.Fprintf(&b, "# TYPE urnet_lifetime_billable_bytes_total counter\n")
		fmt.Fprintf(&b, "urnet_lifetime_billable_bytes_total %d\n", bill)

		// What "lifetime" covers. Without this the counters above are
		// undatable: a freshly reset file and a two-year-old file look alike.
		if since, approx := lm.Started(); !since.IsZero() {
			approxVal := 0
			if approx {
				approxVal = 1
			}
			fmt.Fprintf(&b, "# HELP urnet_lifetime_start_timestamp_seconds When the lifetime counters began accumulating.\n")
			fmt.Fprintf(&b, "# TYPE urnet_lifetime_start_timestamp_seconds gauge\n")
			fmt.Fprintf(&b, "urnet_lifetime_start_timestamp_seconds %d\n", since.Unix())
			fmt.Fprintf(&b, "# HELP urnet_lifetime_start_approximate Whether the start predates tracking (1 = earlier history not recorded).\n")
			fmt.Fprintf(&b, "# TYPE urnet_lifetime_start_approximate gauge\n")
			fmt.Fprintf(&b, "urnet_lifetime_start_approximate %d\n", approxVal)
		}
	}

	// --- Persistent error counts (survive restarts) ---
	if errCounts := snapshotErrors(); errCounts != nil {
		fmt.Fprintf(&b, "# HELP urnet_lifetime_errors_total Persistent error counts by category (survive restarts).\n")
		fmt.Fprintf(&b, "# TYPE urnet_lifetime_errors_total counter\n")
		for _, cat := range slices.Sorted(maps.Keys(errCounts)) {
			fmt.Fprintf(&b, "urnet_lifetime_errors_total{category=%s} %d\n", connect.PrometheusLabelValue(string(cat)), errCounts[cat])
		}
	}

	// --- Hotswap decline/success counters (written by urnet-tools CLI) ---
	if hsCounts := readHotswapDeclinesFromDisk(); len(hsCounts) > 0 {
		fmt.Fprintf(&b, "# HELP urnet_hotswap_outcomes_total HotSwap attempt outcomes since last install.\n")
		fmt.Fprintf(&b, "# TYPE urnet_hotswap_outcomes_total counter\n")
		for _, reason := range slices.Sorted(maps.Keys(hsCounts)) {
			fmt.Fprintf(&b, "urnet_hotswap_outcomes_total{reason=%s} %d\n", connect.PrometheusLabelValue(reason), hsCounts[reason])
		}
	}

	// --- PQE session counts ---
	writePQESessionMetrics(&b, pqeTotalCounts())

	// --- Resource pressure ---
	pressure := currentPressure()
	fmt.Fprintf(&b, "# HELP urnet_pressure_score Resource pressure (0=ok, 1=emergency).\n")
	fmt.Fprintf(&b, "# TYPE urnet_pressure_score gauge\n")
	fmt.Fprintf(&b, "urnet_pressure_score %g\n", pressure)

	// --- DoH failures ---
	dohFails := connect.GetDohFailureTotal()
	fmt.Fprintf(&b, "# HELP urnet_doh_failures_total DNS-over-HTTPS failures.\n")
	fmt.Fprintf(&b, "# TYPE urnet_doh_failures_total counter\n")
	fmt.Fprintf(&b, "urnet_doh_failures_total %d\n", dohFails)
	fmt.Fprintf(&b, "# HELP urnet_doh_plain_dns_fallback_total Names resolved by plain DNS because no DoH server responded.\n")
	fmt.Fprintf(&b, "# TYPE urnet_doh_plain_dns_fallback_total counter\n")
	fmt.Fprintf(&b, "urnet_doh_plain_dns_fallback_total %d\n", connect.GetDohPlainDnsFallbackTotal())

	// Grade summaries are refreshed by the vitals loop, never per scrape.
	b.WriteString(proxyStateMetricsForScrape())
	urlState, urlErr := readProxyURLState()

	// Report live UDP and IPv6 coverage independently of the proxy state file.
	held := trimHeldSnapshot()
	_, _, _, _, _, online, proxied := connect.ProxyHealthSnapshotWithIdentities(held)
	if proxied {
		writeUDPProxyMetrics(&b, globalProxyUDPCheck.coverage(online, time.Now()))
		writeIPv6ProxyMetrics(&b, globalProxyUDPCheck.ipv6Coverage(online, time.Now()))
		writeProxyIPv6TransportMetrics(&b)
	}

	// --- URL proxy grades ---
	if urlErr == nil && urlState != nil {
		var urlUngraded int
		urlGradeDist := map[string]int{"A": 0, "B": 0, "C": 0, "D": 0, "F": 0}
		for _, entry := range urlState.Cache {
			if entry.Graded {
				tier := proxyGradeTier(entry.Score)
				urlGradeDist[tier]++
			} else {
				urlUngraded++
			}
		}
		fmt.Fprintf(&b, "# HELP urnet_url_proxy_grades URL proxy grade distribution.\n")
		fmt.Fprintf(&b, "# TYPE urnet_url_proxy_grades gauge\n")
		for _, tier := range slices.Sorted(maps.Keys(urlGradeDist)) {
			fmt.Fprintf(&b, "urnet_url_proxy_grades{tier=%s} %d\n", connect.PrometheusLabelValue(tier), urlGradeDist[tier])
		}
		fmt.Fprintf(&b, "# HELP urnet_url_proxy_ungraded URL proxies not yet graded.\n")
		fmt.Fprintf(&b, "# TYPE urnet_url_proxy_ungraded gauge\n")
		fmt.Fprintf(&b, "urnet_url_proxy_ungraded %d\n", urlUngraded)
	}

	// --- Restart reason and process resources ---
	startupDiag.mu.Lock()
	reason := startupDiag.restartReason
	startupDiag.mu.Unlock()
	writeNodeGauges(&b, reason, collectResources())
	writeResourceSignalGauges(&b, readBaselineGC(time.Now()), readBaselineNet())

	// --- Extender serving role ---
	b.WriteString(extenderRoleMetricsText())

	// --- Provider path discovery ---
	b.WriteString(connect.PathDiscoveryMetricsText())

	// --- Provider contract discovery ---
	b.WriteString(contractDiscoveryMetricsText())

	return b.String()
}

// writeUDPProxyMetrics writes the UDP proxy metrics to a string builder.
func writeUDPProxyMetrics(b *strings.Builder, cov *SnapshotProxyUDP) {
	fmt.Fprintf(b, "# HELP urnet_proxy_udp_proxies Online proxies by cached UDP check result.\n")
	fmt.Fprintf(b, "# TYPE urnet_proxy_udp_proxies gauge\n")
	fmt.Fprintf(b, "urnet_proxy_udp_proxies{state=\"ok\"} %d\n", cov.OK)
	fmt.Fprintf(b, "urnet_proxy_udp_proxies{state=\"no_relay\"} %d\n", cov.NoRelay)
	fmt.Fprintf(b, "urnet_proxy_udp_proxies{state=\"mismatch\"} %d\n", cov.Mismatch)
	fmt.Fprintf(b, "urnet_proxy_udp_proxies{state=\"unknown\"} %d\n", cov.Unknown)
	fmt.Fprintf(b, "urnet_proxy_udp_proxies{state=\"unchecked\"} %d\n", cov.Unchecked)
}

// writeIPv6ProxyMetrics writes proxy IPv6 capability and relay metrics to a string builder.
func writeIPv6ProxyMetrics(b *strings.Builder, cov *SnapshotProxyIPv6) {
	if cov == nil {
		return
	}
	fmt.Fprintf(b, "# HELP urnet_proxy_ipv6_proxies Online proxies by cached IPv6 capability result.\n")
	fmt.Fprintf(b, "# TYPE urnet_proxy_ipv6_proxies gauge\n")
	fmt.Fprintf(b, "urnet_proxy_ipv6_proxies{state=\"yes\"} %d\n", cov.Yes)
	fmt.Fprintf(b, "urnet_proxy_ipv6_proxies{state=\"no\"} %d\n", cov.No)
	fmt.Fprintf(b, "urnet_proxy_ipv6_proxies{state=\"unknown\"} %d\n", cov.Unknown)
	fmt.Fprintf(b, "urnet_proxy_ipv6_proxies{state=\"not_probed_yet\"} %d\n", cov.NotProbed)

	fmt.Fprintf(b, "# HELP urnet_proxy_ipv6_udp_proxies Online IPv6 proxies by cached UDP relay result.\n")
	fmt.Fprintf(b, "# TYPE urnet_proxy_ipv6_udp_proxies gauge\n")
	fmt.Fprintf(b, "urnet_proxy_ipv6_udp_proxies{state=\"yes\"} %d\n", cov.UDPYes)
	fmt.Fprintf(b, "urnet_proxy_ipv6_udp_proxies{state=\"no\"} %d\n", cov.UDPNo)
	fmt.Fprintf(b, "urnet_proxy_ipv6_udp_proxies{state=\"unknown\"} %d\n", cov.UDPUnknown)

	fmt.Fprintf(b, "# HELP urnet_proxy_ipv6_probes_total Number of proxy IPv6 capability probes run.\n")
	fmt.Fprintf(b, "# TYPE urnet_proxy_ipv6_probes_total counter\n")
	fmt.Fprintf(b, "urnet_proxy_ipv6_probes_total %d\n", cov.Probes)
}

// writeNodeGauges emits the restart-reason and resource gauges. Resource
// figures the platform cannot supply (zero) are left out rather than exported
// as 0, so a missing series means unknown.
func writeNodeGauges(b *strings.Builder, reason string, res SnapshotResources) {
	if reason != "" {
		fmt.Fprintf(b, "# HELP urnet_restart_reason Why the provider last started: 1 for the current reason only.\n")
		fmt.Fprintf(b, "# TYPE urnet_restart_reason gauge\n")
		fmt.Fprintf(b, "urnet_restart_reason{reason=%s} 1\n", connect.PrometheusLabelValue(reason))
	}
	if res.MemLimitBytes > 0 {
		fmt.Fprintf(b, "# HELP urnet_mem_limit_bytes Go memory limit in effect, absent when none is set.\n")
		fmt.Fprintf(b, "# TYPE urnet_mem_limit_bytes gauge\n")
		fmt.Fprintf(b, "urnet_mem_limit_bytes %d\n", res.MemLimitBytes)
	}
	if res.CPUSeconds > 0 {
		fmt.Fprintf(b, "# HELP urnet_cpu_seconds_total CPU time the provider process has used, user plus system.\n")
		fmt.Fprintf(b, "# TYPE urnet_cpu_seconds_total counter\n")
		fmt.Fprintf(b, "urnet_cpu_seconds_total %.3f\n", res.CPUSeconds)
	}
	if res.RSSBytes > 0 {
		fmt.Fprintf(b, "# HELP urnet_rss_bytes Resident set size of the provider process (Linux).\n")
		fmt.Fprintf(b, "# TYPE urnet_rss_bytes gauge\n")
		fmt.Fprintf(b, "urnet_rss_bytes %d\n", res.RSSBytes)
	}
	if res.OpenFDs > 0 {
		fmt.Fprintf(b, "# HELP urnet_open_fds Open file descriptors of the provider process (Linux).\n")
		fmt.Fprintf(b, "# TYPE urnet_open_fds gauge\n")
		fmt.Fprintf(b, "urnet_open_fds %d\n", res.OpenFDs)
	}
	if res.FDLimit > 0 {
		fmt.Fprintf(b, "# HELP urnet_fd_limit Soft file descriptor limit of the provider process (Linux).\n")
		fmt.Fprintf(b, "# TYPE urnet_fd_limit gauge\n")
		fmt.Fprintf(b, "urnet_fd_limit %d\n", res.FDLimit)
	}
}

// renderProxyStateMetrics builds the credential-free grade summary once per refresh.
func renderProxyStateMetrics(state *ProxyState) string {
	var b strings.Builder
	if state != nil {
		fmt.Fprintf(&b, "# HELP urnet_proxies_known Proxies in the provider's proxy state.\n")
		fmt.Fprintf(&b, "# TYPE urnet_proxies_known gauge\n")
		fmt.Fprintf(&b, "urnet_proxies_known %d\n", len(state.Proxies))

		gradeDist := map[string]int{"A": 0, "B": 0, "C": 0, "D": 0, "F": 0, "pending": 0, "ungraded": 0}
		healthDist := map[string]int{"up": 0}
		live := connect.ProxyHealthByKey()
		var totalAuthFailures int64
		var recentlyGraded, staleGraded int
		cutoff := time.Now().Add(-time.Hour)
		for key, entry := range state.Proxies {
			if entry.Pending {
				gradeDist["pending"]++
			} else if entry.Graded {
				tier := proxyGradeTier(entry.Score)
				gradeDist[tier]++
			} else {
				gradeDist["ungraded"]++
			}
			// proxy.state can predate this process or the latest transition.
			health := entry.Health
			if current, ok := live[key]; ok {
				health = current.Health
			} else if health == "up" {
				health = "last_known_up"
			}
			healthDist[health]++
			totalAuthFailures += entry.AuthFailures
			if entry.Graded && !entry.LastGraded.IsZero() {
				if entry.LastGraded.After(cutoff) {
					recentlyGraded++
				} else {
					staleGraded++
				}
			}
		}
		fmt.Fprintf(&b, "# HELP urnet_proxy_grades Count by grade tier.\n")
		fmt.Fprintf(&b, "# TYPE urnet_proxy_grades gauge\n")
		for _, tier := range slices.Sorted(maps.Keys(gradeDist)) {
			fmt.Fprintf(&b, "urnet_proxy_grades{tier=%s} %d\n", connect.PrometheusLabelValue(tier), gradeDist[tier])
		}

		fmt.Fprintf(&b, "# HELP urnet_proxy_health Known proxies by live health, with saved-only up grades under last_known_up.\n")
		fmt.Fprintf(&b, "# TYPE urnet_proxy_health gauge\n")
		for _, health := range slices.Sorted(maps.Keys(healthDist)) {
			fmt.Fprintf(&b, "urnet_proxy_health{status=%s} %d\n", connect.PrometheusLabelValue(health), healthDist[health])
		}

		fmt.Fprintf(&b, "# HELP urnet_proxy_graded_recent Proxies graded in last hour.\n")
		fmt.Fprintf(&b, "# TYPE urnet_proxy_graded_recent gauge\n")
		fmt.Fprintf(&b, "urnet_proxy_graded_recent %d\n", recentlyGraded)

		fmt.Fprintf(&b, "# HELP urnet_proxy_graded_stale Proxies with stale grade.\n")
		fmt.Fprintf(&b, "# TYPE urnet_proxy_graded_stale gauge\n")
		fmt.Fprintf(&b, "urnet_proxy_graded_stale %d\n", staleGraded)

		// A sum over the proxies currently in state: removing a proxy drops
		// it, so this is a gauge, not a counter.
		fmt.Fprintf(&b, "# HELP urnet_proxy_auth_failures Auth failures summed over the proxies currently in state.\n")
		fmt.Fprintf(&b, "# TYPE urnet_proxy_auth_failures gauge\n")
		fmt.Fprintf(&b, "urnet_proxy_auth_failures %d\n", totalAuthFailures)
	}

	return b.String()
}
