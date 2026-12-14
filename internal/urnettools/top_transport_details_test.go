package urnettools

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/internal/tui"
)

func TestTopTransportDiagnosticsFrames(t *testing.T) {
	full := `{
		"h3":{"up":2,"bytes_tx":57540,"attempts":140,"failures":13,"last_error_class":"timeout","oldest_session_ms":1460000,"datagram_drops":2},
		"h1_websocket":{"up":1,"attempts":60,"failures":10,"oldest_session_ms":822000},
		"h1_plus":{"up":769,"bytes_rx":9711420,"attempts":1120,"failures":118,"last_error_class":"io","oldest_session_ms":7380000},
		"dns":{"up":0,"attempts":110,"failures":17,"last_error_class":"canceled","next_retry_ms":12000},
		"dns_pump":{"up":0,"attempts":3,"failures":2,"next_retry_ms":920}
	}`
	old := `{"h3":{"bytes_tx":57540},"h1_websocket":{"up":1},"h1_plus":{"up":769,"bytes_rx":9711420},"dns":{"up":0},"dns_pump":{"up":0}}`
	partial := `{"h3":{"up":2,"bytes_tx":57540,"attempts":0,"datagram_drops":0},"h1_websocket":{"up":1},"h1_plus":{"up":769,"bytes_rx":9711420,"attempts":1120},"dns":{"up":0},"dns_pump":{"up":0}}`
	before := `{
		"h3":{"attempts":137,"failures":12,"datagram_drops":0},"h1_websocket":{"attempts":60,"failures":10},
		"h1_plus":{"attempts":1116,"failures":117},"dns":{"attempts":110,"failures":17},"dns_pump":{"attempts":3,"failures":2}
	}`
	handshake := `{
		"attempts":2743,"tls_ok":2607,"tls_failed":128,"verified":2351,"identity_failed":12,"pqe":2081,"no_pqe":270,
		"curves":[{"curve":"X25519MLKEM768","count":2292},{"curve":"X25519","count":315}]
	}`
	for _, tc := range []struct {
		name, mode, current, stages string
		width, height               int
		ascii, first                bool
	}{
		{"full_on_200", "on", full, handshake, 200, 32, false, false},
		{"full_direct_80", "direct", full, handshake, 80, 24, false, false},
		{"full_on_88", "on", full, handshake, 88, 27, false, false},
		{"full_ascii_120", "on", full, handshake, 120, 30, true, false},
		{"partial_200", "direct", partial, `{"attempts":17,"verified":0,"identity_failed":0}`, 200, 27, false, false},
		{"old_200", "", old, "", 200, 27, false, false},
		{"first_on_200", "on", full, handshake, 200, 28, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			th := tui.DefaultTheme()
			if tc.ascii {
				th = tui.MonoTheme()
			}
			m := newTestModel(th, []Provider{demoProvider()}, &fakeClock{t: topBase})
			snap := topFlowing(t)
			snap.H3Mode = tc.mode
			if tc.stages != "" {
				if err := json.Unmarshal([]byte(tc.stages), &snap.Sessions.Handshake); err != nil {
					t.Fatal(err)
				}
			}
			m.apply(0, snap, nil)
			var prev, cur LiveTransports
			if !tc.first {
				if err := json.Unmarshal([]byte(before), &prev); err != nil {
					t.Fatal(err)
				}
				m.transportsHistory.push(transportTestBase, &prev)
			}
			if err := json.Unmarshal([]byte(tc.current), &cur); err != nil {
				t.Fatal(err)
			}
			m.transportsHistory.push(transportTestBase+int64(time.Minute), &cur)
			m.page = pageByID("transports")
			got, _ := showOnSim(t, m, tc.width, tc.height)
			assertGolden(t, "top_transport_details_"+tc.name, got)
		})
	}
}

