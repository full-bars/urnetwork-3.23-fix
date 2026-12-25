package urnettools

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestExtenderServedUnavailableWindowsFormatNA(t *testing.T) {
	unavailable := ExtenderServed{Lifetime: 17, WindowsUnavailable: true}
	if got := extenderServedText(unavailable); got != "n/a 24h n/a 7d 17 all" {
		t.Fatalf("unavailable served text = %q, want n/a windows", got)
	}
	zero := ExtenderServed{Last24h: 0, Last7d: 0, Lifetime: 0}
	if got := extenderServedText(zero); got != "0 24h 0 7d 0 all" {
		t.Fatalf("reported zero served text = %q, want numeric zero", got)
	}
}

func TestExtenderServedUnmarshalTracksWindowPresence(t *testing.T) {
	var absent ExtenderServed
	if err := json.Unmarshal([]byte(`{"lifetime":7}`), &absent); err != nil {
		t.Fatal(err)
	}
	if !absent.WindowsUnavailable || absent.Lifetime != 7 {
		t.Fatalf("absent windows decoded %+v, want unavailable lifetime 7", absent)
	}
	var present ExtenderServed
	if err := json.Unmarshal([]byte(`{"last_24h":0,"last_7d":0,"lifetime":0}`), &present); err != nil {
		t.Fatal(err)
	}
	if present.WindowsUnavailable {
		t.Fatalf("reported zero windows decoded %+v, want numeric zeros", present)
	}
}

func TestExtenderBlockShowsUnavailableWindowsAsNA(t *testing.T) {
	var out strings.Builder
	formatExtenderBlock(&out, ExtenderReading{
		Source: SourceControlSocket, Known: true, Running: true, RoleState: "serving",
		Served: ExtenderServed{Lifetime: 9, WindowsUnavailable: true},
	}, topBase)
	if !strings.Contains(out.String(), "24h n/a, 7d n/a, lifetime 9") {
		t.Fatalf("unavailable block did not format n/a windows:\n%s", out.String())
	}
	out.Reset()
	formatExtenderBlock(&out, ExtenderReading{
		Source: SourceControlSocket, Known: true, Running: true, RoleState: "serving",
		Served: ExtenderServed{Last24h: 0, Last7d: 0, Lifetime: 9},
	}, topBase)
	if !strings.Contains(out.String(), "24h 0, 7d 0, lifetime 9") {
		t.Fatalf("reported zero block did not keep numeric zero:\n%s", out.String())
	}
}
