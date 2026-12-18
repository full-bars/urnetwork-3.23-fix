package urnettools

import (
	"strings"
	"testing"

	"github.com/urnetwork/connect/internal/tui"
	"github.com/urnetwork/connect/internal/tui/tcellui"
)

// Every switching key works, wraps at both ends, and the digits jump straight
// to a page. At 80x24 the fixture offers Overview, Flow, Panel, Remote, Bytes and System.
func TestTopPageKeys(t *testing.T) {
	cases := []struct {
		name  string
		event tcellui.Event
		from  int
		want  int
	}{
		{"] next", tcellui.Event{Kind: tcellui.EventRune, Rune: ']'}, 0, 1},
		{"[ back", tcellui.Event{Kind: tcellui.EventRune, Rune: '['}, 1, 0},
		{"] wraps", tcellui.Event{Kind: tcellui.EventRune, Rune: ']'}, 1, 2},
		{"[ wraps", tcellui.Event{Kind: tcellui.EventRune, Rune: '['}, 0, 9},
		{"2 jumps", tcellui.Event{Kind: tcellui.EventRune, Rune: '2'}, 0, 1},
		{"1 jumps", tcellui.Event{Kind: tcellui.EventRune, Rune: '1'}, 1, 0},
		{"pgdn", tcellui.Event{Kind: tcellui.EventKey, Key: tcellui.KeyPageDown}, 0, 1},
		{"pgup", tcellui.Event{Kind: tcellui.EventKey, Key: tcellui.KeyPageUp}, 1, 0},
	}
	for _, c := range cases {
		clock := &fakeClock{t: topBase}
		m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
		m.apply(0, topFlowing(t), nil)
		m.page = c.from
		m.handle(c.event)
		if m.page != c.want {
			t.Errorf("%s: page %d, want %d", c.name, m.page, c.want)
		}
	}
}

// Digits select the same available pages that the strip labels.
func TestTopPageKeyRefusesAnUnavailablePage(t *testing.T) {
	m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	pages, _ := m.pageStrip(m.pageArea())
	for position, page := range pages {
		m.page = 0
		pressRune(m, topPageKey(position))
		if m.page != page {
			t.Fatalf("key %c selected %d, want %d", topPageKey(position), m.page, page)
		}
	}
	// A digit with no page leaves the selection where it was.
	if len(pages) >= 10 {
		t.Fatal("every digit is assigned, so there is no unassigned digit to press")
	}
	for position := len(pages); position < 10; position++ {
		for _, from := range []int{0, pages[len(pages)-1]} {
			m.page = from
			pressRune(m, topPageKey(position))
			if m.page != from {
				t.Fatalf("unassigned key %c moved the page from %d to %d", topPageKey(position), from, m.page)
			}
		}
	}
}

// A digit selects the page whose label was painted, even when a result changed
// which pages are offered before the next paint.
func TestTopPageKeyUsesThePaintedStrip(t *testing.T) {
	m, b, _ := pageModel(t, 120, 40)
	flowSetRates(m, 1<<20, 1<<20)
	renderFresh(m, b)
	billable := pageByID("billable")
	position := -1
	for k, i := range m.paintedPages {
		if i == billable {
			position = k
		}
	}
	if position < 0 {
		t.Fatal("the painted strip has no Billable page")
	}
	// The result that arrives before the next paint takes the page away and
	// shifts the labels after it.
	m.snap.Traffic.Directions = nil
	if live, _ := m.pageStrip(m.pageArea()); len(live) >= len(m.paintedPages) {
		t.Fatal("the fixture did not change the offered pages")
	}
	m.page = 0
	pressRune(m, topPageKey(position))
	if m.page != billable {
		t.Fatalf("key %c selected page %d, want the painted page %d", topPageKey(position), m.page, billable)
	}
}

// While an overlay owns the screen the page keys belong to it.
func TestTopPageKeysIgnoredWhileAnOverlayIsOpen(t *testing.T) {
	for name, open := range map[string]func(*topModel){
		"help":     func(m *topModel) { m.help = true },
		"menu":     func(m *topModel) { m.menu = true },
		"panel":    func(m *topModel) { m.panel = "alerts" },
		"overview": func(m *topModel) { m.overview = true },
		"popup":    func(m *topModel) { m.proxyPopup = true },
		"compact":  func(m *topModel) { m.compact = true },
	} {
		for _, ev := range []func(*topModel){
			func(m *topModel) { pressRune(m, ']') },
			func(m *topModel) { pressSpecial(m, tcellui.KeyPageDown) },
			func(m *topModel) { pressRune(m, '2') },
		} {
			// A fresh model per event: the press that closes a popup is
			// swallowed, and the next press is a different decision.
			clock := &fakeClock{t: topBase}
			m := newTestModel(tui.DefaultTheme(), topProviders(2), clock)
			m.apply(0, topFlowing(t), nil)
			open(m)
			ev(m)
			if m.page != 0 {
				t.Errorf("%s open: a page key switched to page %d", name, m.page)
			}
		}
	}
}

// The strip tabs are hit regions, and a click on one switches page.
func TestTopPageStripClickSwitches(t *testing.T) {
	m, b, _ := pageModel(t, 120, 40)
	m.page = 1
	renderFresh(m, b)
	overview := regionRect(t, m, "page:overview")
	m.handle(mouseEv(tcellui.MousePress, tcellui.MouseLeft, overview.X+2, overview.Y))
	m.handle(mouseEv(tcellui.MouseRelease, tcellui.MouseLeft, overview.X+2, overview.Y))
	if m.page != 0 {
		t.Fatalf("the click left page %d, want 0", m.page)
	}
	renderFresh(m, b)
	if m.contentRect.Y != 2 {
		t.Fatalf("back on the dashboard the content starts at y=%d, want 2", m.contentRect.Y)
	}
}

// The page belongs to the session: switching provider redraws it, it does not
// fall back to the dashboard.
func TestTopPageSurvivesProviderSwitch(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(2), clock)
	m.apply(0, topFlowing(t), nil)
	m.selectPageID("remote")
	if m.page != pageByID("remote") {
		t.Fatalf("page %d before the switch", m.page)
	}
	m.handle(tcellui.Event{Kind: tcellui.EventKey, Key: tcellui.KeyTab})
	if m.cur != 1 {
		t.Fatalf("Tab left the provider at %d", m.cur)
	}
	if m.page != pageByID("remote") {
		t.Fatalf("switching provider moved the page to %d", m.page)
	}
	// The new provider has not answered yet, so the Traffic page shows its own
	// empty state and keeps the strip, rather than silently returning home.
	b := tui.New(120, 40)
	renderFresh(m, b)
	if !strings.Contains(b.String(), "Traffic]") {
		t.Fatalf("the strip lost the selected page:\n%s", b.String())
	}
	if !strings.Contains(b.String(), "waiting for the provider") {
		t.Fatalf("the selected page did not draw its empty state:\n%s", b.String())
	}
}