func TestTopTransportDemoFrame(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 9, 21, 12, 0, 0, 0, time.UTC)}
	p := demoProvider()
	src := demoTopSource{now: clock.Now, live: &demoLive{}}
	m := newTestModel(tui.DefaultTheme(), []Provider{p}, clock)
	for i := 0; i <= 60; i++ {
		if i == 0 || i == 60 {
			snap, err := src.Fetch(p)
			if err != nil {
				t.Fatal(err)
			}
			m.apply(m.gen, snap, nil)
		}
		traffic, err := src.FetchTraffic(p)
		if err != nil {
			t.Fatal(err)
		}
		m.applyTraffic(m.gen, traffic, nil)
		clock.t = clock.t.Add(time.Second)
	}
	m.page = pageByID("transports")
	got, _ := showOnSim(t, m, 140, 30)
	assertGolden(t, "top_transport_details_demo_140", got)
}

func TestTransportColumnsKeepOmittedValuesBlank(t *testing.T) {
	var live LiveTransports
	if err := json.Unmarshal([]byte(`{"h3":{"attempts":0,"last_error_stage":"dial","last_error_class":"timeout"},"h1_websocket":{"up":1}}`), &live); err != nil {
		t.Fatal(err)
	}
	table := tui.Table{Rows: make([]tui.Row, 2)}
	shares := []TransportWindowShare{{Kind: "h3"}, {Kind: "h1_websocket"}}
	addTransportColumns(&table, shares, &live, nil, 0, 198)
	if len(table.Columns) != 2 || table.Columns[0].Title != "attempts" || table.Columns[1].Title != "last error" {
		t.Fatalf("columns = %+v", table.Columns)
	}
	if got := strings.Join(table.Rows[0].Cells, "|"); got != "0 since start|dial/timeout" {
		t.Fatalf("present cells = %q", got)
	}
	if got := strings.Join(table.Rows[1].Cells, "|"); got != "|" {
		t.Fatalf("older-provider cells = %q, want two empty cells", got)
	}
}

func TestTransportCountersPerSecond(t *testing.T) {
	for _, tc := range []struct {
		name      string
		cur, prev *uint64
		span      time.Duration
		want      string
	}{
		{"absent", nil, new(uint64(2)), time.Minute, ""},
		{"missing reference", new(uint64(14)), nil, time.Minute, "14 since start"},
		{"reset", new(uint64(2)), new(uint64(14)), time.Minute, "2 since start"},
		{"interval", new(uint64(3)), new(uint64(2)), 30 * time.Second, "2/min"},
		{"zero", new(uint64(3)), new(uint64(3)), time.Minute, "0/min"},
		{"same sample time", new(uint64(3)), new(uint64(2)), 0, "3 since start"},
		{"fractional", new(uint64(5)), new(uint64(2)), 6 * time.Minute, "0.5/min"},
		{"three digits", new(uint64(150)), new(uint64(0)), time.Minute, "150/min"},
		{"round thousand", new(uint64(1000)), new(uint64(0)), time.Minute, "1000/min"},
		{"retry storm", new(uint64(1234)), new(uint64(0)), time.Minute, "1234/min"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := transportCounter(tc.cur, tc.prev, tc.span); got != tc.want {
				t.Fatalf("counter = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTopTransportCountersResetWhenProviderRestarts(t *testing.T) {
	prev, cur := mixedWindow()
	m, _ := transportsModel(t, tui.DefaultTheme(), 120, 40, time.Minute, prev, cur)
	before := *m.snap
	before.StartedAt = "2026-12-11T07:00:00Z"
	after := before
	after.StartedAt = "2026-12-11T08:00:00Z"
	m.snap = &before

	m.apply(m.gen, &after, nil)
	m.applyTraffic(m.gen, &LiveTraffic{AtUnixNano: transportTestBase + int64(2*time.Minute), Transports: prev}, nil)
	if _, ok := m.transportsHistory.newest(); ok {
		t.Fatal("restart kept the old counters or accepted an in-flight reply")
	}
}
