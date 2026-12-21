package urnettools

import (
	"strings"
	"testing"

	"github.com/urnetwork/connect/internal/tui"
)

// The dashboard draws the strip with a second page registered, and the page
// keys reach both pages from it. The Traffic page's own chart keeps its
// rectangle: hiding the strip only gives the row back to the content.
func TestTopDashboardFrameWithPagesRegistered(t *testing.T) {
	m, _, text := pageModel(t, 120, 40)
	if pages, _ := m.pageStrip(m.pageArea()); len(pages) < 2 {
		t.Fatalf("the fixture should offer both pages, got %v", pages)
	}
	if m.contentRect.Y != 2 || m.contentRect.H != 37 {
		t.Fatalf("content rect = %+v, want the band under the strip at y=2 h=37", m.contentRect)
	}
	for _, label := range []string{"[1 Overview]", "[4 Traffic]", "[/] page", "p tabs"} {
		if !strings.Contains(text, label) {
			t.Fatalf("the dashboard frame is missing %q:\n%s", label, text)
		}
	}
}

// The strip draws both tabs, in order, with the current page marked and the
// content starting below it.
func TestTopPageStripDrawsBothTabs(t *testing.T) {
	m, b, _ := pageModel(t, 120, 40)
	m.page = pageByID("remote")
	renderFresh(m, b)
	lines := strings.Split(b.String(), "\n")
	if len(lines) < 3 {
		t.Fatalf("frame too short: %d lines", len(lines))
	}
	strip := lines[1]
	if !strings.Contains(strip, "[1 Overview]") || !strings.Contains(strip, "[4 Traffic]") {
		t.Fatalf("strip line %q is missing a tab", strip)
	}
	if strings.Index(strip, "[1 Overview]") > strings.Index(strip, "[4 Traffic]") {
		t.Fatalf("tabs are out of order: %q", strip)
	}
	if m.contentRect.Y != 2 || m.contentRect.H != 37 {
		t.Fatalf("content rect = %+v, want y=2 h=37 under the strip", m.contentRect)
	}
	// The current tab is drawn in reverse video and the other one is not.
	remote := regionRect(t, m, "page:remote")
	if got := b.Cell(remote.X, remote.Y).Style.Attrs; got&tui.AttrReverse == 0 {
		t.Fatalf("current tab style attrs = %v, want reverse", got)
	}
	overview := regionRect(t, m, "page:overview")
	if got := b.Cell(overview.X, overview.Y).Style.Attrs; got&tui.AttrReverse != 0 {
		t.Fatalf("the other tab must not be reversed")
	}
}

// A theme with no color and no attributes marks the current tab with a star
// instead, and carries no attributes anywhere.
func TestTopPageStripMonoAndASCII(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.MonoTheme(), topProviders(1), clock)
	m.apply(0, topFlowing(t), nil)
	m.page = pageByID("remote")
	b := tui.New(100, 30)
	renderFresh(m, b)
	strip := strings.Split(b.String(), "\n")[1]
	if !strings.Contains(strip, "*[4 Traffic]") {
		t.Fatalf("mono strip %q must mark the current tab with a star", strip)
	}
	if !strings.Contains(strip, "[1 Overview]") {
		t.Fatalf("mono strip %q lost the other tab", strip)
	}
	for y := 0; y < b.Height(); y++ {
		for x := 0; x < b.Width(); x++ {
			if a := b.Cell(x, y).Style.Attrs; a != 0 {
				t.Fatalf("cell (%d,%d) carries attrs %v in the mono theme", x, y, a)
			}
		}
	}
}

// The Traffic page draws the transfer chart and none of the dashboard's other
// panels, and a provider with no history never offers the page.
func TestTopRemotePage(t *testing.T) {
	m, b, _ := pageModel(t, 120, 40)
	m.page = pageByID("remote")
	renderFresh(m, b)
	text := b.String()
	for _, want := range []string{"Traffic", "billable", "total"} {
		if !strings.Contains(text, want) {
			t.Fatalf("the Traffic page is missing %q:\n%s", want, text)
		}
	}
	for _, unwanted := range []string{"Proxies", "Events", "Resources"} {
		if strings.Contains(text, unwanted) {
			t.Fatalf("the Traffic page drew the dashboard's %s panel:\n%s", unwanted, text)
		}
	}
	if regionByName(m.regions, "box:remote") == nil {
		t.Fatalf("the Traffic page recorded no hit region")
	}

	// No snapshot: the page is not offered at all.
	clock := &fakeClock{t: topBase}
	empty := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	b2 := tui.New(120, 40)
	renderFresh(empty, b2)
	if pages, _ := empty.pageStrip(empty.pageArea()); len(pages) != 2 || pages[0] != pageByID("overview") || pages[1] != pageByID("flow") {
		t.Fatalf("a provider with no history offers %v, want Overview and Lanes", pages)
	}
}

// The blend style Traffic page keeps the same waiting and disconnected message
// as the non-blend page when the provider has no history.
func TestTopRemotePageBlendEmptyState(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	m.viewStyle = topStyleBlend
	m.page = pageByID("remote")

	b := tui.New(120, 40)
	m.render(b)
	if !strings.Contains(b.String(), "waiting for the provider") {
		t.Fatalf("blend Traffic page without data must show the waiting message:\n%s", b.String())
	}

	m.conn = topDisconnected
	m.lastErr = "socket closed"
	b = tui.New(120, 40)
	m.render(b)
	if !strings.Contains(b.String(), "no data: socket closed") {
		t.Fatalf("blend Traffic page while disconnected must show the error:\n%s", b.String())
	}
}

// The blend Traffic page draws from Traffic.Directions histories even when
// Rate.HistoryBps is empty, which the non-blend remote chart needs.
func TestTopRemotePageBlendDirectionsOnlySnapshot(t *testing.T) {
	m, _ := newBlendTestModel(t, true)
	m.snap.Rate.HistoryBps = nil
	m.snap.Rate.HistorySeq = 0
	m.page = pageByID("remote")
	if !m.remotePageAvailable(m.pageArea()) {
		t.Fatal("Directions-only snapshot must offer the blend Traffic page")
	}
	b := tui.New(120, 40)
	m.render(b)
	txt := b.String()
	if strings.Contains(txt, "waiting for the provider") || strings.Contains(txt, "no data") {
		t.Fatalf("blend Traffic page showed empty state for a Directions-only snapshot:\n%s", txt)
	}
	for _, want := range []string{"↑ TOTAL", "↓ TOTAL", "↑ BILLABLE", "↓ BILLABLE"} {
		if !strings.Contains(txt, want) {
			t.Fatalf("blend Traffic page missing %q:\n%s", want, txt)
		}
	}
}
