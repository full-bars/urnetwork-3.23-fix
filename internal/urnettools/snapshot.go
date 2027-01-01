package urnettools

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/term"
)

// NodeSnapshot is the client-side mirror of the provider's live status
// snapshot (schema v1, see testdata/livestatus). Fields are only ever added
// by the provider, never renamed or removed, and readers ignore fields they
// do not know. Optional fields are pointers: the provider omits what the
// platform cannot supply, and nil must stay distinguishable from zero.
type NodeSnapshot struct {
	IdentityRecovery map[string]uint64      `json:"identity_recovery,omitempty"`
	ProxyListDamaged *ProxyListDamage       `json:"proxy_list_damaged,omitempty"`
	V                int                    `json:"v"`
	Version          string                 `json:"version"`
	PreviousVersion  *string                `json:"previous_version,omitempty"`
	StartedAt        string                 `json:"started_at,omitempty"`
	Now              string                 `json:"now,omitempty"`
	UptimeSeconds    float64                `json:"uptime_seconds"`
	State            string                 `json:"state"` // starting, degraded, idle, flowing
	Busy             bool                   `json:"busy"`
	RestartPending   bool                   `json:"restart_pending"`
	H3Mode           string                 `json:"h3_mode,omitempty"` // empty when the provider omits the setting
	Rate             SnapshotRate           `json:"rate"`
	Clients          int                    `json:"clients"`
	UniqueClients    *SnapshotUniqueClients `json:"unique_clients,omitempty"`
	Sessions         SnapshotSessions       `json:"sessions"`
	Proxies          SnapshotProxies        `json:"proxies"`
	Pressure         float64                `json:"pressure"`
	Restart          SnapshotRestart        `json:"restart"`
	Resources        SnapshotResources      `json:"resources"`
	IdleHint         *string                `json:"idle_hint,omitempty"`
	StateReason      *string                `json:"state_reason,omitempty"`
	// Offline says why the node cannot get online and what to try. Nil while it
	// is online, and from a provider that predates it.
	Offline *SnapshotOffline `json:"offline,omitempty"`
	// Traffic is billable versus total bytes. Nil from a provider that
	// predates it.
	Traffic *SnapshotTraffic `json:"traffic,omitempty"`
	// Actions are the provider's newest operator and capacity actions, oldest
	// first. Nil from a provider that predates them.
	Actions []SnapshotAction `json:"actions,omitempty"`
	// ApiRoutes is what each route to the platform API carried since start.
	ApiRoutes []SnapshotApiRoute `json:"api_routes,omitempty"`
}

// SnapshotApiRoute mirrors connect.ApiRouteSnapshot.
type SnapshotApiRoute struct {
	Route      string        `json:"route"`
	Egress     string        `json:"egress"`
	Ok         uint64        `json:"ok"`
	Errors     uint64        `json:"errors"`
	Canceled   uint64        `json:"canceled"`
	TxBytes    uint64        `json:"tx_bytes"`
	RxBytes    uint64        `json:"rx_bytes"`
	LatencySum time.Duration `json:"latency_sum_nanos"`
}

// apiRouteLines is the status block of the platform API routes, direct and
// proxy rows apart, with the route that answers fastest named.
func apiRouteLines(rows []SnapshotApiRoute) []string {
	if len(rows) == 0 {
		return nil
	}
	lines := []string{"Platform API routes since start:"}
	fastest := ""
	var best time.Duration
	for _, row := range rows {
		name := sanitizeTerminalText(row.Route, 0) + " " + sanitizeTerminalText(row.Egress, 0)
		latency := "no answer yet"
		if 0 < row.Ok {
			average := row.LatencySum / time.Duration(row.Ok)
			latency = fmt.Sprintf("avg %dms", average.Milliseconds())
			// a handful of answers is not a measurement
			if apiRouteRankMinimum <= row.Ok && (fastest == "" || average < best) {
				fastest, best = name, average
			}
		}
		lines = append(lines, fmt.Sprintf("  %-24s %d ok, %d failed, %s, %d B received, %d B sent",
			name, row.Ok, row.Errors, latency, row.RxBytes, row.TxBytes))
	}
	if fastest != "" {
		lines = append(lines, fmt.Sprintf("  fastest: %s (average %dms)", fastest, best.Milliseconds()))
	}
	return lines
}

