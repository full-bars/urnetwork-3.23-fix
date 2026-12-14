package urnettools

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/internal/tui"
)

func TestTopH3ModeDisplay(t *testing.T) {
	for _, tc := range []struct {
		name, snapshot, description, tag string
	}{
		{"off", `{"h3_mode":"off"}`, "off (H1 only)", "h3:off"},
		{"direct", `{"h3_mode":"direct"}`, "direct (fallbacks on the direct slot only)", ""},
		{"on", `{"h3_mode":"on"}`, "on (beside H1 on the direct slot)", "h3:on"},
		{"auto", `{"h3_mode":"auto"}`, "auto (proxy fallbacks scale with memory pressure)", "h3:auto"},
		{"top", `{"h3_mode":"100"}`, "top 100 (fallbacks on the direct slot and highest-ranked proxies)", "h3:100"},
		{"all", `{"h3_mode":"all"}`, "all (fallbacks on every eligible proxy and the direct slot)", "h3:all"},
		{"old snapshot", `{"v":1}`, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
			snap := topFlowing(t)
			if err := json.Unmarshal([]byte(tc.snapshot), snap); err != nil {
				t.Fatal(err)
			}
			m.apply(0, snap, nil)
			m.transportsHistory.push(transportTestBase, transportBlock(0, 0, 0, 0, 0))

			m.page = pageByID("overview")
			overview := renderText(m, 100, 30)
			if tc.tag == "" {
				if strings.Contains(overview, "h3:") {
					t.Fatalf("unexpected H3 tag:\n%s", overview)
				}
			} else if !strings.Contains(overview, "Now  "+tc.tag) {
				t.Fatalf("Now title is missing %q:\n%s", tc.tag, overview)
			}

			m.page = pageByID("transports")
			transports := renderText(m, 120, 40)
			if !strings.Contains(transports, "collecting the first window") {
				t.Fatalf("missing first window caption:\n%s", transports)
			}
			if tc.description == "" {
				if strings.Contains(transports, "H3 mode:") {
					t.Fatalf("unexpected mode for an old snapshot:\n%s", transports)
				}
			} else if !strings.Contains(transports, "H3 mode: "+tc.description) {
				t.Fatalf("Transports caption is missing %q:\n%s", tc.description, transports)
			}
		})
	}
}

func TestTopH3Frames(t *testing.T) {
	for _, tc := range []struct {
		mode     string
		snapshot string
	}{
		{"on", `{"h3_mode":"on"}`},
		{"direct", `{"h3_mode":"direct"}`},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			clock := &fakeClock{t: topBase}
			m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
			snap := topFlowing(t)
			if err := json.Unmarshal([]byte(tc.snapshot), snap); err != nil {
				t.Fatal(err)
			}
			m.apply(0, snap, nil)

			var prev, cur LiveTransports
			if err := json.Unmarshal([]byte(`{"h3":{},"h1_websocket":{},"h1_plus":{},"dns":{},"dns_pump":{}}`), &prev); err != nil {
				t.Fatal(err)
			}
			// Over 60 seconds, H3 carries 959 B/s out of 159 KiB/s.
			if err := json.Unmarshal([]byte(`{
				"h3":{"bytes_tx":57540,"up":2},
				"h1_websocket":{"up":1},
				"h1_plus":{"bytes_rx":9711420,"up":769},
				"dns":{"up":0},
				"dns_pump":{"up":0}
			}`), &cur); err != nil {
				t.Fatal(err)
			}
			m.transportsHistory.push(transportTestBase, &prev)
			m.transportsHistory.push(transportTestBase+nanos(time.Minute), &cur)

			for _, page := range []string{"overview", "transports"} {
				m.page = pageByID(page)
				if m.page < 0 {
					t.Fatalf("page %q missing", page)
				}
				got, _ := showOnSim(t, m, 120, 40)
				assertGolden(t, "top_h3_"+tc.mode+"_"+page, got)
			}
		})
	}
}
