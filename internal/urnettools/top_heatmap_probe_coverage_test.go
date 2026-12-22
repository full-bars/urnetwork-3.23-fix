package urnettools

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/internal/tui"
)

// probeCoverageOwnerFixture builds a deterministic model shaped like the
// owner's ~4450-proxy production node: 4449 proxies (4213 up + 13 degraded =
// 4226 online, 212 dead, 11 connecting) plus direct index 0 (counted in the
// snapshot up total, as the provider's health counters do); IPv6 103 yes, 29
// no, 4083 unknown, 11 not probed; IPv6 UDP 1 yes, 101 unknown, 1 without a
// UDP6 record; UDP 3637 ok, 558 no UDP (540 no_relay + 18 mismatch), 30
// unknown, 1 unchecked. The IPv6 and UDP breakdowns both sum to the 4226
// online proxies.
func probeCoverageOwnerFixture(t *testing.T, th tui.Theme) *topModel {
	t.Helper()
	clock := &fakeClock{t: topBase}
	m := newTestModel(th, topProviders(1), clock)
	m.colorDepth = tui.DepthTrue
	snap := topFlowing(t)
	snap.Proxies = SnapshotProxies{
		Up:         4214, // 4213 proxies plus the direct entry
		Degraded:   13,
		Connecting: 11,
		Dead:       212,
		UDP: &SnapshotProxyUDP{
			OK:        3637,
			NoRelay:   540,
			Mismatch:  18,
			Unknown:   30,
			Unchecked: 1,
		},
		IPv6: &SnapshotProxyIPv6{
			Yes:        103,
			No:         29,
			Unknown:    4083,
			NotProbed:  11,
			UDPYes:     1,
			UDPNo:      0,
			UDPUnknown: 101,
		},
	}
	m.apply(0, snap, nil)

	const totalPool = 4449 // 4213 up + 13 degraded + 11 connecting + 212 dead
	cells := make([]proxyCell, 0, totalPool+1)
	cells = append(cells, proxyCell{index: 0, state: connect.ProxyCellUp, bucket: 4, clients: 8})
	detail := make(map[int]ProxyCellDetail, totalPool+1)
	detail[0] = ProxyCellDetail{Index: 0, State: connect.ProxyCellUp, UDP: "direct", Clients: 8}

	// Spread the states deterministically over indices 1..4449 so the map
	// beside the bars shows a stable mix of every state.
	deadLeft := 212
	connLeft := 11
	degLeft := 13
	onlineIdx := make([]int, 0, totalPool)
	for i := 1; i <= totalPool; i++ {
		state := uint8(connect.ProxyCellUp)
		bucket := uint8((i*7 + 1) % 7)
		clients := uint8(1 + i%5)
		switch {
		case deadLeft > 0 && i%21 == 3:
			state = connect.ProxyCellDead
			bucket, clients = 0, 0
			deadLeft--
		case connLeft > 0 && i%397 == 17:
			state = connect.ProxyCellConnecting
			bucket, clients = 0, 0
			connLeft--
		case degLeft > 0 && i%331 == 29:
			state = connect.ProxyCellDegraded
			bucket = 1
			degLeft--
		}
		cells = append(cells, proxyCell{index: i, state: state, bucket: bucket, clients: clients})
		detail[i] = ProxyCellDetail{
			Index:      i,
			Addr:       fmt.Sprintf("198.51.100.%d:%d", (i%250)+1, 10000+(i%1000)),
			State:      state,
			Clients:    int64(clients),
			AgeSeconds: int64(7200 + i*10),
		}
		if state == connect.ProxyCellUp || state == connect.ProxyCellDegraded {
			onlineIdx = append(onlineIdx, i)
		}
	}
	n := len(onlineIdx)
	ipv6Cat := make([]string, n)
	udpCat := make([]string, n)
	place := func(cats []string, cat string, count, stride int) {
		for k := 0; k < count; k++ {
			pos := (k*stride + 5) % n
			for pos < len(cats) && cats[pos] != "" {
				pos = (pos + 1) % n
			}
			if pos < len(cats) {
				cats[pos] = cat
			}
		}
	}
	place(ipv6Cat, "yes", 103, 37)
	place(ipv6Cat, "no", 29, 149)
	place(ipv6Cat, "notprobed", 11, 389)
	place(udpCat, "no_relay", 540, 8)
	place(udpCat, "mismatch", 18, 233)
	place(udpCat, "unknown", 30, 139)
	place(udpCat, "unchecked", 1, 2500)
	for i := range ipv6Cat {
		if ipv6Cat[i] == "" {
			ipv6Cat[i] = "unknown"
		}
		if udpCat[i] == "" {
			udpCat[i] = "ok"
		}
	}

	udp6Yes, udp6Unknown, udp6None := 1, 101, 1
	for pos, idx := range onlineIdx {
		d := detail[idx]
		switch ipv6Cat[pos] {
		case "yes":
			d.IPv6 = "yes"
			d.IPv6Exit = fmt.Sprintf("2001:db8::%x", idx)
			switch {
			case udp6Yes > 0:
				d.IPv6UDP = "yes"
				udp6Yes--
			case udp6Unknown > 0:
				d.IPv6UDP = "unknown"
				udp6Unknown--
			case udp6None > 0:
				d.IPv6UDP = ""
				udp6None--
			}
		case "no":
			d.IPv6 = "no"
		case "notprobed":
			d.IPv6 = ""
		default:
			d.IPv6 = "unknown"
		}
		d.UDP = udpCat[pos]
		detail[idx] = d
	}

	m.applyProxyCells(0, cells, nil)
	m.applyProxyCellDetail(0, detail, nil)
	m.proxyHeatmapView = heatmapViewProbeCoverage
	m.setHeatmapView(heatmapViewProbeCoverage)
	return m
}