const apiRouteRankMinimum = 5

// SnapshotOffline mirrors the provider's offline notice.
type SnapshotOffline struct {
	Since   time.Time             `json:"since"`
	Problem string                `json:"problem"`
	Steps   []SnapshotOfflineStep `json:"steps,omitempty"`
}

// SnapshotOfflineStep is one setting to try and what it reveals.
type SnapshotOfflineStep struct {
	Do      string `json:"do"`
	Reveals string `json:"reveals"`
}

// SnapshotAction is one entry of the provider's operator feed. Seq counts up for
// the life of the provider process.
type SnapshotAction struct {
	Seq   uint64 `json:"seq"`
	At    string `json:"at"`
	Level string `json:"level"` // info or warn
	Text  string `json:"text"`
}

// SnapshotUniqueClients counts distinct provider-side source client IDs.
type SnapshotUniqueClients struct {
	Lifetime int       `json:"lifetime"`
	Hour     int       `json:"hour"`
	Day      int       `json:"day"`
	Since    time.Time `json:"since"`
}

// SnapshotTraffic mirrors the provider's traffic block: session byte totals
// and the total-traffic rate that sits beside the billable Rate.
type SnapshotTraffic struct {
	// DirectSession also identifies providers reporting process-only session totals.
	DirectSession *SessionBytes `json:"direct_session,omitempty"`

	BillableBytes         uint64  `json:"billable_bytes"`
	TotalBytes            uint64  `json:"total_bytes"`
	LifetimeBillableBytes *uint64 `json:"lifetime_billable_bytes,omitempty"`
	LifetimeTotalBytes    *uint64 `json:"lifetime_total_bytes,omitempty"`
	// LifetimeTrafficSince is when the saved traffic totals began. Nil from a
	// provider that predates the field or has no exact start to show.
	LifetimeTrafficSince     *time.Time `json:"lifetime_traffic_since,omitempty"`
	LifetimeMovedSince       *time.Time `json:"lifetime_moved_since,omitempty"`
	LifetimeMovedSinceApprox bool       `json:"lifetime_moved_since_approx,omitempty"`
	TotalNowBps              float64    `json:"total_now_bps"`
	TotalAvg1mBps            float64    `json:"total_avg_1m_bps"`
	TotalAvg5mBps            float64    `json:"total_avg_5m_bps"`
	TotalHistoryBps          []float64  `json:"total_history_bps"` // oldest first, newest last
	// Directions is the per-direction block, nil from a provider that predates
	// it. Its presence is the availability signal for the direction pages.
	Directions *SnapshotTrafficDirections `json:"directions,omitempty"`
	Packets    *SnapshotTrafficPackets    `json:"packets,omitempty"`
}

// SnapshotTrafficDirection mirrors one direction's billable or total rate.
type SnapshotTrafficDirection struct {
	NowBps     float64   `json:"now_bps"`
	Avg1mBps   float64   `json:"avg_1m_bps"`
	Avg5mBps   float64   `json:"avg_5m_bps"`
	HistoryBps []float64 `json:"history_bps"` // oldest first, newest last
}

// SnapshotTrafficDirections is the billable versus total split by direction:
// rx is download (toward the client) and tx is upload (away from the client).
type SnapshotTrafficDirections struct {
	BillableRx SnapshotTrafficDirection `json:"billable_rx"`
	BillableTx SnapshotTrafficDirection `json:"billable_tx"`
	TotalRx    SnapshotTrafficDirection `json:"total_rx"`
	TotalTx    SnapshotTrafficDirection `json:"total_tx"`
	// Families splits each of the four quantities by IP family. nil from a
	// provider that predates the IPv6 counters.
	Families *SnapshotTrafficFamilies `json:"families,omitempty"`
}

