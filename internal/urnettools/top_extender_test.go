package urnettools

import (
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/internal/tui"
)

func extenderRowMap(rows []topExtenderRow) map[string]topExtenderRow {
	m := map[string]topExtenderRow{}
	for _, r := range rows {
		m[r.key] = r
	}
	return m
}

func TestTopExtenderRowsServing(t *testing.T) {
	now := time.Now()
	rows := extenderRowMap(extenderBoxRows(ExtenderReading{
		Source: SourceControlSocket, Known: true, Setting: "on", Running: true, RoleState: "serving", Activating: true,
		Ports: []ExtenderPort{{Name: "tcp 443", Up: true}, {Name: "udp 443", Up: true}, {Name: "dns 4053", Up: true}},
		Families: []ExtenderFamily{
			{IpVersion: 4, State: "activated", Ip: "203.0.113.5"},
			{IpVersion: 6, State: "failed", Detail: "no public IPv6 address"},
		},
		LiveClients: 3,
		Served:      ExtenderServed{Last24h: 120, Last7d: 800, Lifetime: 5000},
	}, now))
	if r := rows["state"]; r.value != "serving" || r.level != topGood {
		t.Errorf("state row = %+v", r)
	}
	if r := rows["ipv4"]; !strings.Contains(r.value, "ACTIVE 203.0.113.5") || r.level != topGood {
		t.Errorf("ipv4 row = %+v", r)
	}
	if r := rows["ipv6"]; !strings.Contains(r.value, "not active") || r.level != topWarn {
		t.Errorf("ipv6 row = %+v", r)
	}
	if r := rows["clients"]; r.value != "3 now" {
		t.Errorf("clients row = %+v", r)
	}
	if r := rows["served"]; !strings.Contains(r.value, "120") || !strings.Contains(r.value, "5000") {
		t.Errorf("served row = %+v", r)
	}
}

func TestTopExtenderPort53Rows(t *testing.T) {
	for _, tc := range []struct {
		name  string
		ports []ExtenderPort
		want  string
	}{
		{"bound", []ExtenderPort{{Name: "dns 53", Up: true}}, "bound"},
		{"down", []ExtenderPort{{Name: "dns 53"}}, "DOWN"},
		{"omitted", nil, "not reported"},
		{"in use", []ExtenderPort{{Name: "dns 53", Reason: "address_in_use"}}, "DOWN: address already in use"},
		{"permission", []ExtenderPort{{Name: "dns 53", Reason: "permission_denied"}}, "DOWN: permission denied"},
		{"unknown cause", []ExtenderPort{{Name: "dns 53", Reason: "unknown"}}, "DOWN: bind failed, cause unknown"},
		{"not requested", []ExtenderPort{{Name: "dns 53", Reason: "not_requested"}}, "not requested"},
		{"disabled", []ExtenderPort{{Name: "dns 53", Disabled: true}}, "off by setting"},
		{"newer reason from a newer provider", []ExtenderPort{{Name: "dns 53", Reason: "something_new"}}, "DOWN: bind failed, cause unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := extenderRowMap(extenderBoxRows(ExtenderReading{
				Source: SourceControlSocket, Running: true, Ports: tc.ports,
			}, time.Now()))
			if got := rows["dns 53"].value; got != tc.want {
				t.Fatalf("dns 53 = %q, want %q", got, tc.want)
			}
		})
	}
}

// A port nobody asked for or an operator turned off is information. A failed
// bind is a warning.
func TestTopExtenderPort53Levels(t *testing.T) {
	for reason, want := range map[string]int{
		"not_requested":     int(topInfo),
		"address_in_use":    int(topWarn),
		"permission_denied": int(topWarn),
	} {
		rows := extenderRowMap(extenderBoxRows(ExtenderReading{
			Source: SourceControlSocket, Running: true, Ports: []ExtenderPort{{Name: "dns 53", Reason: reason}},
		}, time.Now()))
		if got := int(rows["dns 53"].level); got != want {
			t.Errorf("reason %q: level %d, want %d", reason, got, want)
		}
	}
}

func TestTopExtenderRowsBlockedTcpIsBad(t *testing.T) {
	rows := extenderRowMap(extenderBoxRows(ExtenderReading{
		Source: SourceControlSocket, Known: true, Setting: "on", Running: true, RoleState: "tcp_unavailable",
		Ports:    []ExtenderPort{{Name: "tcp 443", Up: false, Error: "address already in use"}, {Name: "udp 443", Up: true}, {Name: "dns 4053", Up: true}},
		Families: []ExtenderFamily{{IpVersion: 4, State: "held"}, {IpVersion: 6, State: "held"}},
	}, time.Now()))
	if r := rows["state"]; r.level != topBad || !strings.Contains(r.value, "tcp 443") {
		t.Errorf("a blocked tcp 443 must read bad and say why: %+v", r)
	}
	if r := rows["tcp 443"]; r.value != "DOWN" || r.level != topBad {
		t.Errorf("tcp port row = %+v", r)
	}
}

