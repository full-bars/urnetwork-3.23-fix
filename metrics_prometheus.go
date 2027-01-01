package connect

import (
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"runtime/metrics"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// prometheusCounters holds cumulative counters that the Prometheus /metrics
// handler reads. The connect package increments them from hot paths; the
// provider package can also push via the exported functions.
type prometheusCounters struct {
	errorsTotal       map[ErrorCategory]*atomic.Int64
	contractsIn       atomic.Int64 // contracts acquired
	contractsOut      atomic.Int64 // contracts denied
	clientLimitCloses atomic.Int64
	bytesIn           atomic.Int64
	bytesOut          atomic.Int64
	startTime         time.Time

	mu        sync.Mutex
	once      sync.Once
	trafficMu sync.Mutex
	traffic   trafficCounterTracker
	series    *proxySeriesSelector // guarded by trafficMu
}

// trafficCounterTracker retains observed traffic from proxies that leave.
// A new process starts a new tracker. The lifetime store has different reset
// semantics and can be reset independently by an operator.
type trafficCounterTracker struct {
	previous map[*ProxyBandwidth]trafficObservation
	scrape   uint64
	total    [6]uint64
}

const trafficRetentionScrapes = 16

type trafficObservation struct {
	values   [6]uint64
	lastSeen uint64
}

func (t *trafficCounterTracker) observe(entries map[string]*ProxyBandwidth) [6]uint64 {
	if t.previous == nil {
		t.previous = make(map[*ProxyBandwidth]trafficObservation)
	}
	t.scrape++
	for key, previous := range t.previous {
		if t.scrape-previous.lastSeen > trafficRetentionScrapes {
			delete(t.previous, key)
		}
	}
	for _, bw := range entries {
		current := [6]uint64{
			bw.BillableRx.Load() - min(bw.BillableRx.Load(), bw.inheritedBillableRx),
			bw.BillableTx.Load() - min(bw.BillableTx.Load(), bw.inheritedBillableTx),
			bw.TotalRx.Load() - min(bw.TotalRx.Load(), bw.inheritedMovedRx),
			bw.TotalTx.Load() - min(bw.TotalTx.Load(), bw.inheritedMovedTx),
			bw.BillableRxPackets.Load(), bw.BillableTxPackets.Load(),
		}
		source := bw.snapshotSource
		if source == nil {
			source = bw
		}
		previous, exists := t.previous[source]
		for i, value := range current {
			delta := value
			if exists && value >= previous.values[i] {
				delta -= previous.values[i]
			}
			t.total[i] += delta
		}
		t.previous[source] = trafficObservation{values: current, lastSeen: t.scrape}
	}
	return t.total
}

// selectProxySeries reads billable totals and updates the proxy series selector
// under trafficMu so concurrent uncached scrapes cannot apply an older sample
// after a newer one.
func (pc *prometheusCounters) selectProxySeries(now time.Time, read func() map[string]uint64, limit int) (map[string]bool, proxySeriesStats) {
	pc.trafficMu.Lock()
	defer pc.trafficMu.Unlock()
	billableTotals := read()
	if pc.series == nil {
		pc.series = newProxySeriesSelector()
	}
	return pc.series.selectKeys(now, billableTotals, limit)
}

// PrometheusBillablePacketTotals returns the most recent scrape's accumulated
// packet totals for the provider's extra metrics callback.
func PrometheusBillablePacketTotals() (uint64, uint64) {
	globalProm.trafficMu.Lock()
	defer globalProm.trafficMu.Unlock()
	return globalProm.traffic.total[4], globalProm.traffic.total[5]
}

var globalProm = &prometheusCounters{
	errorsTotal: map[ErrorCategory]*atomic.Int64{
		ErrorTransport: {},
		ErrorIP:        {},
		ErrorProxy:     {},
		ErrorWebRTC:    {},
		ErrorAuth:      {},
		ErrorWorker:    {},
		ErrorControl:   {},
	},
	startTime: time.Now(),
}

func init() { globalProm.initErrors() }

func (pc *prometheusCounters) initErrors() {
	pc.once.Do(func() {
		pc.mu.Lock()
		defer pc.mu.Unlock()
		for cat := range pc.errorsTotal {
			pc.errorsTotal[cat] = &atomic.Int64{}
		}
	})
}

// IncrError increments the cumulative error counter for a category.
func IncrError(cat ErrorCategory) {
	globalProm.initErrors()
	if c, ok := globalProm.errorsTotal[cat]; ok {
		c.Add(1)
	}
}

// IncrContractAcquired increments the contract-acquired counter.
func IncrContractAcquired() { globalProm.contractsIn.Add(1) }

// IncrContractDenied increments the contract-denied counter.
func IncrContractDenied() { globalProm.contractsOut.Add(1) }

// ContractsAcquiredTotal returns the number of contracts acquired so far, the
// value exported as urnet_contracts_total{result="acquired"}.
func ContractsAcquiredTotal() int64 { return globalProm.contractsIn.Load() }

// IncrClientLimitClose records a platform close caused by the client limit.
func IncrClientLimitClose() { globalProm.clientLimitCloses.Add(1) }

// ExtraMetricsProvider is set by the provider package to inject metrics
// that only the provider has access to (PQE counts, grades, churn, etc.).
// Called on every /metrics scrape. Return nil to skip extra metrics.
type ExtraMetricsProvider func() string

var extraMetricsMu sync.RWMutex
var extraMetricsProvider ExtraMetricsProvider

// SetExtraMetricsProvider registers the provider-side callback.
func SetExtraMetricsProvider(fn ExtraMetricsProvider) {
	extraMetricsMu.Lock()
	defer extraMetricsMu.Unlock()
	extraMetricsProvider = fn
}

// PrometheusHandler returns an http.Handler that serves metrics in
// Prometheus text format (no library required).
func PrometheusHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		writeMetricsBody(w, r, getMetricsBody())
	})
}