// SnapshotFamilySplit holds the per-family rates for one quantity and direction.
// V4 is derived by the provider as its base rate minus V6, so it is a real
// figure, not a missing one.
type SnapshotFamilySplit struct {
	V4 SnapshotTrafficDirection `json:"v4"`
	V6 SnapshotTrafficDirection `json:"v6"`
}

// SnapshotTrafficFamilies is the IP family split of the four directional
// quantities, present only from a provider that counts IPv6 traffic.
type SnapshotTrafficFamilies struct {
	BillableRx SnapshotFamilySplit `json:"billable_rx"`
	BillableTx SnapshotFamilySplit `json:"billable_tx"`
	TotalRx    SnapshotFamilySplit `json:"total_rx"`
	TotalTx    SnapshotFamilySplit `json:"total_tx"`
}

type SnapshotPacketRate struct {
	NowPps     float64   `json:"now_pps"`
	Avg1mPps   float64   `json:"avg_1m_pps"`
	Avg5mPps   float64   `json:"avg_5m_pps"`
	HistoryPps []float64 `json:"history_pps"`
}

type SnapshotTrafficPackets struct {
	BillableRx SnapshotPacketRate `json:"billable_rx"`
	BillableTx SnapshotPacketRate `json:"billable_tx"`
}

// LiveTraffic is the light reply to the "traffic" command: live counter sums
// and the provider's clock when they were read. top polls it at up to 100ms and
// derives rates from the deltas. The sums drop when a proxy is removed or
// respawns, so a decrease is skipped, not read as negative traffic.
//
// The four per-direction fields are pointers so that a provider that predates
// them sends nil, while a new provider sending zeros yields a non-nil pointer
// to zero. nil = old provider, non-nil = new provider (zero or non-zero).
type LiveTraffic struct {
	ProcessEpoch  int64  `json:"process_epoch,omitempty"`
	AtUnixNano    int64  `json:"at_unix_nano"`
	BillableBytes uint64 `json:"billable_bytes"`
	TotalBytes    uint64 `json:"total_bytes"`

	Transports *LiveTransports `json:"transports,omitempty"`

	BillableRxBytes   *uint64 `json:"billable_rx_bytes,omitempty"`
	BillableTxBytes   *uint64 `json:"billable_tx_bytes,omitempty"`
	TotalRxBytes      *uint64 `json:"total_rx_bytes,omitempty"`
	TotalTxBytes      *uint64 `json:"total_tx_bytes,omitempty"`
	BillableRxPackets *uint64 `json:"billable_rx_packets,omitempty"`
	BillableTxPackets *uint64 `json:"billable_tx_packets,omitempty"`

	// The IPv6 counters behind the billable and total byte sums. nil from a
	// provider that predates them; a new provider sends zeros and a non-nil
	// pointer, which is the shape the direction fields use.
	BillableRxBytesV6 *uint64 `json:"billable_rx_bytes_v6,omitempty"`
	BillableTxBytesV6 *uint64 `json:"billable_tx_bytes_v6,omitempty"`
	TotalRxBytesV6    *uint64 `json:"total_rx_bytes_v6,omitempty"`
	TotalTxBytesV6    *uint64 `json:"total_tx_bytes_v6,omitempty"`
}

// LiveTransport is one transport kind's cumulative counters plus its live
// connection gauge. A nil Up means the provider omitted the gauge.
type LiveTransport struct {
	BytesTx         uint64  `json:"bytes_tx"`
	BytesRx         uint64  `json:"bytes_rx"`
	FramesTx        uint64  `json:"frames_tx"`
	FramesRx        uint64  `json:"frames_rx"`
	Up              *int64  `json:"up,omitempty"`
	Attempts        *uint64 `json:"attempts,omitempty"`
	Failures        *uint64 `json:"failures,omitempty"`
	LastErrorClass  string  `json:"last_error_class,omitempty"`
	LastErrorStage  string  `json:"last_error_stage,omitempty"` // optional H3 setup, resolve, dial or auth
	OldestSessionMS *int64  `json:"oldest_session_ms,omitempty"`
	NextRetryMS     *int64  `json:"next_retry_ms,omitempty"`
	DatagramDrops   *uint64 `json:"datagram_drops,omitempty"`
}

