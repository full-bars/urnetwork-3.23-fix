package urnettools

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/urnetwork/connect/internal/tui"
)

// The overview divides by the configured pool, held and trim capped included.
func TestOverviewTotalIncludesHeldAndTrimCapped(t *testing.T) {
	parked := 880
	rows := buildOverviewRows([]Provider{{}}, []*NodeSnapshot{{Proxies: SnapshotProxies{Up: 100, Held: 20, Parked: &parked}}}, nil, tui.Theme{})
	if rows[0].proxiesUp != 100 || rows[0].proxiesTotal != 1000 {
		t.Fatalf("overview = %d/%d, want 100/1000", rows[0].proxiesUp, rows[0].proxiesTotal)
	}
}

// Direct is not a proxy, so it cannot put the proxy badge up.
func TestPanelBadgeIsAboutProxies(t *testing.T) {
	previous := fetchSnapshotFn
	t.Cleanup(func() { fetchSnapshotFn = previous })
	for _, c := range []struct {
		px   SnapshotProxies
		want string
	}{
		{SnapshotProxies{Up: 1}, "[UP]"},
		{SnapshotProxies{Degraded: 2, DirectState: "up"}, "[DOWN]"},
		{SnapshotProxies{DirectState: "up"}, "[UP]"},
	} {
		fetchSnapshotFn = func(Provider) (*NodeSnapshot, json.RawMessage, error) { return &NodeSnapshot{Proxies: c.px}, nil, nil }
		got := panelProxyText(Provider{Running: true})
		if !strings.Contains(got, c.want) {
			t.Errorf("%+v: %q lacks %q", c.px, got, c.want)
		}
	}
}
