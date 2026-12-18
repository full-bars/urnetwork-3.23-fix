package urnettools

import (
	"strings"
	"testing"
)

func TestFlowPage(t *testing.T) {
	m, b, _ := pageModel(t, 120, 40)
	if i := pageByID("flow"); i != 1 || topPages[i].title != "Flow" {
		t.Fatalf("Flow page index = %d", i)
	}
	m.selectPageID("flow")
	renderFresh(m, b)
	text := b.String()
	for _, want := range []string{"[2 Flow]", "Reading guide:", "URNETWORK", "THIS HOST", "THE INTERNET", "OUT ", "BACK ", "paid", "to websites", "from websites", "relayed by extender, bytes only"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q:\n%s", want, text)
		}
	}
	for _, old := range []string{"RELAY CORE", "earns a hop share", "payout"} {
		if strings.Contains(text, old) {
			t.Errorf("unexpected %q", old)
		}
	}
}