// LiveTransports is the per-kind transport block of the traffic reply. A kind
// the provider does not run is absent; h1_websocket and h1_plus are always
// present so a provider with H1+ off reports zero for it. Window shares are
// reported in the order h3, h1_websocket, h1_plus, dns, dns_pump.
type LiveTransports struct {
	H1WebSocket *LiveTransport `json:"h1_websocket,omitempty"`
	H1Plus      *LiveTransport `json:"h1_plus,omitempty"`
	H3          *LiveTransport `json:"h3,omitempty"`
	DNS         *LiveTransport `json:"dns,omitempty"`
	DNSPump     *LiveTransport `json:"dns_pump,omitempty"`
}

// errTrafficUnsupported means the provider predates the \"traffic\" command. top
// then falls back to the snapshot's own once-a-second rates.
var errTrafficUnsupported = errors.New("provider does not answer the traffic command")

// fetchLiveTraffic asks the provider for its live counters over the control
// socket.
func fetchLiveTraffic(p Provider) (*LiveTraffic, error) {
	if p.StateDir == "" {
		return nil, fmt.Errorf("%w: provider has no state dir", errSnapshotUnavailable)
	}
	resp, err := sendSocketRequestTimeout(filepath.Join(p.StateDir, "provider.sock"), controlRequest{Cmd: "traffic"}, topLightTimeout)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errSnapshotUnavailable, err)
	}
	if !resp.OK {
		if strings.HasPrefix(resp.Error, "unknown command") {
			return nil, errTrafficUnsupported
		}
		return nil, fmt.Errorf("%w: %s", errSnapshotUnavailable, resp.Error)
	}
	if resp.Traffic == nil {
		return nil, fmt.Errorf("%w: provider returned no traffic", errSnapshotUnavailable)
	}
	// Older replies can include restored bytes in just one half of a split.
	if resp.Traffic.ProcessEpoch == 0 {
		return nil, errTrafficUnsupported
	}
	return resp.Traffic, nil
}

// whyRow returns the label and text of the "why" line for the node's current
// state: the idle hint when idle, the state reason when starting or degraded.
// ok is false when there is nothing to say (flowing, or no text).
func (s *NodeSnapshot) whyRow() (label, text string, ok bool) {
	switch s.State {
	case "idle":
		if s.IdleHint != nil && *s.IdleHint != "" {
			return "why idle", *s.IdleHint, true
		}
	case "starting", "degraded":
		if s.StateReason != nil && *s.StateReason != "" {
			return "why " + s.State, *s.StateReason, true
		}
	}
	return "", "", false
}

// SnapshotRate carries bytes per second. Floats decode integers too, so a
// provider that later reports fractional rates does not break the reader.
type SnapshotRate struct {
	NowBps                 float64 `json:"now_bps"`
	Avg1mBps               float64 `json:"avg_1m_bps"`
	Avg5mBps               float64 `json:"avg_5m_bps"`
	HistoryIntervalSeconds float64 `json:"history_interval_seconds"`
	// HistorySeq is the absolute index of the newest history sample (the count
	// of samples the provider has ever recorded). Zero from a provider that
	// predates it, in which case the graph falls back to the snapshot's clock.
	HistorySeq uint64    `json:"history_seq,omitempty"`
	HistoryBps []float64 `json:"history_bps"` // oldest first, newest last
}

type SnapshotSessions struct {
	PQE       int `json:"pqe"`
	Classical int `json:"classical"`
	// TLSOnly is the live count of peers being served now with no verified
	// end to end session. Nil from a provider that does not report it.
	TLSOnly *int `json:"tls_only,omitempty"`
	// Lifetime is the persisted all-time breakdown across restarts. Nil from
	// a provider that does not report it.
	Lifetime  *SnapshotSessionLifetime `json:"lifetime,omitempty"`
	Handshake *SnapshotHandshake       `json:"handshake,omitempty"`
}

