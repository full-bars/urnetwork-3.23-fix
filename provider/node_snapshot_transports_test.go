package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

func TestNodeSnapshotReportsEffectiveH3Mode(t *testing.T) {
	t.Setenv("URNETWORK_H3", "on")
	state := newControlState()
	env := fakeSnapshotEnv{now: snapT0}
	src := env.sources()

	modeInJSON := func(snap *NodeSnapshot) string {
		t.Helper()
		body, err := json.Marshal(snap)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(body, &fields); err != nil {
			t.Fatal(err)
		}
		return string(fields["h3_mode"])
	}

	if got := modeInJSON(newNodeSnapshotCollector(src).Get()); got != "" {
		t.Fatalf("snapshot without a mode source emitted h3_mode = %s", got)
	}
	src.h3Mode = func() h3Setting {
		return resolveH3Mode(state, proxyResolutionNoSource)
	}
	collector := newNodeSnapshotCollector(src)
	if got := modeInJSON(collector.Get()); got != `"on"` {
		t.Fatalf("startup h3_mode = %s, want on", got)
	}
	if err := state.set("h3", "100"); err != nil {
		t.Fatal(err)
	}
	env.now = env.now.Add(time.Second)
	if got := modeInJSON(collector.Get()); got != `"100"` {
		t.Fatalf("effective h3_mode = %s, want 100", got)
	}
}

// The transports block splits H1 into its two carriers and carries the live
// gauge beside the cumulative counters.
func TestLiveTransportsSplitsH1Carriers(t *testing.T) {
	modes := connect.TransportModeStatsSnapshot{
		H1WebSocketFramesTx: 5, H1WebSocketFramesRx: 6,
		H1WebSocketBytesTx: 500, H1WebSocketBytesRx: 600,
		H1PlusFramesTx: 7, H1PlusFramesRx: 8,
		H1PlusBytesTx: 700, H1PlusBytesRx: 800,
	}
	conns := connect.H1ConnectionStatsSnapshot{WebSocketConnectionCount: 2, H1PlusConnectionCount: 3}
	tr := liveTransportsSample(modes, conns)
	if tr.H1WebSocket == nil || tr.H1Plus == nil {
		t.Fatalf("h1 carriers missing: %+v", tr)
	}
	ws, plus := tr.H1WebSocket, tr.H1Plus
	if ws.BytesTx != 500 || ws.BytesRx != 600 || ws.FramesTx != 5 || ws.FramesRx != 6 || ws.Up != 2 {
		t.Fatalf("websocket = %+v", ws)
	}
	if plus.BytesTx != 700 || plus.BytesRx != 800 || plus.FramesTx != 7 || plus.FramesRx != 8 || plus.Up != 3 {
		t.Fatalf("h1+ = %+v", plus)
	}
	// The two carriers are the whole of H1, so their sum is the H1 total.
	if ws.BytesTx+plus.BytesTx != 1200 || ws.BytesRx+plus.BytesRx != 1400 {
		t.Fatalf("carriers do not sum to the h1 total")
	}
}

// A provider with H1+ off reports a zero h1_plus rather than hiding the kind,
// so the bar always has both H1 segments.
func TestLiveTransportsKeepsH1PlusWhenIdle(t *testing.T) {
	tr := liveTransportsSample(connect.TransportModeStatsSnapshot{H1WebSocketBytesTx: 10}, connect.H1ConnectionStatsSnapshot{})
	if tr.H1Plus == nil {
		t.Fatal("h1_plus absent with H1+ off")
	}
	if tr.H1Plus.BytesTx != 0 || tr.H1Plus.Up != 0 {
		t.Fatalf("h1_plus not zero: %+v", tr.H1Plus)
	}
}