// getMetricsBody returns a fresh or cached rendered scrape. The cache mutex is
// released before the caller writes the HTTP response so a slow client cannot
// stall other scrapes.
func getMetricsBody() string {
	ttl := metricsCacheTTL()
	if ttl <= 0 {
		globalMetricsCache.invalidate()
		return renderPrometheusMetrics()
	}
	globalMetricsCache.mu.Lock()
	defer globalMetricsCache.mu.Unlock()
	if body, ok := globalMetricsCache.fresh(time.Now(), ttl); ok {
		return body
	}
	body := renderPrometheusMetrics()
	globalMetricsCache.store(time.Now(), body)
	return body
}

func renderPrometheusMetrics() string {
	var b strings.Builder
	uptime := time.Since(globalProm.startTime).Seconds()

	// --- Uptime ---
	fmt.Fprintf(&b, "# HELP urnet_uptime_seconds Provider uptime in seconds.\n")
	fmt.Fprintf(&b, "# TYPE urnet_uptime_seconds gauge\n")
	fmt.Fprintf(&b, "urnet_uptime_seconds %g\n", uptime)

	// Process start time: the fixed point that tells a scrape-side consumer
	// the provider restarted. Only uptime moves with the clock, and after a
	// restart the cumulative counters continue from the persisted value, so
	// without this a rate() over the restart boundary reads the whole
	// restored total as traffic from this process.
	fmt.Fprintf(&b, "# HELP urnet_process_start_time_seconds Unix time the provider process started.\n")
	fmt.Fprintf(&b, "# TYPE urnet_process_start_time_seconds gauge\n")
	fmt.Fprintf(&b, "urnet_process_start_time_seconds %d\n", globalProm.startTime.Unix())

	// --- Active connections ---
	fmt.Fprintf(&b, "# HELP urnet_connections_active Currently active connections.\n")
	fmt.Fprintf(&b, "# TYPE urnet_connections_active gauge\n")
	fmt.Fprintf(&b, "urnet_connections_active %d\n", ActiveConnectionCount())

	writeApiRouteMetrics(&b, ApiRouteStats())
	writeProxyH3Metrics(&b)
	writeH3FailureMetrics(&b)

	// --- Transport modes: what H1 and H3 each carried ---
	modeStats := TransportModeStats()
	fmt.Fprintf(&b, "# HELP urnet_transport_frames_total Payload frames carried by each platform transport mode (keepalives excluded).\n")
	fmt.Fprintf(&b, "# TYPE urnet_transport_frames_total counter\n")
	fmt.Fprintf(&b, "urnet_transport_frames_total{mode=\"h1\",dir=\"tx\"} %d\n", modeStats.H1FramesTx)
	fmt.Fprintf(&b, "urnet_transport_frames_total{mode=\"h1\",dir=\"rx\"} %d\n", modeStats.H1FramesRx)
	fmt.Fprintf(&b, "urnet_transport_frames_total{mode=\"h1_websocket\",dir=\"tx\"} %d\n", modeStats.H1WebSocketFramesTx)
	fmt.Fprintf(&b, "urnet_transport_frames_total{mode=\"h1_websocket\",dir=\"rx\"} %d\n", modeStats.H1WebSocketFramesRx)
	fmt.Fprintf(&b, "urnet_transport_frames_total{mode=\"h1_plus\",dir=\"tx\"} %d\n", modeStats.H1PlusFramesTx)
	fmt.Fprintf(&b, "urnet_transport_frames_total{mode=\"h1_plus\",dir=\"rx\"} %d\n", modeStats.H1PlusFramesRx)
	fmt.Fprintf(&b, "urnet_transport_frames_total{mode=\"h3\",dir=\"tx\"} %d\n", modeStats.H3FramesTx)
	fmt.Fprintf(&b, "urnet_transport_frames_total{mode=\"h3\",dir=\"rx\"} %d\n", modeStats.H3FramesRx)
	for _, pt := range []struct {
		mode string
		snap PtModeSnapshot
	}{{"h3dns", modeStats.Dns}, {"h3dnspump", modeStats.DnsPump}} {
		fmt.Fprintf(&b, "urnet_transport_frames_total{mode=\"%s\",dir=\"tx\"} %d\n", pt.mode, pt.snap.FramesTx)
		fmt.Fprintf(&b, "urnet_transport_frames_total{mode=\"%s\",dir=\"rx\"} %d\n", pt.mode, pt.snap.FramesRx)
	}
	fmt.Fprintf(&b, "# HELP urnet_transport_payload_bytes_total Payload bytes carried by each platform transport mode, before framing.\n")
	fmt.Fprintf(&b, "# TYPE urnet_transport_payload_bytes_total counter\n")
	fmt.Fprintf(&b, "urnet_transport_payload_bytes_total{mode=\"h1\",dir=\"tx\"} %d\n", modeStats.H1BytesTx)
	fmt.Fprintf(&b, "urnet_transport_payload_bytes_total{mode=\"h1\",dir=\"rx\"} %d\n", modeStats.H1BytesRx)
	fmt.Fprintf(&b, "urnet_transport_payload_bytes_total{mode=\"h1_websocket\",dir=\"tx\"} %d\n", modeStats.H1WebSocketBytesTx)
	fmt.Fprintf(&b, "urnet_transport_payload_bytes_total{mode=\"h1_websocket\",dir=\"rx\"} %d\n", modeStats.H1WebSocketBytesRx)
	fmt.Fprintf(&b, "urnet_transport_payload_bytes_total{mode=\"h1_plus\",dir=\"tx\"} %d\n", modeStats.H1PlusBytesTx)
	fmt.Fprintf(&b, "urnet_transport_payload_bytes_total{mode=\"h1_plus\",dir=\"rx\"} %d\n", modeStats.H1PlusBytesRx)
	fmt.Fprintf(&b, "urnet_transport_payload_bytes_total{mode=\"h3\",dir=\"tx\"} %d\n", modeStats.H3BytesTx)
	fmt.Fprintf(&b, "urnet_transport_payload_bytes_total{mode=\"h3\",dir=\"rx\"} %d\n", modeStats.H3BytesRx)
	for _, pt := range []struct {
		mode string
		snap PtModeSnapshot
	}{{"h3dns", modeStats.Dns}, {"h3dnspump", modeStats.DnsPump}} {
		fmt.Fprintf(&b, "urnet_transport_payload_bytes_total{mode=\"%s\",dir=\"tx\"} %d\n", pt.mode, pt.snap.BytesTx)
		fmt.Fprintf(&b, "urnet_transport_payload_bytes_total{mode=\"%s\",dir=\"rx\"} %d\n", pt.mode, pt.snap.BytesRx)
	}
	fmt.Fprintf(&b, "# HELP urnet_transport_direct_h1_frames_total Payload frames carried by H1 for the direct identity only, the fair comparison for H3.\n")
	fmt.Fprintf(&b, "# TYPE urnet_transport_direct_h1_frames_total counter\n")
	fmt.Fprintf(&b, "urnet_transport_direct_h1_frames_total{dir=\"tx\"} %d\n", modeStats.H1DirectFramesTx)
	fmt.Fprintf(&b, "urnet_transport_direct_h1_frames_total{dir=\"rx\"} %d\n", modeStats.H1DirectFramesRx)
	fmt.Fprintf(&b, "# HELP urnet_transport_direct_h1_payload_bytes_total Payload bytes carried by H1 for the direct identity only.\n")
	fmt.Fprintf(&b, "# TYPE urnet_transport_direct_h1_payload_bytes_total counter\n")
	fmt.Fprintf(&b, "urnet_transport_direct_h1_payload_bytes_total{dir=\"tx\"} %d\n", modeStats.H1DirectBytesTx)
	fmt.Fprintf(&b, "urnet_transport_direct_h1_payload_bytes_total{dir=\"rx\"} %d\n", modeStats.H1DirectBytesRx)
	fmt.Fprintf(&b, "# HELP urnet_h3_up H3 connections up now.\n")
	fmt.Fprintf(&b, "# TYPE urnet_h3_up gauge\n")
	fmt.Fprintf(&b, "urnet_h3_up %d\n", modeStats.H3Up)
	fmt.Fprintf(&b, "# HELP urnet_h3_connect_attempts_total H3 connect attempts.\n")
	fmt.Fprintf(&b, "# TYPE urnet_h3_connect_attempts_total counter\n")
	fmt.Fprintf(&b, "urnet_h3_connect_attempts_total %d\n", modeStats.H3Attempts)
	fmt.Fprintf(&b, "# HELP urnet_h3_connects_total H3 connections that authenticated.\n")
	fmt.Fprintf(&b, "# TYPE urnet_h3_connects_total counter\n")
	fmt.Fprintf(&b, "urnet_h3_connects_total %d\n", modeStats.H3Connects)
	fmt.Fprintf(&b, "# HELP urnet_h3_connect_failures_total H3 connect attempts that failed.\n")
	fmt.Fprintf(&b, "# TYPE urnet_h3_connect_failures_total counter\n")
	fmt.Fprintf(&b, "urnet_h3_connect_failures_total %d\n", modeStats.H3ConnectFailures)
	fmt.Fprintf(&b, "# HELP urnet_h3_drops_total H3 connections that ended while the transport was still wanted.\n")
	fmt.Fprintf(&b, "# TYPE urnet_h3_drops_total counter\n")
	fmt.Fprintf(&b, "urnet_h3_drops_total %d\n", modeStats.H3Drops)
	// WhoDis DNS and the DNS pump run through the same code as H3 but are
	// their own modes. Auto mode does not start them, so these stay zero
	// unless a transport is built with one of those target modes.
	ptRows := []struct {
		mode string
		snap PtModeSnapshot
	}{{"h3dns", modeStats.Dns}, {"h3dnspump", modeStats.DnsPump}}
	// each family is one contiguous block: HELP, TYPE, then its samples. The
	// header is written out literally so the dashboard lint, which scans this
	// source for "# TYPE urnet_..." lines, still sees every family.
	ptFamily := func(header, name string, value func(PtModeSnapshot) int64) {
		b.WriteString(header)
		for _, pt := range ptRows {
			fmt.Fprintf(&b, "%s{mode=\"%s\"} %d\n", name, pt.mode, value(pt.snap))
		}
	}
	ptFamily("# HELP urnet_transport_pt_up Packet-translation (DNS and DNS pump) transport connections up now.\n"+
		"# TYPE urnet_transport_pt_up gauge\n", "urnet_transport_pt_up",
		func(m PtModeSnapshot) int64 { return m.Up })
	ptFamily("# HELP urnet_transport_pt_connect_attempts_total Packet-translation transport connect attempts.\n"+
		"# TYPE urnet_transport_pt_connect_attempts_total counter\n", "urnet_transport_pt_connect_attempts_total",
		func(m PtModeSnapshot) int64 { return int64(m.Attempts) })
	ptFamily("# HELP urnet_transport_pt_connects_total Packet-translation transport connections that authenticated.\n"+
		"# TYPE urnet_transport_pt_connects_total counter\n", "urnet_transport_pt_connects_total",
		func(m PtModeSnapshot) int64 { return int64(m.Connects) })
	ptFamily("# HELP urnet_transport_pt_connect_failures_total Packet-translation transport connect attempts that failed.\n"+
		"# TYPE urnet_transport_pt_connect_failures_total counter\n", "urnet_transport_pt_connect_failures_total",
		func(m PtModeSnapshot) int64 { return int64(m.ConnectFailures) })
	ptFamily("# HELP urnet_transport_pt_drops_total Packet-translation transport connections that ended while still wanted.\n"+
		"# TYPE urnet_transport_pt_drops_total counter\n", "urnet_transport_pt_drops_total",
		func(m PtModeSnapshot) int64 { return int64(m.Drops) })

	// --- H3 DATAGRAM: did the server take the offer, and what arrived ---
	dg := H3DatagramCounters()
	fmt.Fprintf(&b, "# HELP urnet_h3_datagram_offered_total H3 connections that offered QUIC DATAGRAM.\n")
	fmt.Fprintf(&b, "# TYPE urnet_h3_datagram_offered_total counter\n")
	fmt.Fprintf(&b, "urnet_h3_datagram_offered_total %d\n", dg.Offered)
	fmt.Fprintf(&b, "# HELP urnet_h3_datagram_accepted_total H3 connections where the server accepted DATAGRAM.\n")
	fmt.Fprintf(&b, "# TYPE urnet_h3_datagram_accepted_total counter\n")
	fmt.Fprintf(&b, "urnet_h3_datagram_accepted_total %d\n", dg.Accepted)
	fmt.Fprintf(&b, "# HELP urnet_h3_datagram_rx_messages_total Messages received over DATAGRAM.\n")
	fmt.Fprintf(&b, "# TYPE urnet_h3_datagram_rx_messages_total counter\n")
	fmt.Fprintf(&b, "urnet_h3_datagram_rx_messages_total %d\n", dg.RxMessages)
	fmt.Fprintf(&b, "# HELP urnet_h3_datagram_rx_bytes_total Bytes of messages received over DATAGRAM.\n")
	fmt.Fprintf(&b, "# TYPE urnet_h3_datagram_rx_bytes_total counter\n")
	fmt.Fprintf(&b, "urnet_h3_datagram_rx_bytes_total %d\n", dg.RxBytes)
	fmt.Fprintf(&b, "# HELP urnet_h3_datagram_rx_dropped_total Received DATAGRAM messages dropped because the receive route was full.\n")
	fmt.Fprintf(&b, "# TYPE urnet_h3_datagram_rx_dropped_total counter\n")
	fmt.Fprintf(&b, "urnet_h3_datagram_rx_dropped_total %d\n", dg.RxDrops)
	fmt.Fprintf(&b, "# HELP urnet_h3_datagram_tx_messages_total Messages sent over DATAGRAM.\n")
	fmt.Fprintf(&b, "# TYPE urnet_h3_datagram_tx_messages_total counter\n")
	fmt.Fprintf(&b, "urnet_h3_datagram_tx_messages_total %d\n", dg.TxMessages)
	fmt.Fprintf(&b, "# HELP urnet_h3_datagram_tx_bytes_total Bytes of messages sent over DATAGRAM.\n")
	fmt.Fprintf(&b, "# TYPE urnet_h3_datagram_tx_bytes_total counter\n")
	fmt.Fprintf(&b, "urnet_h3_datagram_tx_bytes_total %d\n", dg.TxBytes)
	fmt.Fprintf(&b, "# HELP urnet_h3_datagram_tx_stream_messages_total Messages sent on the reliable stream of a connection that negotiated DATAGRAM.\n")
	fmt.Fprintf(&b, "# TYPE urnet_h3_datagram_tx_stream_messages_total counter\n")
	fmt.Fprintf(&b, "urnet_h3_datagram_tx_stream_messages_total %d\n", dg.TxStreamMessages)
	fmt.Fprintf(&b, "# HELP urnet_h3_datagram_tx_errors_total DATAGRAM send errors.\n")
	fmt.Fprintf(&b, "# TYPE urnet_h3_datagram_tx_errors_total counter\n")
	fmt.Fprintf(&b, "urnet_h3_datagram_tx_errors_total %d\n", dg.TxErrors)
	fmt.Fprintf(&b, "# HELP urnet_h3_datagram_blackholes_total Connections whose datagram send was switched off because datagrams went out and none came back.\n")
	fmt.Fprintf(&b, "# TYPE urnet_h3_datagram_blackholes_total counter\n")
	fmt.Fprintf(&b, "urnet_h3_datagram_blackholes_total %d\n", dg.Blackholes)
	fmt.Fprintf(&b, "# HELP urnet_h3_datagram_rx_rejected_total DATAGRAMs refused by the datagram layer.\n")
	fmt.Fprintf(&b, "# TYPE urnet_h3_datagram_rx_rejected_total counter\n")
	fmt.Fprintf(&b, "urnet_h3_datagram_rx_rejected_total{reason=\"malformed\"} %d\n", dg.RxMalformed)
	fmt.Fprintf(&b, "urnet_h3_datagram_rx_rejected_total{reason=\"duplicate\"} %d\n", dg.RxDuplicate)
	fmt.Fprintf(&b, "urnet_h3_datagram_rx_rejected_total{reason=\"checksum\"} %d\n", dg.RxChecksum)

	fmt.Fprintf(&b, "# HELP urnet_client_limit_closes_total Platform closes due to the client limit.\n# TYPE urnet_client_limit_closes_total counter\nurnet_client_limit_closes_total %d\n", globalProm.clientLimitCloses.Load())

	// Saved grades overlap pool states, so keep them out of pool_size.
	fmt.Fprintf(&b, "# HELP urnet_proxy_saved_unreached Startup proxies previously up but not reached this process.\n# TYPE urnet_proxy_saved_unreached gauge\nurnet_proxy_saved_unreached %d\n", SavedProxyUnreached())
	// --- Proxy pool (from ProxyHealthSnapshot) ---
	globalProm.trafficMu.Lock()
	up, dead, degraded, bandwidth, connecting := ProxyHealthSnapshot()
	trafficTotals := globalProm.traffic.observe(bandwidth)
	globalProm.trafficMu.Unlock()
	fmt.Fprintf(&b, "# HELP urnet_proxy_pool_size Proxy pool composition.\n")
	fmt.Fprintf(&b, "# TYPE urnet_proxy_pool_size gauge\n")
	fmt.Fprintf(&b, "urnet_proxy_pool_size{status=\"up\"} %d\n", up)
	fmt.Fprintf(&b, "urnet_proxy_pool_size{status=\"dead\"} %d\n", len(dead))
	fmt.Fprintf(&b, "urnet_proxy_pool_size{status=\"degraded\"} %d\n", len(degraded))
	fmt.Fprintf(&b, "urnet_proxy_pool_size{status=\"connecting\"} %d\n", len(connecting))

	// --- Per-proxy bandwidth + provider aggregates ---
	// Each family is one contiguous block: HELP, TYPE, then its samples.
	// The text format requires that, and strict parsers reject samples of
	// one family interleaved with another's. Sorted keys keep the output
	// stable between scrapes.
	keys := make([]string, 0, len(bandwidth))
	for key := range bandwidth {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var proxyBytes, proxyBillable, proxyClients, proxyAge strings.Builder
	var totalClients int64
	// Only the selected proxies get their own series. The totals above and
	// the client count below still cover every proxy.
	exported, seriesStats := globalProm.selectProxySeries(time.Now(), func() map[string]uint64 {
		billableTotals := make(map[string]uint64, len(keys))
		for _, key := range keys {
			bw := bandwidth[key]
			billableTotals[key] = bw.BillableRx.Load() + bw.BillableTx.Load()
		}
		return billableTotals
	}, proxySeriesLimit())
	for _, key := range keys {
		bw := bandwidth[key]
		if !exported[key] {
			totalClients += bw.Clients.Load()
			continue
		}
		rx := bw.TotalRx.Load()
		tx := bw.TotalTx.Load()
		billRx := bw.BillableRx.Load()
		billTx := bw.BillableTx.Load()
		clients := bw.Clients.Load()
		proxyID := PrometheusLabelValue(key)
		fmt.Fprintf(&proxyBytes, "urnet_proxy_bytes_total{proxy=%s,direction=\"in\"} %d\n", proxyID, rx)
		fmt.Fprintf(&proxyBytes, "urnet_proxy_bytes_total{proxy=%s,direction=\"out\"} %d\n", proxyID, tx)
		fmt.Fprintf(&proxyBillable, "urnet_proxy_billable_bytes_total{proxy=%s,direction=\"in\"} %d\n", proxyID, billRx)
		fmt.Fprintf(&proxyBillable, "urnet_proxy_billable_bytes_total{proxy=%s,direction=\"out\"} %d\n", proxyID, billTx)
		// A gauge at zero is left out. An absent sample means nothing is there,
		// and most proxies are idle, so this is most of these two families.
		if clients != 0 {
			fmt.Fprintf(&proxyClients, "urnet_proxy_clients{proxy=%s} %d\n", proxyID, clients)
		}
		if age := bw.MaxAge().Seconds(); age != 0 {
			fmt.Fprintf(&proxyAge, "urnet_proxy_session_age_seconds{proxy=%s} %g\n", proxyID, age)
		}
		totalClients += clients
	}
	fmt.Fprintf(&b, "# HELP urnet_proxy_bytes_total Cumulative bytes transferred per proxy.\n")
	fmt.Fprintf(&b, "# TYPE urnet_proxy_bytes_total counter\n")
	b.WriteString(proxyBytes.String())
	fmt.Fprintf(&b, "# HELP urnet_proxy_billable_bytes_total Cumulative billable bytes per proxy.\n")
	fmt.Fprintf(&b, "# TYPE urnet_proxy_billable_bytes_total counter\n")
	b.WriteString(proxyBillable.String())
	fmt.Fprintf(&b, "# HELP urnet_proxy_clients Active clients per proxy.\n")
	fmt.Fprintf(&b, "# TYPE urnet_proxy_clients gauge\n")
	b.WriteString(proxyClients.String())
	fmt.Fprintf(&b, "# HELP urnet_proxy_session_age_seconds How long the current client presence window has been active per proxy.\n")
	fmt.Fprintf(&b, "# TYPE urnet_proxy_session_age_seconds gauge\n")
	b.WriteString(proxyAge.String())
	fmt.Fprintf(&b, "# HELP urnet_proxy_series_tracked Proxies tracked for per-proxy series.\n")
	fmt.Fprintf(&b, "# TYPE urnet_proxy_series_tracked gauge\n")
	fmt.Fprintf(&b, "urnet_proxy_series_tracked %d\n", seriesStats.Tracked)
	fmt.Fprintf(&b, "# HELP urnet_proxy_series_exported Proxies that have their own per-proxy series (the rest are only in the totals).\n")
	fmt.Fprintf(&b, "# TYPE urnet_proxy_series_exported gauge\n")
	fmt.Fprintf(&b, "urnet_proxy_series_exported %d\n", seriesStats.Exported)
	fmt.Fprintf(&b, "# HELP urnet_proxy_zero_earners Tracked proxies with no billable bytes in the last 24 hours.\n")
	fmt.Fprintf(&b, "# TYPE urnet_proxy_zero_earners gauge\n")
	fmt.Fprintf(&b, "urnet_proxy_zero_earners %d\n", seriesStats.ZeroEarner)
	fmt.Fprintf(&b, "# HELP urnet_proxy_earnings_share Percent of recent billable bytes (decayed, about two days) held by the lowest earning share of tracked proxies.\n")
	fmt.Fprintf(&b, "# TYPE urnet_proxy_earnings_share gauge\n")
	fmt.Fprintf(&b, "urnet_proxy_earnings_share{bottom=\"10\"} %g\n", seriesStats.Share10)
	fmt.Fprintf(&b, "urnet_proxy_earnings_share{bottom=\"25\"} %g\n", seriesStats.Share25)
	fmt.Fprintf(&b, "urnet_proxy_earnings_share{bottom=\"50\"} %g\n", seriesStats.Share50)
	fmt.Fprintf(&b, "# HELP urnet_billable_bytes_total Aggregate billable bytes for this provider.\n")
	fmt.Fprintf(&b, "# TYPE urnet_billable_bytes_total counter\n")
	fmt.Fprintf(&b, "urnet_billable_bytes_total{direction=\"in\"} %d\n", trafficTotals[0])
	fmt.Fprintf(&b, "urnet_billable_bytes_total{direction=\"out\"} %d\n", trafficTotals[1])
	fmt.Fprintf(&b, "# HELP urnet_bytes_total Aggregate total bytes for this provider.\n")
	fmt.Fprintf(&b, "# TYPE urnet_bytes_total counter\n")
	fmt.Fprintf(&b, "urnet_bytes_total{direction=\"in\"} %d\n", trafficTotals[2])
	fmt.Fprintf(&b, "urnet_bytes_total{direction=\"out\"} %d\n", trafficTotals[3])
	fmt.Fprintf(&b, "# HELP urnet_clients_active Aggregate active clients across all proxies.\n")
	fmt.Fprintf(&b, "# TYPE urnet_clients_active gauge\n")
	fmt.Fprintf(&b, "urnet_clients_active %d\n", totalClients)

	// --- Error counters ---
	globalProm.initErrors()
	fmt.Fprintf(&b, "# HELP urnet_errors_total Cumulative process errors by category.\n")
	fmt.Fprintf(&b, "# TYPE urnet_errors_total counter\n")
	cats := make([]string, 0, len(globalProm.errorsTotal))
	for cat := range globalProm.errorsTotal {
		cats = append(cats, string(cat))
	}
	sort.Strings(cats)
	for _, cat := range cats {
		fmt.Fprintf(&b, "urnet_errors_total{category=%s} %d\n", PrometheusLabelValue(cat), globalProm.errorsTotal[ErrorCategory(cat)].Load())
	}

	// --- Contract counters ---
	fmt.Fprintf(&b, "# HELP urnet_contracts_total Cumulative contract outcomes.\n")
	fmt.Fprintf(&b, "# TYPE urnet_contracts_total counter\n")
	fmt.Fprintf(&b, "urnet_contracts_total{result=\"acquired\"} %d\n", globalProm.contractsIn.Load())
	fmt.Fprintf(&b, "urnet_contracts_total{result=\"denied\"} %d\n", globalProm.contractsOut.Load())

	// --- Runtime metrics (GC, heap) ---
	gcSamples := []metrics.Sample{
		{Name: "/gc/cycles/total:gc-cycles"},
		{Name: "/memory/classes/heap/objects:bytes"},
		{Name: "/memory/classes/total:bytes"},
	}
	metrics.Read(gcSamples)

	fmt.Fprintf(&b, "# HELP urnet_gc_cycles_total Cumulative GC cycles.\n")
	fmt.Fprintf(&b, "# TYPE urnet_gc_cycles_total counter\n")
	fmt.Fprintf(&b, "urnet_gc_cycles_total %d\n", readUint64Metric(gcSamples[0].Value))

	fmt.Fprintf(&b, "# HELP urnet_mem_heap_bytes Go heap allocation in bytes.\n")
	fmt.Fprintf(&b, "# TYPE urnet_mem_heap_bytes gauge\n")
	fmt.Fprintf(&b, "urnet_mem_heap_bytes %d\n", readUint64Metric(gcSamples[1].Value))

	fmt.Fprintf(&b, "# HELP urnet_mem_sys_bytes Go runtime total memory obtained from OS.\n")
	fmt.Fprintf(&b, "# TYPE urnet_mem_sys_bytes gauge\n")
	fmt.Fprintf(&b, "urnet_mem_sys_bytes %d\n", readUint64Metric(gcSamples[2].Value))

	// --- Goroutines ---
	fmt.Fprintf(&b, "# HELP urnet_goroutines Number of goroutines.\n")
	fmt.Fprintf(&b, "# TYPE urnet_goroutines gauge\n")
	fmt.Fprintf(&b, "urnet_goroutines %d\n", runtime.NumGoroutine())

	// --- Stream sequences ---
	fmt.Fprintf(&b, "# HELP urnet_stream_sequences_live Number of live stream sequences.\n")
	fmt.Fprintf(&b, "# TYPE urnet_stream_sequences_live gauge\n")
	fmt.Fprintf(&b, "urnet_stream_sequences_live %d\n", streamSequencesLive.Load())
	fmt.Fprintf(&b, "# HELP urnet_stream_sequences_reaped_transport_ended_total Stream sequences reaped by their transport ending while the sequence was still live.\n")
	fmt.Fprintf(&b, "# TYPE urnet_stream_sequences_reaped_transport_ended_total counter\n")
	fmt.Fprintf(&b, "urnet_stream_sequences_reaped_transport_ended_total %d\n", streamSequencesReapedTransportEnded.Load())

	streamMetrics.writePrometheus(&b)

	// --- Enhanced pool metrics ---
	pool := EnhancedMetrics()
	if poolLatency, ok := pool["pool_latency_ms"].(float64); ok {
		fmt.Fprintf(&b, "# HELP urnet_pool_latency_ms Message pool average latency.\n")
		fmt.Fprintf(&b, "# TYPE urnet_pool_latency_ms gauge\n")
		fmt.Fprintf(&b, "urnet_pool_latency_ms %g\n", poolLatency)
	}

	// --- P2P source policy: forged source drops and bound lane mismatches ---
	// Two families, with bounded label values so a scrape never sees a new
	// series from an unbounded string. The zero before the first event keeps
	// panels and alerts on stable series.
	forgedPlatform, forgedSelf := p2pSourceMetrics.forged()
	fmt.Fprintf(&b, "# HELP urnet_p2p_forged_source_drops_total Inbound frames dropped on a direct peer-to-peer lane that named the platform or this client.\n")
	fmt.Fprintf(&b, "# TYPE urnet_p2p_forged_source_drops_total counter\n")
	fmt.Fprintf(&b, "urnet_p2p_forged_source_drops_total{kind=\"platform\"} %d\n", forgedPlatform)
	fmt.Fprintf(&b, "urnet_p2p_forged_source_drops_total{kind=\"self\"} %d\n", forgedSelf)
	fmt.Fprintf(&b, "# HELP urnet_p2p_source_mismatch_total Inbound frames on a lane bound to one peer that named a different source, by policy mode and what happened to the frame.\n")
	fmt.Fprintf(&b, "# TYPE urnet_p2p_source_mismatch_total counter\n")
	fmt.Fprintf(&b, "urnet_p2p_source_mismatch_total{mode=\"count\",outcome=\"decoded\"} %d\n", p2pSourceMetrics.mismatchAt(p2pSourceModeCount, p2pSourceOutcomeDecoded))
	fmt.Fprintf(&b, "urnet_p2p_source_mismatch_total{mode=\"count\",outcome=\"rejected\"} %d\n", p2pSourceMetrics.mismatchAt(p2pSourceModeCount, p2pSourceOutcomeRejected))
	fmt.Fprintf(&b, "urnet_p2p_source_mismatch_total{mode=\"count\",outcome=\"dropped\"} %d\n", p2pSourceMetrics.mismatchAt(p2pSourceModeCount, p2pSourceOutcomeDropped))
	fmt.Fprintf(&b, "urnet_p2p_source_mismatch_total{mode=\"drop\",outcome=\"dropped\"} %d\n", p2pSourceMetrics.mismatchAt(p2pSourceModeDrop, p2pSourceOutcomeDropped))

	// --- Provider-injected extra metrics (PQE, grades, churn) ---
	extraMetricsMu.RLock()
	provider := extraMetricsProvider
	extraMetricsMu.RUnlock()
	if provider != nil {
		if extra := provider(); extra != "" {
			b.WriteString(extra)
		}
	}

	return b.String()
}

// writeMetricsBody writes one rendered scrape. Prometheus always asks for gzip.
// A node with thousands of proxies serves megabytes of text per scrape, and
// compressed it is about a twelfth of that.
func writeMetricsBody(w http.ResponseWriter, r *http.Request, body string) {
	w.Header().Add("Vary", "Accept-Encoding")
	if acceptsGzip(r.Header.Get("Accept-Encoding")) {
		w.Header().Set("Content-Encoding", "gzip")
		zw := gzip.NewWriter(w)
		_, _ = io.WriteString(zw, body)
		_ = zw.Close()
		return
	}
	_, _ = io.WriteString(w, body)
}

// acceptsGzip reports whether an Accept-Encoding header allows gzip, either
// by name or through "*", and not with q=0.
func acceptsGzip(header string) bool {
	for _, part := range strings.Split(header, ",") {
		coding, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		coding = strings.ToLower(strings.TrimSpace(coding))
		if coding != "gzip" && coding != "*" {
			continue
		}
		q := strings.ReplaceAll(strings.ToLower(params), " ", "")
		if q == "q=0" || q == "q=0.0" || q == "q=0.00" || q == "q=0.000" {
			continue
		}
		return true
	}
	return false
}

// readUint64Metric extracts a uint64 from a runtime/metrics Value.
func readUint64Metric(v metrics.Value) uint64 {
	switch v.Kind() {
	case metrics.KindUint64:
		return v.Uint64()
	case metrics.KindFloat64:
		return uint64(v.Float64())
	default:
		return 0
	}
}

// PrometheusLabelValue returns s as a quoted text-format label value. The
// format defines only three escapes (\\, \", \n). Go's %q emits others
// (\t, \x.., \u....) that Prometheus does not decode, and a label value
// must be valid UTF-8 or the scrape fails.
func PrometheusLabelValue(s string) string {
	return `"` + escapeLabelValue(strings.ToValidUTF8(s, "\uFFFD")) + `"`
}

// escapeLabelValue escapes backslash, double-quote, and newlines for
// Prometheus label values (per the text format spec).
func escapeLabelValue(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	s = strings.ReplaceAll(s, "\n", `\n`)
	return s
}

// FormatDuration formats seconds into human-readable units like "2d 5h 30m".
func FormatDuration(seconds float64) string {
	d := int(seconds) / 86400
	h := (int(seconds) % 86400) / 3600
	m := (int(seconds) % 3600) / 60
	switch {
	case d > 0:
		return fmt.Sprintf("%dd %dh %dm", d, h, m)
	case h > 0:
		return fmt.Sprintf("%dh %dm", h, m)
	case m > 0:
		return fmt.Sprintf("%dm", m)
	default:
		return fmt.Sprintf("%ds", int(seconds))
	}
}