// SnapshotSessionLifetime mirrors the provider's all-time session totals:
// PQE and Classical count sessions opened, TLSOnly counts peers served and
// gone without a verified end to end session. Each is a pointer so a missing
// field stays unknown rather than zero.
type SnapshotSessionLifetime struct {
	PQE       *uint64 `json:"pqe,omitempty"`
	Classical *uint64 `json:"classical,omitempty"`
	TLSOnly   *uint64 `json:"tls_only,omitempty"`
}

type SnapshotHandshake struct {
	Attempts       *int64                   `json:"attempts,omitempty"`
	TLSOK          *int64                   `json:"tls_ok,omitempty"`
	TLSFailed      *int64                   `json:"tls_failed,omitempty"`
	Verified       *int64                   `json:"verified,omitempty"`
	IdentityFailed *int64                   `json:"identity_failed,omitempty"`
	PQE            *int64                   `json:"pqe,omitempty"`
	NoPQE          *int64                   `json:"no_pqe,omitempty"`
	Curves         []SnapshotHandshakeCurve `json:"curves,omitempty"`
}

type SnapshotHandshakeCurve struct {
	Curve string `json:"curve,omitempty"`
	Count *int64 `json:"count,omitempty"`
}

type SnapshotProxies struct {
	// SavedUnreached overlaps live states and is never part of the denominator.
	SavedUnreached int `json:"saved_unreached,omitempty"`

	// DirectState is the direct connection's own state, outside the counts.
	// Empty from an older provider, which counts direct as a proxy.
	DirectState  string `json:"direct_state,omitempty"`
	Held         int    `json:"held,omitempty"`
	HeldUntilMin int64  `json:"held_until_min,omitempty"`
	HeldUntilMax int64  `json:"held_until_max,omitempty"`
	// HeldWhy is the held clients per cause. Nil while nothing is held, or
	// from a provider or platform that does not say why.
	HeldWhy    *SnapshotHeldWhy `json:"held_why,omitempty"`
	Up         int              `json:"up"`
	Degraded   int              `json:"degraded"`
	Connecting int              `json:"connecting"`
	// LoginFailing is the part of Connecting whose latest login failed.
	LoginFailing int `json:"login_failing,omitempty"`
	// ReconnectWait is the part of Connecting that waits its turn under the
	// reconnect budget.
	ReconnectWait int  `json:"reconnect_wait,omitempty"`
	Dead          int  `json:"dead"`
	Parked        *int `json:"parked,omitempty"`
	// A provider that predates trim reporting omits these; zeros then mean
	// "not reported", never "uncapped".
	TrimReported  bool   `json:"trim_reported,omitempty"`
	Configured    int    `json:"configured,omitempty"`
	TrimCap       int    `json:"trim_cap,omitempty"`
	TrimCapSource string `json:"trim_cap_source,omitempty"`
	// UDP coverage counts for online proxies (up or degraded).
	// omitted when the provider has no proxied identities or an old provider never sets it.
	UDP    *SnapshotProxyUDP         `json:"udp,omitempty"`
	IPv6   *SnapshotProxyIPv6        `json:"ipv6,omitempty"`
	Scan   *SnapshotProxyScan        `json:"scan,omitempty"`
	Direct *SnapshotDirectCapability `json:"direct,omitempty"`
}

// SnapshotProxyScan mirrors the provider's one-shot scan state.
type SnapshotProxyScan struct {
	Running bool      `json:"running"`
	Started time.Time `json:"started,omitempty"`
	Checked int       `json:"checked"`
	Total   int       `json:"total"`
	Reason  string    `json:"reason,omitempty"`
}

// SnapshotDirectCapability is display-only; it is not a proxy.
type SnapshotDirectCapability struct {
	UDP     string    `json:"udp,omitempty"`
	IPv6    string    `json:"ipv6,omitempty"`
	TCPExit string    `json:"tcp_exit,omitempty"`
	UDPExit string    `json:"udp_exit,omitempty"`
	At      time.Time `json:"at,omitempty"`
}

