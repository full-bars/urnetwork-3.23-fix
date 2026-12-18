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
	for _, want := range []string{"[9 Flow]", "Tunnel side", "Provider", "Exit side", "Billable toward exit", "Billable toward tunnel", "Extender from clients", "Extender to clients", "RELAY CORE", "EXTENDER", "upload", "download", "ports: unavailable", "relayed by extender,", "bytes only"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q:\n%s", want, text)
		}
	}
}

func TestFlowPageBalance(t *testing.T) {
	for _, tc := range []struct {
		up, down      float64
		marker, label string
	}{
		{0, 0, "-----|-----", "balanced"}, {1, 1, "-----|-----", "balanced"}, {4, 6, "----|------", "balanced"}, {6, 4, "------|----", "balanced"}, {9, 1, "---------|-", "mostly upload"}, {1, 9, "-|---------", "mostly download"},
	} {
		marker, label := flowBalance(tc.up, tc.down)
		if marker != tc.marker || label != tc.label {
			t.Errorf("%v/%v = %q %q", tc.up, tc.down, marker, label)
		}
	}
}
