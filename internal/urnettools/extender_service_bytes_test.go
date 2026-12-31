package urnettools

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/urnetwork/connect/internal/tui"
)

// serviceBytesReading decodes the provider's own JSON names, so a renamed field
// fails here.
func serviceBytesReading(t *testing.T) ExtenderReading {
	t.Helper()
	r := ExtenderReading{Source: SourceControlSocket, Known: true, Running: true, RoleState: "serving", Activating: true,
		CarrierBytes: []ExtenderCarrierBytes{{Carrier: "tcp-443", IngressBytes: 1 << 20, EgressBytes: 2 << 20,
			LifetimeIngressBytes: 1 << 30}}}
	err := json.Unmarshal([]byte(`{"service_bytes_since_unix_ms":1790000000000,"service_bytes":[
		{"service":"forward","ingress_bytes":1048576,"egress_bytes":2097152,"outbound_ingress_bytes":2097152,"outbound_egress_bytes":1048576,"lifetime_ingress_bytes":3221225472},
		{"service":"gossip","ingress_bytes":10485760,"egress_bytes":4194304,"outbound_ingress_bytes":1048576,"lifetime_egress_bytes":5368709120},
		{"service":"feed"},
		{"service":"other","ingress_bytes":1048576}]}`), &r)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestFormatExtenderServiceBytes(t *testing.T) {
	var out bytes.Buffer
	r := serviceBytesReading(t)
	formatExtenderBlock(&out, r, topBase)
	text := strings.Join(strings.Fields(out.String()), " ")
	for _, want := range []string{
		"received sent",
		"relayed: 3.0 MiB 3.0 MiB",
		"extender services: 12.0 MiB 4.0 MiB",
		"gossip: 11.0 MiB 4.0 MiB",
		"handshakes, other: 1.0 MiB 0 B total: 15.0 MiB 7.0 MiB lifetime total: 3.0 GiB 5.0 GiB",
		"counts since 2026-09-21",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(text, "feed:") {
		t.Errorf("a service that moved nothing has a row:\n%s", out.String())
	}
	out.Reset()
	r.ServiceBytes = nil
	formatExtenderBlock(&out, r, topBase)
	if strings.Contains(out.String(), "All extender traffic") {
		t.Errorf("an older provider shows counts it never sent:\n%s", out.String())
	}
}

func TestTopExtenderServiceRows(t *testing.T) {
	r := serviceBytesReading(t)
	got := map[string]string{}
	for _, row := range extenderBoxRowsFor(r, topBase, true) {
		got[row.key] = row.value
	}
	for key, want := range map[string]string{
		"tcp443":   "v1.0 MiB ^2.0 MiB",
		"relayed":  "v3.0 MiB ^3.0 MiB",
		"services": "v12.0 MiB ^4.0 MiB",
		"total":    "v15.0 MiB ^7.0 MiB",
	} {
		if got[key] != want {
			t.Errorf("%s = %q, want %q", key, got[key], want)
		}
	}
}

func TestBytesPageExtenderServiceLine(t *testing.T) {
	m := bytesPageModelWithExtender(t, serviceBytesReading(t))
	draw := func() string {
		b := tui.New(100, 30)
		m.drawBytesPage(b, b.Rect())
		return b.String()
	}
	if got, want := draw(), "relayed 3.0 GiB  extender services 5.0 GiB  total 8.0 GiB  since 2026-09-21"; !strings.Contains(got, want) {
		t.Errorf("lifetime view is missing %q:\n%s", want, got)
	}
	m.bytesSinceStart = true
	if got, want := draw(), "relayed 6.0 MiB  extender services 16.0 MiB  total 22.0 MiB"; !strings.Contains(got, want) {
		t.Errorf("since-start view is missing %q:\n%s", want, got)
	}
}
