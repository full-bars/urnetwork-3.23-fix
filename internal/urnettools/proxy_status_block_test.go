package urnettools

import (
	"fmt"
	"strings"
	"testing"
)

// The owner-approved block: N connected, M not connected with its parts, and
// the before-restart line. It replaces the old proxies row and saved up row.
func TestProxyBlockRendersOwnerLayout(t *testing.T) {
	s := &NodeSnapshot{
		State: "flowing",
		Proxies: SnapshotProxies{
			Up: 528, Connecting: 189, Held: 15, Degraded: 1, Dead: 0,
			SavedUnreached: 71,
		},
	}
	got := renderLiveBlock(s, liveOpts{}, "")
	want := "  proxies     528 connected\n" +
		"              205 not connected: 189 connecting, 15 held by the platform, 1 dropped\n" +
		"              Of the proxies that worked before the restart, 71 are not back yet\n"
	if !strings.Contains(got, want) {
		t.Fatalf("block mismatch:\n--- got ---\n%s\n--- want lines ---\n%s", got, want)
	}
	if strings.Contains(got, "saved up") {
		t.Fatalf("old saved up row still rendered:\n%s", got)
	}
}

// Zero parts are left out, including dead; the total is the exact sum of the
// parts that are listed.
func TestProxyBlockOmitsZeroParts(t *testing.T) {
	cases := []struct {
		name string
		p    SnapshotProxies
		want string
		bad  []string
	}{
		{
			name: "dead zero",
			p:    SnapshotProxies{Up: 10, Connecting: 2, Held: 1},
			want: "3 not connected: 2 connecting, 1 held by the platform",
			bad:  []string{"dropped", "dead"},
		},
		{
			name: "dropped zero",
			p:    SnapshotProxies{Up: 10, Dead: 2},
			want: "2 not connected: 2 dead",
			bad:  []string{"connecting", "dropped", "held"},
		},
		{
			name: "sum zero omits second line",
			p:    SnapshotProxies{Up: 10},
			want: "10 connected",
			bad:  []string{"not connected", "Of the proxies"},
		},
		{
			name: "saved zero omits third line",
			p:    SnapshotProxies{Up: 10, Degraded: 2},
			want: "2 not connected: 2 dropped",
			bad:  []string{"Of the proxies", "not back yet"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out := renderLiveBlock(&NodeSnapshot{Proxies: c.p}, liveOpts{}, "")
			if !strings.Contains(out, c.want) {
				t.Fatalf("missing %q:\n%s", c.want, out)
			}
			for _, bad := range c.bad {
				if strings.Contains(out, bad) {
					t.Fatalf("unexpected %q:\n%s", bad, out)
				}
			}
			b := proxyPoolBreakdown(c.p)
			partsSum := 0
			for _, part := range b.Parts {
				var n int
				if _, err := fmt.Sscanf(part, "%d", &n); err != nil {
					t.Fatalf("part %q has no leading count: %v", part, err)
				}
				partsSum += n
			}
			if b.NotConnected != partsSum {
				t.Fatalf("not connected %d != sum of parts %d (%v)", b.NotConnected, partsSum, b.Parts)
			}
		})
	}
}

// singular/plural: the third line says "is" for one proxy and parts keep
// their singular form, including every part non-zero at once.
func TestProxyBlockSingularPluralAndDead(t *testing.T) {
	p := SnapshotProxies{
		Up: 1, Connecting: 1, Held: 1, Degraded: 1, Dead: 1,
		SavedUnreached: 1,
	}
	out := renderLiveBlock(&NodeSnapshot{Proxies: p}, liveOpts{}, "")
	for _, want := range []string{
		"1 connected",
		"4 not connected: 1 connecting, 1 held by the platform, 1 dropped, 1 dead",
		"Of the proxies that worked before the restart, 1 is not back yet",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, " are not back yet") {
		t.Fatalf("singular count used plural verb:\n%s", out)
	}
}

