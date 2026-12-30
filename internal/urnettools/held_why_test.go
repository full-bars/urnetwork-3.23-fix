package urnettools

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHeldWhyCounts(t *testing.T) {
	for _, tc := range []struct {
		why  *SnapshotHeldWhy
		want string
	}{
		{nil, ""},
		{&SnapshotHeldWhy{}, ""},
		{&SnapshotHeldWhy{NetworkChecks: 13, Reliability: 1, Unknown: 2}, "13 network checks, 1 reliability, 2 unknown"},
		{&SnapshotHeldWhy{Direct: "network_checks"}, "direct: network checks"},
		{&SnapshotHeldWhy{Reliability: 1, Direct: "bogus\x1b"}, "1 reliability, direct: unknown"},
	} {
		if got := heldWhyCounts(tc.why); got != tc.want {
			t.Errorf("heldWhyCounts(%+v) = %q, want %q", tc.why, got, tc.want)
		}
	}
}

func TestReadHeldClientsKeepsOnlyCleanFreshText(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)
	file := `{"updated":"2030-01-01T11:59:00Z","clients":[
	 {"proxy":"user:secretpass@10.0.0.1:1080","proxy_id":3,"cause":"network_checks","check_status":"failed","checked_at":"2030-01-01T11:58:00Z","next_trial_time":"2030-01-01T18:00:00Z"},
	 {"proxy":"direct","cause":"\u001b[2J","reason":"\u001b[2J","checked_at":"2030-01-01T11:58:00Z","check_status":"evil","next_trial_time":"soon"}]}`
	if err := os.WriteFile(filepath.Join(dir, heldWhyFileName), []byte(file), 0o600); err != nil {
		t.Fatal(err)
	}
	held := readHeldClients(dir, now)
	var out bytes.Buffer
	writeHeldClients(&out, held, 20)
	text := out.String()
	for _, want := range []string{
		"Held by the client limit (2):",
		"proxy[3] 10.0.0.1:1080  failed its network checks, check failed, next check from 2030-01-01T18:00:00Z",
		"direct  the platform gave no cause\n",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("output lacks %q:\n%s", want, text)
		}
	}
	for _, bad := range []string{"secretpass", "\x1b", "evil", "soon"} {
		if strings.Contains(text, bad) {
			t.Errorf("output holds %q:\n%s", bad, text)
		}
	}
	if got := readHeldClients(dir, now.Add(time.Hour)); got != nil {
		t.Errorf("a left over file was read: %+v", got)
	}
	if got := readHeldClients(t.TempDir(), now); got != nil {
		t.Errorf("no file must be no held clients: %+v", got)
	}
}

func TestHeldWhyLineSaysWhatIsKnown(t *testing.T) {
	at := "2030-01-01T11:00:00Z"
	next := "2030-01-01T18:00:00Z"
	for _, tc := range []struct {
		client ProxyDoctorHeld
		want   string
	}{
		{ProxyDoctorHeld{Cause: "unknown"}, "no recent answer from the platform"},
		{ProxyDoctorHeld{Cause: "unknown", CheckedAt: at, Reason: "client_limit"}, "the platform gave no cause"},
		{ProxyDoctorHeld{Cause: "unknown", CheckedAt: at, Reason: "client_limit", CheckStatus: "failed", NextTrialTime: next},
			"the platform gave no cause, check failed, next check from " + next},
		{ProxyDoctorHeld{Cause: "unknown", CheckedAt: at, Reason: "client_limit", CheckStatus: "running"}, "network check running"},
		{ProxyDoctorHeld{Cause: "unknown", CheckedAt: at, Reason: "client_limit", CheckStatus: "passed"}, "check passed, waiting for the hold to end"},
		{ProxyDoctorHeld{Cause: "unknown", CheckedAt: at, Reason: "not_connected"}, "the platform does not report a client limit hold (reason: not_connected)"},
		{ProxyDoctorHeld{Cause: "reliability", CheckedAt: at, Reason: "client_limit", CheckStatus: "failed"},
			"its connection was not steady enough (reliability), check failed"},
	} {
		if got := heldWhyLine(tc.client); got != tc.want {
			t.Errorf("heldWhyLine(%+v) = %q, want %q", tc.client, got, tc.want)
		}
	}
}

func TestWriteHeldClientsCutsALongList(t *testing.T) {
	held := make([]ProxyDoctorHeld, 25)
	for i := range held {
		held[i] = ProxyDoctorHeld{Proxy: "10.0.0.1:1080", ProxyID: i + 1, Cause: "unknown"}
	}
	var out bytes.Buffer
	writeHeldClients(&out, held, 20)
	if !strings.Contains(out.String(), "... and 5 more") {
		t.Errorf("the list was not cut:\n%s", out.String())
	}
}

func TestStatusShowsWhyClientsAreHeld(t *testing.T) {
	s := &NodeSnapshot{State: "degraded", Proxies: SnapshotProxies{Up: 10, Held: 14, HeldUntilMin: 1893499200, HeldUntilMax: 1893499800,
		HeldWhy: &SnapshotHeldWhy{NetworkChecks: 13, Reliability: 1}}}
	var summary strings.Builder
	for _, row := range makeStatusRows(Provider{}, s, ExtenderReading{}, nil) {
		summary.WriteString(row.Text + "\n")
	}
	if !strings.Contains(summary.String(), "held because: 13 network checks, 1 reliability") {
		t.Errorf("summary lacks the causes:\n%s", summary.String())
	}
	s.Proxies.HeldWhy = nil
	summary.Reset()
	for _, row := range makeStatusRows(Provider{}, s, ExtenderReading{}, nil) {
		summary.WriteString(row.Text + "\n")
	}
	if strings.Contains(summary.String(), "held because") {
		t.Errorf("causes shown with none known:\n%s", summary.String())
	}
}

func TestLiveStatusAndTopShowWhyClientsAreHeld(t *testing.T) {
	s := &NodeSnapshot{State: "degraded", Proxies: SnapshotProxies{Up: 10, Held: 14, HeldUntilMin: 1893499200, HeldUntilMax: 1893499800,
		HeldWhy: &SnapshotHeldWhy{NetworkChecks: 13, Reliability: 1}}}
	block := renderLiveBlock(s, liveOpts{}, "")
	if !strings.Contains(block, "held because") || !strings.Contains(block, "13 network checks") {
		t.Errorf("live status lacks the causes:\n%s", block)
	}
	s.Proxies.HeldWhy = nil
	if block := renderLiveBlock(s, liveOpts{}, ""); strings.Contains(block, "held because") {
		t.Errorf("causes shown with none known:\n%s", block)
	}
}
