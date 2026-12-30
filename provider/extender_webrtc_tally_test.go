package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/extender"
)

// A tally saved before the webrtc carrier was counted still loads, and webrtc
// bytes are then kept beside the ports, unknown family included in the total.
func TestExtenderBytesTallyTakesWebRtcIntoAnOldFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "extender_bytes.json")
	old := `{"since_unix":1700000000,"carriers":{"tcp-443":{"ingress_bytes":10,"egress_bytes":20,"ingress_bytes_v4":10,"egress_bytes_v4":20}}}`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	tally := newExtenderBytesTally(path)
	if err := tally.Load(); err != nil {
		t.Fatal(err)
	}
	tally.Observe(map[string]extender.ExtenderCarrierByteStats{
		connect.ExtenderCarrierWebRtc: {Carrier: connect.ExtenderCarrierWebRtc, IngressBytes: 100, EgressBytes: 50, IngressBytesV6: 60, EgressBytesV6: 20},
	})
	if err := tally.Save(); err != nil {
		t.Fatal(err)
	}
	reloaded := newExtenderBytesTally(path)
	if err := reloaded.Load(); err != nil {
		t.Fatal(err)
	}
	_, carriers := reloaded.Lifetime()
	webRtc := carriers[connect.ExtenderCarrierWebRtc]
	if webRtc.IngressBytes != 100 || webRtc.EgressBytes != 50 || webRtc.IngressBytesV6 != 60 {
		t.Fatalf("webrtc lifetime = %+v", webRtc)
	}
	if carriers["tcp-443"].EgressBytes != 20 {
		t.Fatalf("the old totals were lost: %+v", carriers)
	}
}