// SnapshotProxyUDP counts online proxies (up or degraded) by non-expired UDP
// result. Unchecked has no usable result. The five counts sum to online.
// Checked is ok + no_relay + mismatch + unknown; percentages are ok/checked
// and ok/online, and are not defined when their denominator is zero.
type SnapshotProxyUDP struct {
	OK        int `json:"ok"`
	NoRelay   int `json:"no_relay"`
	Mismatch  int `json:"mismatch"`
	Unknown   int `json:"unknown"`
	Unchecked int `json:"unchecked"`
}

// SnapshotProxyIPv6 counts online proxies by cached IPv6 capability and UDP relay result.
type SnapshotProxyIPv6 struct {
	Yes        int   `json:"yes"`
	No         int   `json:"no"`
	Unknown    int   `json:"unknown"`
	NotProbed  int   `json:"not_probed"`
	Probes     int64 `json:"probes"`
	UDPYes     int   `json:"udp_yes"`
	UDPNo      int   `json:"udp_no"`
	UDPUnknown int   `json:"udp_unknown"`
	// Client counts clients' IPv6 dials, over restarts. Nil from a provider
	// that does not count them.
	Client *SnapshotClientIPv6 `json:"client,omitempty"`
}

// SnapshotClientIPv6 sums clients' IPv6 dials through proxies. Rescued are the
// ones the former per-proxy rule would have refused that connected. FailedOther
// are failures through proxies not known to reach IPv6.
type SnapshotClientIPv6 struct {
	OK      uint64 `json:"ok"`
	Failed  uint64 `json:"failed"`
	Rescued uint64 `json:"rescued"`
	// Bytes and DirectBytes are the billable IPv6 traffic through the current
	// proxies and on the direct connection, over restarts.
	Bytes       uint64 `json:"billable_bytes"`
	DirectBytes uint64 `json:"direct_billable_bytes"`
}

type SnapshotRestart struct {
	Reason        string `json:"reason"` // update, hotswap, manual, clean, unclean, first-start
	CleanShutdown bool   `json:"clean_shutdown"`
}

type SnapshotResources struct {
	HeapInuseBytes uint64  `json:"heap_inuse_bytes"`
	MemLimitBytes  *uint64 `json:"mem_limit_bytes,omitempty"`
	RSSBytes       *uint64 `json:"rss_bytes,omitempty"`
	// CPUSeconds is the CPU time the provider process has used. top turns the
	// change between polls into a load. Nil from a provider that does not send it.
	CPUSeconds *float64 `json:"cpu_seconds,omitempty"`
	// CPUAtUnixMilli is when the provider read CPUSeconds. Nil from a provider
	// that does not send it.
	CPUAtUnixMilli *int64                 `json:"cpu_at_unix_milli,omitempty"`
	Goroutines     int                    `json:"goroutines"`
	OpenFDs        *int                   `json:"open_fds,omitempty"`
	FDLimit        *int                   `json:"fd_limit,omitempty"`
	Threads        *uint64                `json:"threads,omitempty"`
	TasksMax       *uint64                `json:"tasks_max,omitempty"`
	SwapUsedBytes  *uint64                `json:"swap_used_bytes,omitempty"`
	SwapTotalBytes *uint64                `json:"swap_total_bytes,omitempty"`
	Host           *SnapshotHostResources `json:"host,omitempty"`
}

// SnapshotHostResources reports the Linux system visible through procfs.
// A nil field means the kernel did not supply that reading.
type SnapshotHostResources struct {
	CPUBusyJiffies    *uint64 `json:"cpu_busy_jiffies,omitempty"`
	CPUTotalJiffies   *uint64 `json:"cpu_total_jiffies,omitempty"`
	CPUCores          *uint64 `json:"cpu_cores,omitempty"`
	MemTotalBytes     *uint64 `json:"mem_total_bytes,omitempty"`
	MemFreeBytes      *uint64 `json:"mem_free_bytes,omitempty"`
	MemAvailableBytes *uint64 `json:"mem_available_bytes,omitempty"`
	BuffersBytes      *uint64 `json:"buffers_bytes,omitempty"`
	CachedBytes       *uint64 `json:"cached_bytes,omitempty"`
	SwapTotalBytes    *uint64 `json:"swap_total_bytes,omitempty"`
	SwapFreeBytes     *uint64 `json:"swap_free_bytes,omitempty"`
}

