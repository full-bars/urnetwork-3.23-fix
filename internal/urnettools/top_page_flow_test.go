package urnettools

import (
	"strings"
	"testing"
)

func TestFlowPage(t *testing.T) {
	m, b, _ := pageModel(t, 120, 40)
	if i := pageByID("flow"); i != 8 || topPages[i].title != "Flow" {
		t.Fatalf("Flow page index = %d", i)
	}
	m.selectPageID("flow")
	renderFresh(m, b)
	text := b.String()
	for _, want := range []string{"[9 Flow]", "Tunnel side", "Provider", "Exit side", "Billable toward exit", "Billable toward tunnel", "Extender from clients", "Extender to clients", "RELAY CORE", "EXTENDER"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q:\n%s", want, text)
		}
	}
}
