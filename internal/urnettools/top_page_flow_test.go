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

func TestFlowVerdict(t *testing.T) {
	for _, tc := range []struct {
		out, back float64
		stale     bool
		want      string
	}{
		{0, 0, false, "balanced"}, {1e6, 1e6, false, "balanced"}, {1e6, 1.2e6, false, "balanced"}, {1e6, 2e6, false, "mostly BACK to users"},
		{2e6, 1e6, false, "mostly OUT to the internet"}, {5e6, 0, false, "mostly OUT to the internet"}, {0, 5e6, false, "mostly BACK to users"}, {9e6, 1e6, true, "no data"},
	} {
		if got := flowVerdict(tc.out, tc.back, tc.stale); got != tc.want {
			t.Errorf("flowVerdict(%v, %v, %v) = %q, want %q", tc.out, tc.back, tc.stale, got, tc.want)
		}
	}
}