func TestTopExtenderRowsOffAndUnavailable(t *testing.T) {
	off := extenderRowMap(extenderBoxRows(ExtenderReading{
		Source: SourceControlSocket, Known: true, Setting: "off", RoleState: "off",
		OffReason: "turned off by control socket. Turn it back on with: urnet-tools extender on",
	}, time.Now()))
	if r := off["state"]; r.value != "OFF" || r.level != topWarn {
		t.Errorf("off state row = %+v", r)
	}
	if r := off["turn on"]; !strings.Contains(r.value, "urnet-tools extender on") {
		t.Errorf("off must say how to turn it on: %+v", r)
	}
	if rows := extenderBoxRows(ExtenderReading{Source: SourceUnknown}, time.Now()); len(rows) != 0 {
		t.Errorf("a provider that cannot answer gets no box (older builds), got %+v", rows)
	}
}

// The box is fetched off the UI loop and throttled, and a reading fetched for an
// earlier provider is dropped.
func TestTopModelExtenderFetchIsThrottledAndGenerationChecked(t *testing.T) {
	m := &topModel{providers: []Provider{{StateDir: "/x"}}, interval: time.Second}
	now := time.Now()
	gen, _, ok := m.wantExtender(now)
	if !ok {
		t.Fatal("first extender fetch must be wanted")
	}
	if _, _, ok := m.wantExtender(now.Add(time.Millisecond)); ok {
		t.Fatal("a second fetch while one is in flight must not be started")
	}
	m.applyExtender(gen+1, ExtenderReading{Source: SourceControlSocket, Known: true})
	if m.extender.Source == SourceControlSocket {
		t.Fatal("a reading for another generation was applied")
	}
	m.applyExtender(gen, ExtenderReading{Source: SourceControlSocket, Known: true})
	if m.extender.Source != SourceControlSocket || m.extenderBusy {
		t.Fatal("the current reading was not applied or the busy flag stayed set")
	}
	if _, _, ok := m.wantExtender(now.Add(10 * time.Millisecond)); ok {
		t.Fatal("a fetch right after one finished must wait for the interval")
	}
	if _, _, ok := m.wantExtender(now.Add(5 * time.Second)); !ok {
		t.Fatal("a fetch after the interval must be wanted again")
	}
}

func TestTopModelExtenderStateResetOnSelectProvider(t *testing.T) {
	m := &topModel{
		providers: []Provider{{StateDir: "/a"}, {StateDir: "/b"}},
		interval:  time.Second,
	}
	now := time.Now()
	gen, _, ok := m.wantExtender(now)
	if !ok {
		t.Fatal("expected first extender fetch to be wanted")
	}
	if !m.extenderBusy {
		t.Fatal("expected extenderBusy to be true while fetch is in flight")
	}

	m.extender = ExtenderReading{Source: SourceControlSocket, Known: true}
	m.selectProvider(1)
	if m.extenderBusy || m.extender.Known || !m.lastExtender.IsZero() {
		t.Fatal("provider switch did not reset extender state")
	}
	newGen, _, ok := m.wantExtender(now)
	if !ok {
		t.Fatal("expected a fetch for the new provider")
	}
	m.applyExtender(gen, ExtenderReading{Source: SourceControlSocket, Known: true})
	if !m.extenderBusy || m.extender.Known {
		t.Fatal("stale response changed the new provider's in-flight fetch")
	}
	m.applyExtender(newGen, ExtenderReading{Source: SourceControlSocket, Known: true})
	if m.extenderBusy || !m.extender.Known {
		t.Fatal("new provider's response was not applied")
	}
}

// The box is on screen, under Resources, with the numbers an operator reads.
func TestTopRendersTheExtenderBox(t *testing.T) {
	m := modelWithProxies(t, 1, 0, 0, 0)
	m.extender = ExtenderReading{
		Source: SourceControlSocket, Known: true, Setting: "on", Running: true, RoleState: "serving", Activating: true,
		Ports: []ExtenderPort{{Name: "tcp 443", Up: true}, {Name: "udp 443", Up: true}, {Name: "dns 4053", Up: true}},
		Families: []ExtenderFamily{
			{IpVersion: 4, State: "activated", Ip: "203.0.113.5"},
			{IpVersion: 6, State: "failed", Detail: "no public IPv6"},
		},
		LiveClients: 3,
		Served:      ExtenderServed{Last24h: 120, Last7d: 800, Lifetime: 5000},
	}
	txt, _ := showOnSim(t, m, 120, 50)
	for _, want := range []string{"Extender", "serving", "ACTIVE 203.0.113.5", "not active", "3 now", "120 24h"} {
		if !strings.Contains(txt, want) {
			t.Errorf("screen is missing %q:\n%s", want, txt)
		}
	}
}

