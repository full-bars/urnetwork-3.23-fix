package urnettools

import (
	"strings"
	"testing"

	"github.com/urnetwork/connect/internal/tui"
	"github.com/urnetwork/connect/internal/tui/tcellui"
)

// The O key has to be visible. The footer names it on the Overview and shows
// the mode that is on, and a click on the hint steps the mode like the key.
func TestFooterNamesTheGraphModeKeyAndClickSteps(t *testing.T) {
	m := overlayModelWithRatio(t, 3, tui.DefaultTheme(), "")
	b := tui.New(140, 40)
	m.render(b)
	hint := regionRect(t, m, "footer:graphs")
	if got := m.currentGraphMode(); got != topGraphModeSplit {
		t.Fatalf("start mode = %q, want split", got)
	}
	var found bool
	for _, h := range m.footerHints() {
		if h.name == "footer:graphs" {
			found = true
			if !strings.Contains(h.label, "O graphs split") {
				t.Fatalf("hint text = %q", h.label)
			}
		}
	}
	if !found {
		t.Fatal("no graphs footer hint on the Overview")
	}
	m.handle(mouseEv(tcellui.MousePress, tcellui.MouseLeft, hint.X+2, hint.Y))
	if got := m.currentGraphMode(); got != topGraphModeOverlay {
		t.Fatalf("after a click the mode = %q, want overlay", got)
	}
	b = tui.New(140, 40)
	m.render(b)
	for _, h := range m.footerHints() {
		if h.name == "footer:graphs" && !strings.Contains(h.label, "O graphs overlay") {
			t.Fatalf("hint text after the click = %q", h.label)
		}
	}
}
