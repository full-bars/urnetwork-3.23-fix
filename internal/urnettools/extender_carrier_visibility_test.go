package urnettools

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestExtenderStatusCarrierVisibility(t *testing.T) {
	r := ExtenderReading{Source: SourceControlSocket, Known: true, Running: true,
		Ports: []ExtenderPort{{Name: "tcp 443", Up: true}, {Name: "udp 443", Up: true}, {Name: "dns 4053", Up: true}},
		Families: []ExtenderFamily{{IpVersion: 4, State: "activated", Ports: []ExtenderFamilyPort{
			{Name: "tcp 443", State: "bound, accepted"},
			{Name: "udp 443", State: "bound, probe failed"},
			{Name: "dns 4053", State: "bound, probe failed"},
		}}},
	}
	var b bytes.Buffer
	formatExtenderBlock(&b, r, time.Time{})
	for _, want := range []string{"tcp 443: bound, accepted", "udp 443: bound, probe failed", "dns 4053: bound, probe failed"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("missing %q in %s", want, b.String())
		}
	}
	rows := extenderBoxRows(r, time.Time{})
	count := 0
	for _, row := range rows {
		if strings.Contains(row.value, "probe failed") {
			count++
		}
	}
	if count != 2 {
		t.Fatalf("top probe-failed rows = %d: %+v", count, rows)
	}
}

// A provider that still uses the older, longer wording keeps its warning colour
// in a newer top.
func TestTopExtenderWarnsOnOlderLeftOutWording(t *testing.T) {
	r := ExtenderReading{Source: SourceControlSocket, Known: true, Running: true,
		Families: []ExtenderFamily{{IpVersion: 4, State: "activated", Ports: []ExtenderFamilyPort{
			{Name: "udp 443", State: "bound, left out by the platform (probe failed)"},
			{Name: "tcp 443", State: "bound, not confirmed"},
		}}},
	}
	warn, info := 0, 0
	for _, row := range extenderBoxRows(r, time.Time{}) {
		switch {
		case strings.Contains(row.value, "left out") && row.level == topWarn:
			warn++
		case strings.Contains(row.value, "not confirmed") && row.level == topInfo:
			info++
		}
	}
	if warn != 1 || info != 1 {
		t.Fatalf("warn rows = %d, info rows = %d, want 1 and 1", warn, info)
	}
}