// Modes the provider never ran are left out instead of sent as zeros.
func TestLiveTransportsOmitsUnusedModes(t *testing.T) {
	tr := liveTransportsSample(connect.TransportModeStatsSnapshot{}, connect.H1ConnectionStatsSnapshot{})
	if tr.H3 != nil || tr.DNS != nil || tr.DNSPump != nil {
		t.Fatalf("unused modes reported: h3=%+v dns=%+v pump=%+v", tr.H3, tr.DNS, tr.DNSPump)
	}

	modes := connect.TransportModeStatsSnapshot{
		H3FramesTx: 1, H3BytesTx: 100, H3Up: 1,
		Dns:     connect.PtModeSnapshot{FramesRx: 2, BytesRx: 200, Up: 1},
		DnsPump: connect.PtModeSnapshot{Drops: 1},
	}
	tr = liveTransportsSample(modes, connect.H1ConnectionStatsSnapshot{})
	if tr.H3 == nil || tr.H3.BytesTx != 100 || tr.H3.Up != 1 {
		t.Fatalf("h3 = %+v", tr.H3)
	}
	if tr.DNS == nil || tr.DNS.BytesRx != 200 || tr.DNS.Up != 1 {
		t.Fatalf("dns = %+v", tr.DNS)
	}
	if tr.DNSPump == nil {
		t.Fatal("dns_pump absent after a drop was counted")
	}
	if tr.DNSPump.BytesRx != 0 {
		t.Fatalf("dns_pump counted bytes: %+v", tr.DNSPump)
	}
}

// The traffic reply stays readable by a client that does not know the block.
func TestLiveTrafficTransportsJSONIsAdditive(t *testing.T) {
	sample := liveTrafficSample(snapT0, func() connect.ProxyBandwidthTraffic {
		return connect.ProxyBandwidthTraffic{BillableRx: 1, BillableTx: 2, TotalRx: 3, TotalTx: 4, BillableRxPackets: 5, BillableTxPackets: 7}
	})
	if sample.Transports == nil {
		t.Fatal("traffic reply carries no transports block")
	}
	body, err := json.Marshal(sample)
	if err != nil {
		t.Fatal(err)
	}
	var old struct {
		BillableBytes uint64 `json:"billable_bytes"`
		TotalRxBytes  uint64 `json:"total_rx_bytes"`
	}
	if err := json.Unmarshal(body, &old); err != nil {
		t.Fatalf("old reader failed: %v", err)
	}
	if old.BillableBytes != 3 || old.TotalRxBytes != 3 {
		t.Fatalf("old reader read %+v", old)
	}
	var back LiveTraffic
	if err := json.Unmarshal(body, &back); err != nil {
		t.Fatal(err)
	}
	if back.Transports == nil || back.Transports.H1WebSocket == nil {
		t.Fatalf("block did not round trip: %+v", back.Transports)
	}
}

func TestLiveTransportsReportsFallbackConnectionGauges(t *testing.T) {
	modes := connect.TransportModeStatsSnapshot{
		H3Up:    2,
		Dns:     connect.PtModeSnapshot{Up: 3},
		DnsPump: connect.PtModeSnapshot{Drops: 1},
	}
	body, err := json.Marshal(liveTransportsSample(modes, connect.H1ConnectionStatsSnapshot{}))
	if err != nil {
		t.Fatal(err)
	}
	var back map[string]struct {
		Up *int64 `json:"up"`
	}
	if err := json.Unmarshal(body, &back); err != nil {
		t.Fatal(err)
	}
	for kind, want := range map[string]int64{"h3": 2, "dns": 3, "dns_pump": 0} {
		if got := back[kind].Up; got == nil || *got != want {
			t.Errorf("%s up = %v, want a reported %d", kind, got, want)
		}
	}
}