func TestProbeCoverageGolden140x40(t *testing.T) {
	m := probeCoverageOwnerFixture(t, tui.DefaultTheme())
	got, _ := showOnSim(t, m, 140, 40)
	assertGolden(t, "top_proxy_probe_coverage_140x40", got)
	for i, line := range strings.Split(strings.TrimRight(got, "\n"), "\n") {
		if w := tui.StringWidth(line); w > 140 {
			t.Fatalf("row %d is %d cells in a 140 wide screen", i, w)
		}
	}
	for _, want := range []string{
		"Proxies [Probe coverage]",
		"4,449 proxies  4,226 online  212 dead  11 connecting",
		"4,213 up  13 degraded  0 parked  direct excluded",
		"IPv6 decided",
		"132 / 4,226  3.12%",
		"103 yes  29 no  4,083 unknown  11 not probed",
		"UDP decided",
		"4,195 / 4,226  99.27%",
		"3,637 ok  558 no UDP  30 unknown  1 unchecked",
		"UDP over IPv6 decided",
		"1 / 103  <1%",
		"1 ok  0 failed  101 unknown  1 not probed among 103 IPv6 yes",
		"unknown = probed, no answer; not probed = never tried",
		"view: probe coverage · m menu changes view",
		"map: health",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("140x40 probe coverage render missing %q", want)
		}
	}
}

func TestProbeCoverageGolden80x24(t *testing.T) {
	m := probeCoverageOwnerFixture(t, tui.DefaultTheme())
	got, _ := showOnSim(t, m, 80, 24)
	assertGolden(t, "top_proxy_probe_coverage_80x24", got)
	for i, line := range strings.Split(strings.TrimRight(got, "\n"), "\n") {
		if w := tui.StringWidth(line); w > 80 {
			t.Fatalf("row %d is %d cells in an 80 wide screen", i, w)
		}
	}
	for _, want := range []string{
		"Proxies [Probe coverage]",
		"4,449 proxies  4,226 online  212 dead  11 conn",
		"IPv6 decided",
		"132 / 4,226  3.12%",
		"103 yes  29 no  4,083 unknown  11 not probed",
		"UDP decided",
		"4,195 / 4,226  99.27%",
		"3,637 ok  558 no UDP  30 unknown  1 unchecked",
		"UDP over IPv6 decided",
		"1 / 103  <1%",
		"1 ok  0 failed  101 unknown  1 not probed",
		"unknown = probed, no answer",
		"not probed = never tried · m menu: view",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("80x24 probe coverage render missing %q", want)
		}
	}
	if strings.Contains(got, "map:") {
		t.Errorf("80x24 probe coverage should fall back to bars only, found a map caption:\n%s", got)
	}
}

func TestFormatProbePctEdgeCases(t *testing.T) {
	cases := []struct {
		num, den int
		want     string
	}{
		{0, 100, "0%"},
		{0, 0, "n/a"},
		{0, -1, "n/a"},
		{-5, 10, "0%"},
		{1, 1000, "<1%"}, // tiny fraction never prints 0%
		{1, 101, "<1%"},
		{1, 103, "<1%"},
		{1, 100, "1%"},
		{1, 3, "33.33%"},
		{2, 3, "66.67%"},
		{1, 1, "100%"},
		{5, 5, "100%"},
		{100, 3, "100%"}, // inconsistent snapshot counts clamp at 100%
		{132, 4226, "3.12%"},
		{4195, 4226, "99.27%"},
		{9999, 10000, "99.99%"},
	}
	for _, tc := range cases {
		if got := formatProbePct(tc.num, tc.den); got != tc.want {
			t.Errorf("formatProbePct(%d, %d) = %q, want %q", tc.num, tc.den, got, tc.want)
		}
	}
}

