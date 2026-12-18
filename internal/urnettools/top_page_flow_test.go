package urnettools

import (
	"strings"
	"testing"
	"time"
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

func TestFlowPagePayloadAndSocket(t *testing.T) {
	m, b, _ := pageModel(t, 120, 40)
	m.transportsHistory.push(int64(time.Second), &LiveTransports{H1WebSocket: &LiveTransport{BytesRx: 100, BytesTx: 200}, H3: &LiveTransport{BytesRx: 300, BytesTx: 400}})
	m.transportsHistory.push(int64(2*time.Second), &LiveTransports{H1WebSocket: &LiveTransport{BytesRx: 1124, BytesTx: 2248}, H3: &LiveTransport{BytesRx: 3372, BytesTx: 4496}})
	m.selectPageID("flow")
	renderFresh(m, b)
	text := b.String()
	for _, want := range []string{"Platform payload", "H1 rx/tx 1.0 KiB/s / 2.0 KiB/s", "H3 rx/tx 3.0 KiB/s / 4.0 KiB/s", "control: unavailable until counted", "Observed socket I/O", "RX ", "TX ", "Coverage incomplete", "Relayed by extender (bytes only)"} {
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
