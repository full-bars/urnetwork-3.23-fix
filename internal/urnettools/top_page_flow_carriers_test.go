package urnettools

import (
	"fmt"
	"strings"
	"testing"

	"github.com/urnetwork/connect/internal/tui"
)

func flowCarrierFixture(n int) ExtenderReading {
	names := []string{"tcp-443", "udp-443", "udp-4053", "udp-53", "quic-x", "tcp-8443"}
	r := ExtenderReading{Source: SourceControlSocket, Known: true, Running: true}
	for i := 0; i < n; i++ {
		r.CarrierBytes = append(r.CarrierBytes, ExtenderCarrierBytes{Carrier: names[i], RateInBps: uint64(600000 - i*90000), RateOutBps: uint64(300000 - i*40000), LiveConns: uint64(i + 1)})
	}
	return r
}

func TestFlowGoldCarrierLanes(t *testing.T) {
	for _, ascii := range []bool{false, true} {
		for _, n := range []int{0, 1, 3, 6} {
			t.Run(fmt.Sprintf("n%d_ascii%v", n, ascii), func(t *testing.T) {
				m, b, _ := pageModel(t, 120, 40)
				if ascii {
					m.theme = tui.MonoTheme()
				}
				m.extender = flowCarrierFixture(n)
				m.selectPageID("flow")
				renderFresh(m, b)
				text := b.String()
				for _, want := range []string{"CLIENTS", "in filtered", "platform", "relayed by extender,"} {
					if !strings.Contains(text, want) {
						t.Errorf("missing %q:\n%s", want, text)
					}
				}
				switch n {
				case 0:
					if !strings.Contains(text, "unavailable") {
						t.Errorf("no unavailable text:\n%s", text)
					}
				case 1:
					if !strings.Contains(text, "tcp 443 IN ") || !strings.Contains(text, "tcp 443 OUT ") {
						t.Errorf("one pair missing:\n%s", text)
					}
				case 3:
					for _, want := range []string{"tcp 443 IN ", "udp 443 OUT ", "udp 4053 IN "} {
						if !strings.Contains(text, want) {
							t.Errorf("missing %q:\n%s", want, text)
						}
					}
					if strings.Contains(text, "more") {
						t.Errorf("unexpected overflow:\n%s", text)
					}
				case 6:
					if !strings.Contains(text, "+2 more") || !strings.Contains(text, "udp 53 IN ") || strings.Contains(text, "quic-x") {
						t.Errorf("six carriers should show four pairs and +2 more:\n%s", text)
					}
				}
				for _, bad := range []string{"hop share", "payout", "earn"} {
					if strings.Contains(text, bad) {
						t.Errorf("unexpected %q", bad)
					}
				}
			})
		}
	}
}

func TestFlowCarrierNames(t *testing.T) {
	for in, want := range map[string]string{"tcp-443": "tcp 443", "udp-443": "udp 443", "udp-4053": "udp 4053", "udp-53": "udp 53", "other-9": "other-9"} {
		if got := flowCarrierName(in); got != want {
			t.Errorf("%q = %q, want %q", in, got, want)
		}
	}
}
