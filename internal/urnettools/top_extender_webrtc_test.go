package urnettools

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

// WebRTC bytes show in the box and in status, and the part with no known
// family is named as such.
func TestWebRtcBytesShowWithUnknownFamily(t *testing.T) {
	r := ExtenderReading{Source: SourceControlSocket, Running: true, CarrierBytes: []ExtenderCarrierBytes{{
		Carrier: "webrtc", IngressBytes: 4096, EgressBytes: 2048, IngressBytesV4: 1024, EgressBytesV4: 1024,
		ConnsTotal: 3, ConnsTotalV4: 1,
	}}}
	var box []string
	for _, row := range extenderBoxRows(r, time.Unix(0, 0)) {
		box = append(box, row.key+" "+row.value)
	}
	text := strings.Join(box, "\n")
	for _, want := range []string{"webrtc ↓4.0 KiB ↑2.0 KiB", "other ↓3.0 KiB ↑1.0 KiB family unknown"} {
		if !strings.Contains(text, want) {
			t.Errorf("box missing %q:\n%s", want, text)
		}
	}
	var status bytes.Buffer
	formatExtenderTraffic(&status, r)
	for _, want := range []string{"webrtc:", "unknown:", "0 live, 2 total"} {
		if !strings.Contains(status.String(), want) {
			t.Errorf("status missing %q:\n%s", want, status.String())
		}
	}
}