func TestProxyBlockWrapsWithinEightyColumns(t *testing.T) {
	s := &NodeSnapshot{Proxies: SnapshotProxies{
		Up: 528, Connecting: 189, Held: 15, Degraded: 1, Dead: 2, SavedUnreached: 71,
	}}
	out := renderLiveBlock(s, liveOpts{Width: 80}, "")
	for _, ln := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if n := len([]rune(ln)); n > 80 {
			t.Fatalf("line is %d columns, want <= 80: %q", n, ln)
		}
	}
	for _, want := range []string{"528 connected", "207 not connected:", "1 dropped", "2 dead", "71 are not back yet"} {
		if !strings.Contains(out, want) {
			t.Fatalf("wrapped block lost %q:\n%s", want, out)
		}
	}
}

// Direct is never counted as a proxy: the direct capability row stays apart
// and adds nothing to the proxy counts.
func TestProxyBlockNeverCountsDirect(t *testing.T) {
	s := &NodeSnapshot{Proxies: SnapshotProxies{
		Up: 3, Direct: &SnapshotDirectCapability{UDP: "ok", IPv6: "yes"},
	}}
	out := renderLiveBlock(s, liveOpts{}, "")
	if !strings.Contains(out, "  proxies     3 connected\n") {
		t.Fatalf("proxy line wrong:\n%s", out)
	}
	if strings.Contains(out, "4 connected") {
		t.Fatalf("direct was counted as a proxy:\n%s", out)
	}
	if !strings.Contains(out, "  direct") {
		t.Fatalf("direct capability row missing:\n%s", out)
	}
}

// The one-line status summary and its brief tail carry the same meaning.
func TestStatusSummaryProxyBlockMeaning(t *testing.T) {
	rows := makeStatusRows(Provider{Running: true}, &NodeSnapshot{Proxies: SnapshotProxies{
		Up: 528, Connecting: 189, Held: 15, Degraded: 1, Dead: 0, SavedUnreached: 71,
	}}, ExtenderReading{}, nil)
	var got string
	for _, row := range rows {
		if row.Name == "Proxies" {
			got = row.Text
		}
	}
	want := "528 connected, 205 not connected: 189 connecting, 15 held by the platform, 1 dropped, 71 not back yet"
	if got != want {
		t.Fatalf("summary text = %q, want %q", got, want)
	}
	if brieftxt := statusBriefLine(statusData{Snapshot: &NodeSnapshot{}, Rows: rows}); !strings.Contains(brieftxt, "528/733 proxies") {
		t.Fatalf("brief line = %q", brieftxt)
	}
}

func TestStatusBriefProxiesParsesNewText(t *testing.T) {
	cases := []struct {
		text string
		want string
	}{
		{"58 connected", "58/58 proxies"},
		{"58 connected, 2 not connected: 2 dropped", "58/60 proxies"},
		{"58 connected, 5 not connected: 3 connecting, 2 held by the platform, 3 parked", "58/63 proxies"},
		{"528 connected, 71 not back yet", "528/528 proxies"},
		{"58 connected, 5 parked", "58/58 proxies"},
		{"58 connected, plus direct, 2 not connected: 2 dropped, trim 9/9", "58/60 proxies"},
		{"0 connected", "0/0 proxies"},
		{"unavailable", "0/0 proxies"},
	}
	for _, c := range cases {
		if got := statusBriefProxies(c.text); got != c.want {
			t.Errorf("statusBriefProxies(%q) = %q, want %q", c.text, got, c.want)
		}
	}
}

func TestDirectIsNamedAndNeverCounted(t *testing.T) {
	for state, want := range map[string]string{
		"": "2 connected", "none": "2 connected", "up": "2 connected, plus direct", "dead": "2 connected, direct dead",
	} {
		if got := proxyPoolBreakdown(SnapshotProxies{Up: 2, DirectState: state}).ConnectedLine(); got != want {
			t.Errorf("state %q: %q, want %q", state, got, want)
		}
	}
	m := &topModel{snap: &NodeSnapshot{Proxies: SnapshotProxies{Up: 2, DirectState: "up"}}}
	if got := m.probeCoverageTotals().up; got != 2 {
		t.Errorf("coverage up = %d, want 2", got)
	}
	m.snap.Proxies.DirectState = ""
	if got := m.probeCoverageTotals().up; got != 1 {
		t.Errorf("older provider coverage up = %d, want 1", got)
	}
}

func TestProxyPoolSplitsOutFailedLogins(t *testing.T) {
	got := statusProxyText(SnapshotProxies{Up: 80, Connecting: 20, LoginFailing: 5})
	want := "80 connected, 20 not connected: 15 connecting, 5 failing to log in"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
