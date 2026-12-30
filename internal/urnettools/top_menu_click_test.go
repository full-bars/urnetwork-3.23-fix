package urnettools

import (
	"fmt"
	"testing"

	"github.com/urnetwork/connect/internal/tui"
	"github.com/urnetwork/connect/internal/tui/tcellui"
)

// menuClickModel opens the menu and draws it once, so the click targets exist.
func menuClickModel(t *testing.T) *topModel {
	t.Helper()
	m, _ := menuModel(t)
	pressKey(m, 'm')
	m.render(tui.New(100, 30))
	return m
}

func click(m *topModel, x, y int) topEffect {
	return m.handle(mouseEv(tcellui.MousePress, tcellui.MouseLeft, x, y))
}

func TestMenuClickCyclesARow(t *testing.T) {
	m := menuClickModel(t)
	y := m.menuRect.Y + 1 + topMenuMotion
	click(m, m.menuRect.X+3, y)
	if !m.menu || m.menuSel != topMenuMotion || m.motionMode() != "off" {
		t.Fatalf("forward: menu=%v sel=%d motion=%s", m.menu, m.menuSel, m.motionMode())
	}
	m.render(tui.New(100, 30))
	click(m, m.menuArrowX[topMenuMotion], y)
	if m.motionMode() != "pulse" {
		t.Fatalf("left arrow must cycle back, motion=%s", m.motionMode())
	}
}

func TestMenuArrowSitsUnderTheGlyph(t *testing.T) {
	m := menuClickModel(t)
	b := tui.New(100, 30)
	m.render(b)
	for i := range topMenuRows {
		if r := b.Cell(m.menuArrowX[i], m.menuRect.Y+1+i).Rune; r != '◂' {
			t.Fatalf("row %d: %q at the left arrow column", i, r)
		}
	}
}

func TestMenuClickScanAndReset(t *testing.T) {
	m := menuClickModel(t)
	click(m, m.menuRect.X+3, m.menuRect.Y+1+topMenuScan)
	if m.scanPending == nil || !m.menu {
		t.Fatal("a click on the scan row must start the scan")
	}
	click(m, m.menuRect.X+3, m.menuRect.Y+1+topMenuResetLifetime)
	if !m.resetLifetimeConfirm {
		t.Fatal("a click on a reset row must ask for confirmation")
	}
	click(m, m.menuRect.X+3, m.menuRect.Y+1+topMenuResetLifetime)
	if !m.resetLifetimeConfirm || m.resetPending != nil {
		t.Fatal("a second click must never confirm a reset")
	}
	click(m, m.menuRect.X+3, m.menuRect.Y+1+topMenuTheme)
	if m.resetLifetimeConfirm {
		t.Fatal("a click on another row must cancel the confirmation")
	}
}

func TestMenuClickInsideAndOutside(t *testing.T) {
	m := menuClickModel(t)
	r := m.menuRect
	before := m.settings()
	for _, p := range []struct{ x, y int }{{r.X, r.Y}, {r.X, r.Y + 1}, {r.X + r.W - 1, r.Y + 1}, {r.X + 3, r.Y + 1 + topMenuRows}, {r.X + 3, r.Y + r.H - 1}} {
		if click(m, p.x, p.y) != topNone || !m.menu || m.menuSel != 0 {
			t.Fatalf("click at %d,%d must do nothing", p.x, p.y)
		}
	}
	m.handle(mouseEv(tcellui.MousePress, tcellui.MouseRight, r.X+3, r.Y+1))
	if fmt.Sprint(m.settings()) != fmt.Sprint(before) || !m.menu {
		t.Fatal("only the left button drives the rows")
	}
	if click(m, r.X-1, r.Y) != topNone || m.menu || m.panel != "" {
		t.Fatalf("a click outside must only close the menu: menu=%v panel=%q", m.menu, m.panel)
	}
}