func TestFormatCountGroupsThousands(t *testing.T) {
	cases := map[int]string{
		0: "0", 7: "7", 999: "999", 1000: "1,000", 4226: "4,226",
		4449: "4,449", 4084: "4,084", 1234567: "1,234,567", -100: "-100",
	}
	for n, want := range cases {
		if got := formatCount(n); got != want {
			t.Errorf("formatCount(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestAllocateCoverageCellsEdgeCases(t *testing.T) {
	sum := func(v []int) int {
		total := 0
		for _, c := range v {
			total += c
		}
		return total
	}
	// All zero or no width draws nothing.
	for _, width := range []int{0, -3, 10} {
		got := allocateCoverageCells([]int{0, 0, 0, 0}, width)
		if sum(got) != 0 {
			t.Errorf("zero counts at width %d = %v, want all zero", width, got)
		}
	}
	// A single non-zero count takes the whole bar.
	if got := allocateCoverageCells([]int{0, 1, 0, 0}, 10); got[1] != 10 || sum(got) != 10 {
		t.Errorf("single count = %v, want [0 10 0 0]", got)
	}
	// Width smaller than the number of non-zero categories gives each one cell.
	if got := allocateCoverageCells([]int{1, 1, 1, 1}, 3); sum(got) != 3 || got[0] != 1 || got[1] != 1 || got[2] != 1 {
		t.Errorf("width below category count = %v, want [1 1 1 0]", got)
	}
	// A tiny category keeps its one-cell minimum next to a dominant one.
	got := allocateCoverageCells([]int{1, 0, 0, 0}, 10)
	if got[0] < 1 || sum(got) != 10 {
		t.Errorf("tiny category = %v, want non-zero sum 10", got)
	}
	got = allocateCoverageCells([]int{103, 29, 4084, 11}, 48)
	if sum(got) != 48 {
		t.Fatalf("owner IPv6 split at 48 = %v, sum %d, want 48", got, sum(got))
	}
	for i, c := range got {
		if c < 1 {
			t.Errorf("owner IPv6 split at 48 = %v, category %d has no cells", got, i)
		}
	}
	got = allocateCoverageCells([]int{1, 0, 101, 1}, 64)
	if sum(got) != 64 || got[0] < 1 || got[2] < 1 || got[3] < 1 {
		t.Errorf("owner UDP6 split at 64 = %v, want every non-zero category visible and sum 64", got)
	}
}

// The view itself must print "<1%", "0%" and "100%" where the shares land on
// those edges, and must never show a non-zero share as 0%.
func TestProbeCoverageRendersPercentageEdges(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	m.colorDepth = tui.DepthTrue
	snap := topFlowing(t)
	snap.Proxies = SnapshotProxies{
		Up: 1001, // 1000 proxies plus direct, which the snapshot counts in Up
		UDP: &SnapshotProxyUDP{
			OK: 0, Unknown: 1000,
		},
		IPv6: &SnapshotProxyIPv6{
			Yes: 1, Unknown: 999, UDPYes: 1,
		},
	}
	m.apply(0, snap, nil)
	m.setHeatmapView(heatmapViewProbeCoverage)
	b := tui.New(60, 13)
	m.drawProbeCoverage(b, false)
	out := b.String()
	for _, want := range []string{
		"1 / 1,000  <1%",
		"0 / 1,000  0%",
		"1 / 1  100%",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("edge render missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "1 / 1,000  0%") {
		t.Errorf("tiny non-zero share printed as 0%%:\n%s", out)
	}
}

func TestProbeCoverageMenuViewPersistenceRoundTrip(t *testing.T) {
	m, path := menuModel(t)
	if got := m.activeHeatmapView(); got != heatmapViewHealth {
		t.Fatalf("default view = %v, want health", got)
	}
	pressKey(m, 'm')
	m.menuSel = topMenuView
	wantSaved := []string{"ipv6", "linked_maps", "probe_coverage", "health"}
	for _, want := range wantSaved {
		m.menuCycle(1)
		if got := m.activeHeatmapView().setting(); got != want {
			t.Fatalf("menu cycle view = %q, want %q", got, want)
		}
		if got := loadTopSettings(path).ProxyHeatmapView.setting(); got != want {
			t.Fatalf("saved proxy.heatmap_view = %q, want %q", got, want)
		}
		switch want {
		case "ipv6":
			if !m.proxyHeatmapIPv6 || m.proxyHeatmapLinked || m.proxyHeatmapProbeCoverage {
				t.Fatalf("ipv6 view flags ipv6=%v linked=%v coverage=%v", m.proxyHeatmapIPv6, m.proxyHeatmapLinked, m.proxyHeatmapProbeCoverage)
			}
		case "linked_maps":
			if !m.proxyHeatmapLinked || m.proxyHeatmapIPv6 || m.proxyHeatmapProbeCoverage {
				t.Fatalf("linked view flags ipv6=%v linked=%v coverage=%v", m.proxyHeatmapIPv6, m.proxyHeatmapLinked, m.proxyHeatmapProbeCoverage)
			}
		case "probe_coverage":
			if !m.proxyHeatmapProbeCoverage || m.proxyHeatmapIPv6 || m.proxyHeatmapLinked {
				t.Fatalf("coverage view flags ipv6=%v linked=%v coverage=%v", m.proxyHeatmapIPv6, m.proxyHeatmapLinked, m.proxyHeatmapProbeCoverage)
			}
			if !m.proxyLayerFetch {
				t.Errorf("selecting probe coverage did not request a detail fetch")
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(raw), "proxy.heatmap_view = probe_coverage\n") {
				t.Errorf("top.conf missing probe_coverage line:\n%s", raw)
			}
		case "health":
			if m.proxyHeatmapIPv6 || m.proxyHeatmapLinked || m.proxyHeatmapProbeCoverage {
				t.Fatalf("health view flags ipv6=%v linked=%v coverage=%v", m.proxyHeatmapIPv6, m.proxyHeatmapLinked, m.proxyHeatmapProbeCoverage)
			}
		}
	}
	// Cycle backwards from health wraps to probe coverage.
	m.menuCycle(-1)
	if got := m.activeHeatmapView(); got != heatmapViewProbeCoverage {
		t.Fatalf("backward wrap view = %v, want probe coverage", got)
	}
	if got := loadTopSettings(path).ProxyHeatmapView; got != heatmapViewProbeCoverage {
		t.Fatalf("backward wrap saved = %v, want probe coverage", got)
	}
	// The menu row names the view and its hint explains the choices.
	menuBuf := tui.New(100, 30)
	m.render(menuBuf)
	menuOut := menuBuf.String()
	for _, want := range []string{"Heatmap view", "Probe coverage", "What the Proxies heatmap shows.", "Health, IPv6, linked maps, probe coverage."} {
		if !strings.Contains(menuOut, want) {
			t.Errorf("open menu missing %q", want)
		}
	}

	// Reload the saved file into a fresh model: the view comes back active.
	reloaded := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	reloaded.applySettings(loadTopSettings(path))
	if got := reloaded.activeHeatmapView(); got != heatmapViewProbeCoverage {
		t.Fatalf("reloaded view = %v, want probe coverage", got)
	}
	if !reloaded.proxyHeatmapProbeCoverage || reloaded.proxyHeatmapLinked || reloaded.proxyHeatmapIPv6 {
		t.Fatalf("reloaded flags ipv6=%v linked=%v coverage=%v", reloaded.proxyHeatmapIPv6, reloaded.proxyHeatmapLinked, reloaded.proxyHeatmapProbeCoverage)
	}

	// Garbage falls back to health; the menu display name is accepted too.
	if err := os.WriteFile(path, []byte("proxy.heatmap_view = bogus\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := loadTopSettings(path).ProxyHeatmapView; got != heatmapViewHealth {
		t.Fatalf("unknown view = %v, want health", got)
	}
	if err := os.WriteFile(path, []byte("proxy.heatmap_view = Probe coverage\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := loadTopSettings(path).ProxyHeatmapView; got != heatmapViewProbeCoverage {
		t.Fatalf("display-name view = %v, want probe coverage", got)
	}
}

func TestProbeCoverageSessionKeysAndNotPersisted(t *testing.T) {
	m, path := menuModel(t)
	// h still toggles the IPv6 layer without saving a view, as before.
	pressRune(m, 'h')
	if !m.proxyHeatmapIPv6 {
		t.Fatal("h did not enable the IPv6 layer")
	}
	m.saveSettings()
	if got := loadTopSettings(path).ProxyHeatmapView; got != heatmapViewHealth {
		t.Fatalf("h persisted view %v, want health", got)
	}
	// x still toggles linked maps without saving a view.
	pressRune(m, 'x')
	if !m.proxyHeatmapLinked {
		t.Fatal("x did not enable linked maps")
	}
	pressRune(m, 'X')
	if m.proxyHeatmapLinked {
		t.Fatal("X did not disable linked maps")
	}
	pressRune(m, 'x')
	if !m.proxyHeatmapLinked {
		t.Fatal("second x did not re-enable linked maps")
	}
	m.saveSettings()
	if got := loadTopSettings(path).ProxyHeatmapView; got != heatmapViewHealth {
		t.Fatalf("x persisted view %v, want health", got)
	}
	// From probe coverage, h switches to the IPv6 layer and leaves coverage.
	m.proxyHeatmapLinked = false
	m.setHeatmapView(heatmapViewProbeCoverage)
	pressRune(m, 'h')
	if m.proxyHeatmapProbeCoverage || !m.proxyHeatmapIPv6 {
		t.Fatalf("h from coverage: coverage=%v ipv6=%v, want false/true", m.proxyHeatmapProbeCoverage, m.proxyHeatmapIPv6)
	}
}

func TestProbeCoverageOlderProviderShowsWhatExists(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	m.colorDepth = tui.DepthTrue
	snap := topFlowing(t)
	snap.Proxies = SnapshotProxies{Up: 90, Dead: 10} // no UDP or IPv6 blocks
	m.apply(0, snap, nil)
	cells := make([]proxyCell, 0, 100)
	detail := make(map[int]ProxyCellDetail, 100)
	for i := 1; i <= 100; i++ {
		st := uint8(connect.ProxyCellUp)
		if i <= 10 {
			st = connect.ProxyCellDead
		}
		cells = append(cells, proxyCell{index: i, state: st})
		detail[i] = ProxyCellDetail{Index: i, State: st} // empty UDP and IPv6
	}
	m.applyProxyCells(0, cells, nil)
	m.applyProxyCellDetail(0, detail, nil)
	m.setHeatmapView(heatmapViewProbeCoverage)

	for _, sz := range []struct{ w, h int }{{80, 24}, {140, 40}} {
		got, _ := showOnSim(t, m, sz.w, sz.h)
		for _, want := range []string{
			"Proxies [Probe coverage]",
			"100 proxies  90 online  10 dead  0 connecting",
			"Provider sends no IPv6 or UDP probe detail",
			"Only the proxy totals are shown.",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("%dx%d old-provider coverage missing %q:\n%s", sz.w, sz.h, want, got)
			}
		}
		for _, bar := range []string{"IPv6 decided", "UDP decided", "UDP over IPv6 decided"} {
			if strings.Contains(got, bar) {
				t.Errorf("%dx%d old-provider coverage should not draw the %q bar:\n%s", sz.w, sz.h, bar, got)
			}
		}
		if sz.w == 140 && !strings.Contains(got, "map: health") {
			t.Errorf("wide old-provider coverage should keep the map beside the message:\n%s", got)
		}
	}
}

func TestProbeCoveragePartialProviderDetail(t *testing.T) {
	makeModel := func(udp, ipv6 bool) *topModel {
		clock := &fakeClock{t: topBase}
		m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
		m.colorDepth = tui.DepthTrue
		snap := topFlowing(t)
		snap.Proxies = SnapshotProxies{Up: 90, Dead: 10}
		if udp {
			snap.Proxies.UDP = &SnapshotProxyUDP{OK: 80, NoRelay: 5, Unknown: 4, Unchecked: 1}
		}
		if ipv6 {
			snap.Proxies.IPv6 = &SnapshotProxyIPv6{Yes: 10, No: 70, Unknown: 8, NotProbed: 2, UDPYes: 3, UDPUnknown: 7}
		}
		m.apply(0, snap, nil)
		cells := make([]proxyCell, 0, 100)
		detail := make(map[int]ProxyCellDetail, 100)
		for i := 1; i <= 100; i++ {
			st := uint8(connect.ProxyCellUp)
			if i <= 10 {
				st = connect.ProxyCellDead
			}
			cells = append(cells, proxyCell{index: i, state: st})
			d := ProxyCellDetail{Index: i, State: st}
			if udp {
				d.UDP = "ok"
			}
			if ipv6 {
				d.IPv6 = "unknown"
			}
			detail[i] = d
		}
		m.applyProxyCells(0, cells, nil)
		m.applyProxyCellDetail(0, detail, nil)
		m.setHeatmapView(heatmapViewProbeCoverage)
		return m
	}

	// IPv6 detail present, general UDP missing.
	m := makeModel(false, true)
	got, _ := showOnSim(t, m, 140, 40)
	for _, want := range []string{
		"IPv6 decided",
		"UDP over IPv6 decided",
		"80 / 90  88.89%",
		"UDP decided: provider sends no UDP detail",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("IPv6-only coverage missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "3,637") || strings.Contains(got, "UDP decided ") {
		t.Errorf("IPv6-only coverage drew a UDP bar it cannot fill:\n%s", got)
	}

	// General UDP detail present, IPv6 missing.
	m = makeModel(true, false)
	got, _ = showOnSim(t, m, 140, 40)
	for _, want := range []string{
		"UDP decided",
		"85 / 90  94.44%",
		"IPv6 decided: provider sends no IPv6 detail",
		"UDP over IPv6: needs IPv6 detail",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("UDP-only coverage missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "IPv6 decided ") {
		t.Errorf("UDP-only coverage drew an IPv6 bar it cannot fill:\n%s", got)
	}
}

func TestProbeCoverageColorsAndSegments(t *testing.T) {
	m := probeCoverageOwnerFixture(t, tui.DefaultTheme())
	pal := tui.HeatmapPaletteDepth(tui.DepthTrue)
	cov := m.coveragePalette()
	if cov.ipv6Yes.FG != pal.IPv6YesUDPOK || cov.ipv6Yes.FG.Value != 0xC1F28C {
		t.Errorf("IPv6 yes color = %+v, want leaf green #C1F28C", cov.ipv6Yes.FG)
	}
	if cov.ipv4Yes.FG != pal.IPv6No || cov.ipv4Yes.FG.Value != 0x508CEE {
		t.Errorf("IPv4/UDP yes color = %+v, want IPv4 blue #508CEE", cov.ipv4Yes.FG)
	}
	seen := map[tui.Color]string{}
	for name, st := range map[string]tui.Style{
		"no": cov.no, "unknown": cov.unknown, "notProbed": cov.notProbed,
	} {
		if st.FG == cov.ipv6Yes.FG || st.FG == cov.ipv4Yes.FG {
			t.Errorf("%s color matches a yes color: %+v", name, st.FG)
		}
		if prev, ok := seen[st.FG]; ok {
			t.Errorf("%s color matches %s: %+v", name, prev, st.FG)
		}
		seen[st.FG] = name
	}

	// Draw the bars on a wide buffer and check each segment color appears on
	// its row with its own glyph.
	b := tui.New(64, 13)
	m.drawProbeCoverage(b, false)
	rows := strings.Split(b.String(), "\n")
	rowHas := func(y int, fg tui.Color, glyph rune) bool {
		for x := 0; x < b.Width(); x++ {
			c := b.Cell(x, y)
			if c.Style.FG == fg && c.Rune == glyph {
				return true
			}
		}
		return false
	}
	if !rowHas(3, pal.IPv6YesUDPOK, '█') || !rowHas(3, pal.IPv6YesNoUDP, '▓') ||
		!rowHas(3, pal.IPv6Unknown, '▒') || !rowHas(3, pal.Parked, '░') {
		t.Errorf("IPv6 bar row missing a segment color or glyph:\n%s", rows[3])
	}
	if !rowHas(6, pal.IPv6No, '█') || !rowHas(6, pal.IPv6YesNoUDP, '▓') ||
		!rowHas(6, pal.IPv6Unknown, '▒') || !rowHas(6, pal.Parked, '░') {
		t.Errorf("UDP bar row missing a segment color or glyph:\n%s", rows[6])
	}
	if !rowHas(9, pal.IPv6YesUDPOK, '█') || !rowHas(9, pal.IPv6Unknown, '▒') || !rowHas(9, pal.Parked, '░') {
		t.Errorf("UDP over IPv6 bar row missing a segment color or glyph:\n%s", rows[9])
	}

	// The colorblind theme uses its own distinct roles and still renders.
	cb := probeCoverageOwnerFixture(t, mustTheme(t, "colorblind"))
	cbPal := cb.coveragePalette()
	if cbPal.ipv6Yes.FG == cbPal.no.FG || cbPal.no.FG == cbPal.unknown.FG || cbPal.unknown.FG == cbPal.notProbed.FG {
		t.Errorf("colorblind palette roles are not distinct: %+v", cbPal)
	}
	got, _ := showOnSim(t, cb, 140, 40)
	if !strings.Contains(got, "Proxies [Probe coverage]") || !strings.Contains(got, "1 / 103  <1%") {
		t.Errorf("colorblind coverage render missing content:\n%s", got)
	}

	// Mono and ASCII draw the glyph ramp without color or overflow.
	for _, th := range []tui.Theme{tui.MonoTheme(), func() tui.Theme { t := tui.DefaultTheme(); t.ASCII = true; return t }()} {
		mm := probeCoverageOwnerFixture(t, th)
		mb := tui.New(64, 13)
		mm.drawProbeCoverage(mb, false)
		asciiText := mb.String()
		for _, glyph := range []rune{'#', '+', ':', '.'} {
			if !strings.ContainsRune(asciiText, glyph) {
				t.Errorf("ASCII coverage bar missing glyph %q:\n%s", glyph, asciiText)
			}
		}
	}
}

// A parked cell derived from the grid must not make a zeroed snapshot look
// populated: the fallback counts every non-direct cell once.
func TestProbeCoverageTotalsFallbackWithParkedCells(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	snap := topFlowing(t)
	snap.Proxies = SnapshotProxies{} // zeroed snapshot, nil Parked pointer
	m.apply(0, snap, nil)
	m.applyProxyCells(0, []proxyCell{
		{index: 0, state: connect.ProxyCellUp},
		{index: 1, state: connect.ProxyCellUp},
		{index: 2, state: connect.ProxyCellParked},
	}, nil)
	got := m.probeCoverageTotals()
	if got.total != 2 || got.online != 1 || got.up != 1 || got.parked != 1 || got.dead != 0 {
		t.Fatalf("fallback totals = %+v, want total=2 online=1 up=1 parked=1 dead=0", got)
	}

	// Populated snapshot counters stay authoritative, drop the direct entry,
	// and still add parked cells when the provider omits the parked count.
	snap.Proxies = SnapshotProxies{Up: 6} // 5 up proxies plus direct
	m.apply(0, snap, nil)
	got = m.probeCoverageTotals()
	if got.total != 6 || got.online != 5 || got.up != 5 || got.parked != 1 {
		t.Fatalf("snapshot totals = %+v, want total=6 online=5 up=5 parked=1", got)
	}
}

// The provider snapshot counts include the direct connection, so the coverage
// totals must exclude it just as the cell fallback does.
func TestProbeCoverageTotalsExcludeDirectFromSnapshot(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	snap := topFlowing(t)
	snap.Proxies = SnapshotProxies{
		Up:   2, // direct plus one up proxy
		UDP:  &SnapshotProxyUDP{OK: 1},
		IPv6: &SnapshotProxyIPv6{Yes: 1, UDPYes: 1},
	}
	m.apply(0, snap, nil)
	m.applyProxyCells(0, []proxyCell{
		{index: 0, state: connect.ProxyCellUp},
		{index: 1, state: connect.ProxyCellUp},
	}, nil)
	got := m.probeCoverageTotals()
	if got.total != 1 || got.online != 1 || got.up != 1 {
		t.Fatalf("totals = %+v, want total=1 online=1 up=1", got)
	}
}

// Without a snapshot IPv6 block the detail fallback used to count an empty
// IPv6UDP as "unknown"; it is never tried and belongs in not probed.
func TestProbeCoverageIPv6UDPEmptyIsNotProbed(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	m.colorDepth = tui.DepthTrue
	snap := topFlowing(t)
	// The provider snapshot counters include the direct entry at index 0.
	snap.Proxies = SnapshotProxies{Up: 11}
	m.apply(0, snap, nil)
	cells := make([]proxyCell, 0, 11)
	cells = append(cells, proxyCell{index: 0, state: connect.ProxyCellUp})
	detail := map[int]ProxyCellDetail{0: {Index: 0, State: connect.ProxyCellUp, UDP: "direct"}}
	for i := 1; i <= 10; i++ {
		cells = append(cells, proxyCell{index: i, state: connect.ProxyCellUp, bucket: 1})
		d := ProxyCellDetail{Index: i, State: connect.ProxyCellUp, IPv6: "unknown"}
		switch i {
		case 1:
			d.IPv6, d.IPv6UDP = "yes", ""
		case 2:
			d.IPv6, d.IPv6UDP = "yes", "unknown"
		case 3:
			d.IPv6 = "no"
		}
		detail[i] = d
	}
	m.applyProxyCells(0, cells, nil)
	m.applyProxyCellDetail(0, detail, nil)
	m.setHeatmapView(heatmapViewProbeCoverage)

	v6 := m.proxyIPv6Counts()
	if v6.Yes != 2 || v6.No != 1 || v6.UDPYes != 0 || v6.UDPUnknown != 1 {
		t.Fatalf("tallied IPv6 = %+v, want yes=2 no=1 udpYes=0 udpUnknown=1", v6)
	}
	got, _ := showOnSim(t, m, 80, 24)
	for _, want := range []string{
		"3 / 10  30%",
		"2 yes  1 no  7 unknown  0 not probed",
		"UDP decided: provider sends no UDP detail",
		"UDP over IPv6 decided",
		"0 ok  0 failed  1 unknown  1 not probed",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("detail-fallback coverage missing %q:\n%s", want, got)
		}
	}
}

// A short pane keeps all three bars with their titles and bar rows, dropping
// the breakdown lines only when the expanded layout cannot fit.
func TestProbeCoverageCompactBarsFitShortPane(t *testing.T) {
	m := probeCoverageOwnerFixture(t, tui.DefaultTheme())
	short := tui.New(48, 7)
	m.drawProbeCoverage(short, false)
	out := short.String()
	for _, want := range []string{"IPv6 decided", "UDP decided", "UDP over IPv6 decided", "4,449 proxies"} {
		if !strings.Contains(out, want) {
			t.Errorf("7-row compact coverage missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "103 yes") {
		t.Errorf("7-row compact coverage should drop breakdown rows first:\n%s", out)
	}
	for i, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if w := tui.StringWidth(line); w > 48 {
			t.Errorf("7-row compact row %d is %d wide:\n%s", i, w, out)
		}
	}

	// Eleven rows keep the breakdowns by compacting the note to one line.
	eleven := tui.New(48, 11)
	m.drawProbeCoverage(eleven, false)
	got := eleven.String()
	for _, want := range []string{
		"IPv6 decided", "UDP decided", "UDP over IPv6 decided",
		"103 yes", "3,637 ok", "101 unknown",
		"unknown=probed,no answer; notprobed=never tried",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("11-row coverage missing %q:\n%s", want, got)
		}
	}
}

// At a 60x6 Proxies panel the three capability bars need every row, so the
// totals line gives way instead of dropping the UDP over IPv6 result.
func TestProbeCoverageKeepsAllBarsAt60x6(t *testing.T) {
	m := probeCoverageOwnerFixture(t, tui.DefaultTheme())
	buf := tui.New(60, 6)
	m.drawProxies(buf)
	out := buf.String()
	for _, want := range []string{"IPv6 decided", "UDP decided", "UDP over IPv6 decided"} {
		if !strings.Contains(out, want) {
			t.Errorf("60x6 coverage missing %q:\n%s", want, out)
		}
	}
	barRows := 0
	for i, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if strings.ContainsAny(line, "█▓▒░") {
			barRows++
		}
		if w := tui.StringWidth(line); w > 60 {
			t.Errorf("60x6 row %d is %d wide:\n%s", i, w, out)
		}
	}
	if barRows != 3 {
		t.Errorf("60x6 coverage drew %d bar rows, want 3:\n%s", barRows, out)
	}
}

func TestProbeCoverageHintAndHelpMentionViewAndKey(t *testing.T) {
	joined := strings.Join(helpLines, "\n")
	for _, want := range []string{
		"m                menu: theme, graph style, heatmap style, view (health/IPv6/linked/coverage)",
		"view (health/IPv6/linked/coverage)",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("helpLines missing %q", want)
		}
	}
	m := probeCoverageOwnerFixture(t, tui.DefaultTheme())
	got, _ := showOnSim(t, m, 140, 40)
	for _, want := range []string{"view: probe coverage · m menu changes view", "m menu"} {
		if !strings.Contains(got, want) {
			t.Errorf("coverage render missing view/key hint %q:\n%s", want, got)
		}
	}
}

func TestDemoModeSupportsProbeCoverage(t *testing.T) {
	src := newDemoTopSource(func() time.Time { return topBase })
	gridSrc, ok := src.(topProxyGridSource)
	if !ok {
		t.Fatalf("demoTopSource must implement topProxyGridSource")
	}
	snap, err := src.Fetch(demoProvider())
	if err != nil {
		t.Fatalf("demo Fetch: %v", err)
	}
	cells, err := gridSrc.FetchProxyCells(demoProvider())
	if err != nil || len(cells) == 0 {
		t.Fatalf("demo FetchProxyCells: len=%d err=%v", len(cells), err)
	}
	detail, err := gridSrc.FetchProxyCellDetail(demoProvider())
	if err != nil || len(detail) == 0 {
		t.Fatalf("demo FetchProxyCellDetail: len=%d err=%v", len(detail), err)
	}
	m := linkedDemoModel(snap, cells, detail)
	// Pick the view through the m menu, the way an operator does.
	m.handle(runeKey('m'))
	m.menuSel = topMenuView
	m.menuCycle(1)
	m.menuCycle(1)
	m.menuCycle(1)
	if got := m.activeHeatmapView(); got != heatmapViewProbeCoverage {
		t.Fatalf("menu selection = %v, want probe coverage", got)
	}
	m.menu = false
	got, _ := showOnSim(t, m, 140, 40)
	if len(cells) <= 4000 || len(cells) != len(detail) {
		t.Fatalf("demo proxy pool = %d cells and %d details, want a large matching pool", len(cells), len(detail))
	}
	for _, want := range []string{
		"Proxies [Probe coverage]",
		"IPv6 decided",
		"1,380 / 4,128  33.43%",
		"UDP decided",
		"3,856 / 4,128  93.41%",
		"UDP over IPv6 decided",
		"276 / 828  33.33%",
		"map: health",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("demo probe coverage render missing %q:\n%s", want, got)
		}
	}
	narrow, _ := showOnSim(t, m, 80, 24)
	for _, want := range []string{"Proxies [Probe coverage]", "IPv6 decided", "UDP decided", "UDP over IPv6 decided"} {
		if !strings.Contains(narrow, want) {
			t.Errorf("demo 80x24 probe coverage missing %q:\n%s", want, narrow)
		}
	}
	if strings.Contains(narrow, "map:") {
		t.Errorf("demo 80x24 probe coverage should be bars only:\n%s", narrow)
	}
}

// Switching from a health grid that populated hit targets to bars-only probe
// coverage must not leave the old grid's popup targets active.
func TestProbeCoverageBarsOnlyClearsStaleGridHits(t *testing.T) {
	m := probeCoverageOwnerFixture(t, tui.DefaultTheme())
	m.setHeatmapView(heatmapViewHealth)
	m.proxyHeatmapStyle = heatmapBlocks
	wide, _ := showOnSim(t, m, 140, 40)
	if len(m.proxyHeatmapHits) == 0 {
		t.Fatalf("health grid render at 140x40 did not populate hit targets:\n%s", wide)
	}
	var stale proxyHeatmapPoint
	for p := range m.proxyHeatmapHits {
		stale = p
		break
	}
	m.setHeatmapView(heatmapViewProbeCoverage)
	narrow, _ := showOnSim(t, m, 80, 24)
	if !strings.Contains(narrow, "Probe coverage") || !strings.Contains(narrow, "IPv6 decided") {
		t.Fatalf("narrow frame did not draw probe coverage bars:\n%s", narrow)
	}
	if strings.Contains(narrow, "map:") {
		t.Fatalf("narrow probe coverage should be bars only:\n%s", narrow)
	}
	if m.proxyHeatmapHits != nil {
		t.Fatalf("health grid hit map survived a bars-only coverage render: %d stale cells", len(m.proxyHeatmapHits))
	}
	if got := m.proxyCellAt(stale.x, stale.y); len(got) != 0 {
		t.Fatalf("stale hit at (%d,%d) still resolves %d proxies after bars-only coverage render", stale.x, stale.y, len(got))
	}
}

func TestDemoDetailClientCountsMatchGrid(t *testing.T) {
	src := newDemoTopSource(func() time.Time { return topBase })
	gridSrc, ok := src.(topProxyGridSource)
	if !ok {
		t.Fatalf("demoTopSource must implement topProxyGridSource")
	}
	cells, err := gridSrc.FetchProxyCells(demoProvider())
	if err != nil {
		t.Fatalf("demo FetchProxyCells: %v", err)
	}
	detail, err := gridSrc.FetchProxyCellDetail(demoProvider())
	if err != nil {
		t.Fatalf("demo FetchProxyCellDetail: %v", err)
	}
	if len(cells) != len(detail) {
		t.Fatalf("demo cells len=%d detail len=%d", len(cells), len(detail))
	}
	for _, c := range cells {
		d, ok := detail[c.index]
		if !ok {
			t.Errorf("demo detail missing proxy index %d", c.index)
			continue
		}
		if int64(c.clients) != d.Clients {
			t.Errorf("demo index %d clients: grid=%d detail=%d, want equal", c.index, c.clients, d.Clients)
		}
	}
	for _, i := range []int{61, 62, 63, 64} {
		if detail[i].Clients != 0 {
			t.Errorf("demo connecting/dead index %d detail clients = %d, want 0", i, detail[i].Clients)
		}
	}
}

func linkedDemoModel(snap *NodeSnapshot, cells []proxyCell, detail map[int]ProxyCellDetail) *topModel {
	m := newTestModel(tui.DefaultTheme(), []Provider{demoProvider()}, &fakeClock{t: topBase})
	m.apply(0, snap, nil)
	m.applyProxyCells(0, cells, nil)
	m.applyProxyCellDetail(0, detail, nil)
	return m
}

// TestDumpProbeCoverageANSI writes truecolor ANSI snapshots at 80 and 140
// columns when URTOP_DUMP_PROBE_COVERAGE_DIR is set, for review reports.
func TestDumpProbeCoverageANSI(t *testing.T) {
	dir := os.Getenv("URTOP_DUMP_PROBE_COVERAGE_DIR")
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	for _, tc := range []struct {
		name string
		w, h int
	}{
		{"2026-12-21-urtop-heatmap-probe-coverage-140-cols.ansi", 140, 40},
		{"2026-12-21-urtop-heatmap-probe-coverage-80-cols.ansi", 80, 24},
	} {
		m := probeCoverageOwnerFixture(t, tui.DefaultTheme())
		buf := tui.New(tc.w, tc.h)
		m.render(buf)
		ansi := renderBufferTruecolorANSI(buf)
		if err := os.WriteFile(filepath.Join(dir, tc.name), []byte(ansi), 0o644); err != nil {
			t.Fatalf("write %s: %v", tc.name, err)
		}
	}
}

func TestProbeCoverageOwnerFixtureBucketsMatchOnline(t *testing.T) {
	m := probeCoverageOwnerFixture(t, tui.DefaultTheme())
	totals := m.probeCoverageTotals()
	v6 := m.proxyIPv6Counts()
	v6Sum := v6.Yes + v6.No + v6.Unknown + v6.NotProbed
	udp := m.linkedUDPCounts(linkedPool(m.proxyCells))
	udpSum := udp.OK + udp.NoRelay + udp.Mismatch + udp.Unknown + udp.Unchecked
	if v6Sum != totals.online || udpSum != totals.online {
		t.Fatalf("coverage buckets v6=%d udp=%d, want online=%d", v6Sum, udpSum, totals.online)
	}
}

// With a populated snapshot but no proxy cells yet, the direct slot's state
// cannot be read. The provider enables and brings up direct by default, so
// the view assumes it is up and removes one from Up, Online and Total. Once
// cells arrive without an index 0 entry, direct is disabled and the snapshot
// counts stay unchanged.
func TestProbeCoverageTotalsExcludesDirectWithoutCells(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	snap := topFlowing(t)
	snap.Proxies = SnapshotProxies{Up: 2, Degraded: 1, Connecting: 1, Dead: 1}
	m.apply(0, snap, nil)
	got := m.probeCoverageTotals()
	if got.total != 4 || got.online != 2 || got.up != 1 || got.degraded != 1 || got.connecting != 1 || got.dead != 1 {
		t.Fatalf("no-cell totals = %+v, want total=4 online=2 up=1 degraded=1 connecting=1 dead=1", got)
	}

	m.applyProxyCells(0, []proxyCell{
		{index: 1, state: connect.ProxyCellUp},
		{index: 2, state: connect.ProxyCellUp},
		{index: 3, state: connect.ProxyCellDegraded},
		{index: 4, state: connect.ProxyCellConnecting},
		{index: 5, state: connect.ProxyCellDead},
	}, nil)
	got = m.probeCoverageTotals()
	if got.total != 5 || got.online != 3 || got.up != 2 || got.degraded != 1 || got.connecting != 1 || got.dead != 1 {
		t.Fatalf("direct-disabled totals = %+v, want total=5 online=3 up=2 degraded=1 connecting=1 dead=1", got)
	}
}
