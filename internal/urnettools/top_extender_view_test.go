package urnettools

import (
	"strings"
	"testing"

	"github.com/urnetwork/connect/internal/tui"
	"github.com/urnetwork/connect/internal/tui/tcellui"
)

func longExtenderReading() ExtenderReading {
	return ExtenderReading{
		Source: SourceControlSocket, Running: true, RoleState: "listed", LiveClients: 7,
		Ports: []ExtenderPort{{Name: "tcp 443", Up: true}},
		Families: []ExtenderFamily{{IpVersion: 4, State: "activated", Ip: "192.0.2.10",
			Ports: []ExtenderFamilyPort{{Name: "tcp 443", State: "bound, not checked since restart"}}}},
		CarrierBytes: []ExtenderCarrierBytes{{Carrier: "tcp-443", IngressBytes: 2048, EgressBytes: 4096}},
	}
}

func extenderTestModel(t *testing.T) *topModel {
	t.Helper()
	m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	m.extender = longExtenderReading()
	return m
}

// drawExtenderAt draws the box the way the dashboard does, into a w by h area
// at the right edge of a screen.
func drawExtenderAt(m *topModel, screen *tui.Buffer, r tui.Rect) {
	m.extRect, m.extCuts = r, nil
	m.drawExtender(screen.Sub(r))
}

func TestExtenderCutRowShowsWholeOnHover(t *testing.T) {
	m := extenderTestModel(t)
	screen := tui.New(80, 24)
	r := tui.Rect{X: 52, Y: 2, W: 28, H: 14}
	drawExtenderAt(m, screen, r)
	const whole = "tcp 443: bound, not checked since restart"
	if strings.Contains(screen.String(), whole) {
		t.Fatalf("the row fits, so this test shows nothing:\n%s", screen.String())
	}
	if len(m.extCuts) == 0 {
		t.Fatal("no cut row recorded")
	}
	cut := m.extCuts[0]
	for _, c := range m.extCuts {
		if strings.Contains(c.text, "not checked") {
			cut = c
		}
	}
	before := m.hoverSignature()
	m.mouseHandle(tcellui.Event{Action: tcellui.MouseMove, X: r.X + 2, Y: cut.y})
	if m.hoverSignature() == before {
		t.Fatal("moving over a cut row must ask for a redraw")
	}
	m.drawExtenderTip(screen)
	if !strings.Contains(screen.String(), whole) {
		t.Fatalf("hover did not show the whole row:\n%s", screen.String())
	}
	m.mouseHandle(tcellui.Event{Action: tcellui.MouseMove, X: 1, Y: cut.y})
	if m.extTipY != 0 {
		t.Fatal("the tip stays after the pointer leaves the box")
	}
}

func TestExtenderWheelScrollsRowsThatDoNotFit(t *testing.T) {
	m := extenderTestModel(t)
	screen := tui.New(80, 24)
	r := tui.Rect{X: 40, Y: 0, W: 40, H: 4}
	drawExtenderAt(m, screen, r)
	if strings.Contains(screen.String(), "served") {
		t.Fatalf("the last row is visible before scrolling:\n%s", screen.String())
	}
	m.regions = []topRegion{{Name: "box:extender", Rect: r}}
	for range 20 {
		m.mouseHandle(tcellui.Event{Action: tcellui.MouseWheel, Button: tcellui.MouseWheelDown, X: r.X + 1, Y: r.Y + 1})
	}
	screen = tui.New(80, 24)
	drawExtenderAt(m, screen, r)
	if !strings.Contains(screen.String(), "served") {
		t.Fatalf("the wheel did not reach the last row:\n%s", screen.String())
	}
	if m.extScroll != m.extScrollMax {
		t.Fatalf("scroll = %d, want to stop at %d", m.extScroll, m.extScrollMax)
	}
}

func TestExtenderPopupWrapsLongRows(t *testing.T) {
	m := extenderTestModel(t)
	b := tui.New(30, 40)
	m.drawExtenderPopup(b)
	text := strings.Join(strings.Fields(b.String()), " ")
	if !strings.Contains(text, "tcp 443: bound, not checked since restart") {
		t.Fatalf("pop-out cut the row:\n%s", b.String())
	}
}

func TestBytesPageListsExtenderStatus(t *testing.T) {
	m := extenderTestModel(t)
	b := tui.New(60, 30)
	m.drawBytesExtenderStatus(b, 0)
	text := b.String()
	for _, want := range []string{"Extender status", "listed", "tcp 443", "bound", "192.0.2.10", "not checked since", "7 open", "served"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q:\n%s", want, text)
		}
	}
	// the byte rows are drawn above as bars
	if strings.Contains(text, "tcp443 ") || strings.Contains(text, "2.0 KiB") {
		t.Fatalf("status rows repeat the byte rows:\n%s", text)
	}
}