// errSnapshotUnavailable means no snapshot could be had: the provider is not
// running, its socket is unreachable, or it predates the "snapshot" command.
// Callers skip the live block on it; only --json turns it into an error.
var errSnapshotUnavailable = errors.New("live status unavailable")

// fetchSnapshot asks the provider for its live snapshot over the control
// socket. Every failure to obtain one wraps errSnapshotUnavailable so a
// caller can skip the live block with a single errors.Is check.
func fetchSnapshot(p Provider) (*NodeSnapshot, error) {
	snap, _, err := fetchSnapshotRaw(p)
	return snap, err
}

// fetchSnapshotRaw is fetchSnapshot that also returns the snapshot object
// exactly as the provider sent it, so --json can print fields this build of
// the tool does not know about.
func fetchSnapshotRaw(p Provider) (*NodeSnapshot, json.RawMessage, error) {
	if p.StateDir == "" {
		return nil, nil, fmt.Errorf("%w: provider has no state dir", errSnapshotUnavailable)
	}
	sockPath := filepath.Join(p.StateDir, "provider.sock")
	resp, err := sendSocketRequest(sockPath, controlRequest{Cmd: "snapshot"})
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", errSnapshotUnavailable, err)
	}
	if !resp.OK || resp.Snapshot == nil {
		reason := resp.Error
		if reason == "" {
			reason = "provider returned no snapshot"
		}
		return nil, nil, fmt.Errorf("%w: %s", errSnapshotUnavailable, reason)
	}
	var raw struct {
		Snapshot json.RawMessage `json:"snapshot"`
	}
	if err := json.Unmarshal(resp.Raw, &raw); err != nil {
		return nil, nil, fmt.Errorf("%w: %w", errSnapshotUnavailable, err)
	}
	return resp.Snapshot, raw.Snapshot, nil
}

// printSnapshotJSON prints the provider's raw snapshot for scripts. When no
// snapshot is available it says why and returns an error (non-zero exit).
func printSnapshotJSON(p Provider) error {
	_, raw, err := fetchSnapshotFn(p)
	if err != nil {
		return fmt.Errorf("no live status from %s: %w (is the provider running and new enough to answer \"snapshot\"?)", providerLabel(p), err)
	}
	var out bytes.Buffer
	if err := json.Indent(&out, raw, "", "  "); err != nil {
		return fmt.Errorf("live status from %s is not valid JSON: %w", providerLabel(p), err)
	}
	out.WriteByte('\n')
	_, err = os.Stdout.Write(out.Bytes())
	return err
}

var statusLiveOptsFn = statusLiveOpts

// statusLiveOpts reads the drawing options for stdout.
func statusLiveOpts() liveOpts {
	fd := int(os.Stdout.Fd())
	isTTY := term.IsTerminal(fd)
	width := 0
	if isTTY {
		if w, _, err := term.GetSize(fd); err == nil {
			width = w
		}
	}
	return liveOptsFromEnv(isTTY, width)
}

// printLiveBlock appends the live section under the classic status output
// when the provider answers, and prints a short socket hint when a running
// provider's control socket does not answer.
func printLiveBlock(p Provider, plain bool) {
	snap, _, err := fetchSnapshotFn(p)
	if err != nil {
		if p.Running {
			var hint *socketHintError
			if errors.As(err, &hint) {
				fmt.Println()
				fmt.Println(hint.Error())
			}
		}
		return
	}
	opts := statusLiveOptsFn()
	if plain {
		opts.Color = false
		opts.ASCII = true
	}
	fmt.Println()
	fmt.Print(renderLiveBlock(snap, opts, pressureSummaryLine(p.StateDir)))
	if lines := apiRouteLines(snap.ApiRoutes); lines != nil {
		fmt.Println()
		for _, line := range lines {
			fmt.Println(line)
		}
	}
	if d := snap.ProxyListDamaged; d != nil {
		fmt.Println()
		for _, line := range proxyListDamageLines(d) {
			fmt.Println(line)
		}
	}
}