func TestTopExtenderIPv6UsesMiddleTruncationAndFitsOnWideScreen(t *testing.T) {
	m := modelWithProxies(t, 1, 0, 0, 0)
	m.extender = ExtenderReading{
		Source: SourceControlSocket, Known: true, Setting: "on", Running: true, RoleState: "serving", Activating: true,
		Ports: []ExtenderPort{{Name: "tcp 443", Up: true}, {Name: "udp 443", Up: true}, {Name: "dns 4053", Up: true}},
		Families: []ExtenderFamily{
			{IpVersion: 4, State: "activated", Ip: "203.0.113.5"},
			{IpVersion: 6, State: "activated", Ip: "2602:f7a3:0:2b00:1234:5678:9abc:def0"},
		},
		LiveClients: 3,
		Served:      ExtenderServed{Last24h: 120, Last7d: 800, Lifetime: 5000},
	}
	narrow, _ := showOnSim(t, m, 120, 50)
	if !strings.Contains(narrow, "ACTIVE 260…9abc:def0") {
		t.Fatalf("120-col screen should middle-truncate long IPv6:\n%s", narrow)
	}
	wide, _ := showOnSim(t, m, 150, 50)
	if !strings.Contains(wide, "ACTIVE 2602:f7a3:") || !strings.Contains(wide, "9abc:def0") {
		t.Fatalf("150-col screen should show wider IPv6:\n%s", wide)
	}
}

// A provider that cannot report the extender gets no box at all.
func TestTopLeavesOutTheExtenderBoxWhenUnreported(t *testing.T) {
	m := modelWithProxies(t, 1, 0, 0, 0)
	m.extender = ExtenderReading{Source: SourceUnknown}
	txt, _ := showOnSim(t, m, 120, 50)
	if strings.Contains(txt, "Extender") {
		t.Errorf("an unreported extender must not draw a box:\n%s", txt)
	}
}

func TestTopExtenderDiscoveryVisibility(t *testing.T) {
	for _, tc := range []struct {
		state string
		peers int
		want  topLevel
	}{
		{"running", 4, topGood}, {"running", 0, topWarn}, {"waiting", 0, topWarn}, {"failed", 0, topBad},
	} {
		r := ExtenderReading{Source: SourceControlSocket, Known: true, Running: true, Discovery: &ExtenderDiscovery{State: tc.state, Requested: "on", Peers: tc.peers, FeedSubscribers: 3, PeerId: "peer-123", Failure: ""}}
		messages, failures := uint64(12), uint64(2)
		r.Discovery.MessagesAccepted = &messages
		r.Discovery.ApplyErrors = &failures
		row := extenderRowMap(extenderBoxRows(r, time.Now()))["gossip"]
		if row.level != tc.want || !strings.Contains(row.value, tc.state) {
			t.Fatalf("%s: %+v", tc.state, row)
		}
		m := newTopModel(nil, 0, 0, tui.DefaultTheme(), nil)
		m.extender = r
		b := tui.New(80, 5)
		m.drawCarriers(b)
		if got := b.String(); !strings.Contains(got, "peer-123") || !strings.Contains(got, "feeds 3") || !strings.Contains(got, "gossip messages 12") {
			t.Fatalf("missing discovery details: %s", got)
		}
	}
}

func TestTopExtenderRetainsLastGoodReading(t *testing.T) {
	m := &topModel{providerExt: make([]ExtenderReading, 1)}
	m.applyExtender(0, ExtenderReading{Source: SourceUnknown})
	if m.hasExtender() {
		t.Fatal("never answered must remain hidden")
	}
	m.applyExtender(0, ExtenderReading{Source: SourceControlSocket, Known: true, Running: true})
	m.applyExtender(0, ExtenderReading{Source: SourceUnknown})
	if !m.hasExtender() || !m.extender.Stale || !m.providerExt[0].Stale {
		t.Fatal("failed fetch lost or failed to mark reading")
	}
	if got := overviewExtender(m.extender); got != "stale" {
		t.Fatalf("overview = %q", got)
	}
	if got := extenderBoxRows(m.extender, time.Time{}); len(got) != 1 || got[0].level != topWarn {
		t.Fatalf("stale rows = %+v", got)
	}
	m.applyExtender(0, ExtenderReading{Source: SourceControlSocket, Known: true})
	if !m.hasExtender() || m.extender.Stale || m.extender.Running {
		t.Fatal("recovery did not replace stale reading")
	}
}

func TestTopExtenderBoxSurvivesFailedFetch(t *testing.T) {
	m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	m.apply(0, topFlowing(t), nil)
	for i, reading := range []ExtenderReading{{Source: SourceControlSocket, Known: true, Running: true}, {Source: SourceUnknown}, {Source: SourceControlSocket, Known: true, Running: true}} {
		m.applyExtender(m.gen, reading)
		m.render(tui.New(120, 60))
		if !m.showExtender {
			t.Fatalf("box disappeared at step %d", i)
		}
	}
}