func TestLiveTransportsReportsAttemptsBeforeFirstConnection(t *testing.T) {
	modes := connect.TransportModeStatsSnapshot{
		H3Attempts: 2, H3ConnectFailures: 1,
		Dns:     connect.PtModeSnapshot{Attempts: 1},
		DnsPump: connect.PtModeSnapshot{Attempts: 2, ConnectFailures: 2},
	}
	tr := liveTransportsSample(modes, connect.H1ConnectionStatsSnapshot{})
	tr.H3.observe(snapT0, time.Time{}, snapT0.Add(17*time.Second), "timeout")
	raw, err := json.Marshal(tr)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]map[string]json.RawMessage
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	for kind, fields := range map[string]map[string]string{
		"h3":       {"attempts": "2", "failures": "1", "up": "0", "next_retry_ms": "17000", "last_error_class": `"timeout"`, "oldest_session_ms": ""},
		"dns":      {"attempts": "1", "failures": "0", "next_retry_ms": ""},
		"dns_pump": {"attempts": "2", "failures": "2"},
	} {
		for field, want := range fields {
			if value := string(got[kind][field]); value != want {
				t.Fatalf("%s %s = %q, want %q", kind, field, value, want)
			}
		}
	}
}

func TestSnapshotHandshakeReportsZerosAndBoundsCurves(t *testing.T) {
	curves := make([]connect.CurveCount, 12)
	for i := range curves {
		curves[i] = connect.CurveCount{Curve: "X25519", Count: int64(len(curves) - i)}
	}
	s := snapshotSessionsFromPQE(connect.PQECounts{
		Attempts: 19, Established: 15, TLSFailed: 3, Verified: 11, PQELifetime: 11,
		Curves: curves,
	}, nil)
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var got SnapshotSessions
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	h := got.Handshake
	if h == nil || *h.Attempts != 19 || *h.TLSOK != 15 || *h.TLSFailed != 3 || *h.Verified != 11 || *h.PQE != 11 ||
		h.IdentityFailed == nil || *h.IdentityFailed != 0 || h.NoPQE == nil || *h.NoPQE != 0 {
		t.Fatalf("session funnel = %+v", h)
	}
	if len(h.Curves) != 8 || *h.Curves[0].Count != 12 || *h.Curves[7].Count != 5 {
		t.Fatalf("bounded histogram = %+v", h.Curves)
	}
}

// The live TLS only peer count and the persisted all-time breakdown travel
// with the sessions block. A present zero is reported; an older provider that
// omits the fields leaves them nil so the reader keeps unknown as unknown.
func TestSnapshotSessionsReportsLiveTLSOnlyAndLifetime(t *testing.T) {
	pq := connect.PQECounts{ActivePQE: 5, ActiveClas: 2, ActiveTLSOnly: 3}
	life := &SnapshotSessionLifetime{PQE: 40, Classical: 9, TLSOnly: 7}
	s := snapshotSessionsFromPQE(pq, life)
	if s.PQE != 5 || s.Classical != 2 || s.TLSOnly == nil || *s.TLSOnly != 3 {
		t.Fatalf("live sessions = %+v tls_only=%v", s, s.TLSOnly)
	}
	if s.Lifetime == nil || s.Lifetime.PQE != 40 || s.Lifetime.Classical != 9 || s.Lifetime.TLSOnly != 7 {
		t.Fatalf("lifetime = %+v", s.Lifetime)
	}
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"tls_only":3`, `"lifetime":{"pqe":40,"classical":9,"tls_only":7}`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("missing %s in %s", want, raw)
		}
	}

	// A current provider still reports a real zero live count.
	zero := snapshotSessionsFromPQE(connect.PQECounts{}, nil)
	if zero.TLSOnly == nil || *zero.TLSOnly != 0 || zero.Lifetime != nil {
		t.Fatalf("zero sessions = %+v lifetime=%v", zero, zero.Lifetime)
	}
	zeroRaw, err := json.Marshal(zero)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(zeroRaw), `"tls_only":0`) || strings.Contains(string(zeroRaw), `"lifetime"`) {
		t.Fatalf("zero snapshot JSON = %s", zeroRaw)
	}

	// An older provider's sessions block leaves both optional fields nil.
	var old SnapshotSessions
	if err := json.Unmarshal([]byte(`{"pqe":1,"classical":2}`), &old); err != nil {
		t.Fatal(err)
	}
	if old.TLSOnly != nil || old.Lifetime != nil {
		t.Fatalf("omitted fields must stay nil: %+v", old)
	}
}