// ProxyListDamage mirrors the provider's report of a saved proxy list that
// cannot be used.
type ProxyListDamage struct {
	Path string `json:"path"`
	Off  bool   `json:"off"`
}

// proxyListDamageLines says what a damaged proxy list means and what to do.
func proxyListDamageLines(d *ProxyListDamage) []string {
	path := sanitizeTerminalText(d.Path, 0)
	what := "WARNING: the proxy list " + path + " is damaged. Running proxies are unchanged, but a restart starts with the saved proxies OFF."
	if d.Off {
		what = "WARNING: the saved proxies are OFF. The proxy list " + path + " is damaged."
	}
	return []string{
		what,
		"  Repair the file, or move it away and add your proxies again: urnet-tools proxy add <file>",
	}
}

// pressureSummaryLine reads the provider's persisted one-sentence pressure
// summary so `status` can show plain language, not just the score. Best
// effort: a missing or unreadable file (an older provider, or its monitor
// stopped) simply renders nothing.
//
// The read goes through readStateFileNoFollow: status may run with elevated
// privileges against a state dir the provider user owns, and a symlink
// planted at pressure_status must not be followed into an arbitrary file.
func pressureSummaryLine(stateDir string) string {
	if stateDir == "" {
		return ""
	}
	b, err := readStateFileNoFollow(stateDir, "pressure_status")
	if err != nil {
		return ""
	}
	var st struct {
		Summary string `json:"summary"`
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return ""
	}
	return sanitizeSummary(strings.Join(strings.Fields(st.Summary), " "))
}

// sanitizeSummary keeps a persisted sentence fit for display: whitespace is
// already collapsed by the caller; here control runes are dropped (a planted
// or corrupt file must not dump escape sequences into a possibly-root
// terminal -- the read is already no-follow, this is content hygiene) and
// the result is capped at 200 runes with an ellipsis.
func sanitizeSummary(s string) string {
	return sanitizeTerminalText(s, 200)
}

// sanitizeTerminalText drops escape sequences and control characters. A
// maxRunes above zero also cuts the text there; a path is passed with zero so
// its file name survives.
func sanitizeTerminalText(s string, maxRunes int) string {
	runes := []rune(s)
	var b strings.Builder
	n := 0
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if r == 0x1b { // ESC: drop the whole escape sequence
			i++
			for i < len(runes) && !((runes[i] >= 'A' && runes[i] <= 'Z') || (runes[i] >= 'a' && runes[i] <= 'z')) {
				i++
			}
			continue
		}
		if r < 32 || r == 127 || (r >= 128 && r < 160) {
			continue
		}
		if maxRunes > 0 && n >= maxRunes {
			b.WriteString("...")
			break
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}

// printProviderSummary prints one compact row per provider, fetching the
// snapshots concurrently so one slow socket does not stall the rest.
func printProviderSummary(providers []Provider, plain bool) {
	rows := make([]providerRow, len(providers))
	var wg sync.WaitGroup
	for i, p := range providers {
		rows[i] = providerRow{Name: providerLabel(p), Running: p.Running, Version: p.Version}
		wg.Add(1)
		go func(i int, p Provider) {
			defer wg.Done()
			if snap, _, err := fetchSnapshotFn(p); err == nil {
				rows[i].Snap = snap
			}
		}(i, p)
	}
	wg.Wait()
	opts := statusLiveOptsFn()
	if plain {
		opts.Color = false
		opts.ASCII = true
	}
	fmt.Printf("%d providers found; use a target (--unit / --user / --network / --network-id / --state-dir) for detail:\n\n", len(providers))
	fmt.Print(renderProviderTable(rows, opts))
}

// SessionBytes holds both traffic counters for the current provider process.
type SessionBytes struct {
	Billable uint64 `json:"billable"`
	Total    uint64 `json:"total"`
}
