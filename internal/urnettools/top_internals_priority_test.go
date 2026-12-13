package urnettools

import (
	"testing"

	"github.com/urnetwork/connect/internal/tui"
)

// The Internals box must keep its rows while the Extender box and the optional
// Now blocks change height, because they take what is left after Internals.
func TestTopInternalsKeepsRowsWhenExtenderGrows(t *testing.T) {
	clock := &fakeClock{t: topBase}
	snap, lt := topFlowingWithFamily(t)
	short := ExtenderReading{
		Source: SourceControlSocket, Known: true, Setting: "on", Running: true, RoleState: "serving",
		LiveClients: 2,
		Served:      ExtenderServed{Last24h: 10, Last7d: 50, Lifetime: 200},
	}
	tall := short
	tall.Ports = []ExtenderPort{{Name: "tcp-443", Up: true}, {Name: "tcp-8443", Up: true}, {Name: "udp-443", Up: false, Error: "address in use"}}
	tall.DnsPorts = []int{53, 5353}
	tall.Families = []ExtenderFamily{{}, {}}

	for _, h := range []int{44, 48, 52, 60} {
		for name, rd := range map[string]ExtenderReading{"short": short, "tall": tall} {
			m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
			m.apply(0, snap, nil)
			m.applyTraffic(0, lt, nil)
			m.extender = rd
			m.applyInternals(m.gen, fakeInternals(1, 100, 1, 1), nil)
			got, _ := showOnSim(t, m, 120, h)
			if !m.withInternals {
				t.Fatalf("%s extender at 120x%d: Internals dropped\n%s", name, h, got)
			}
			if !m.showExtender {
				t.Fatalf("%s extender at 120x%d: Extender dropped\n%s", name, h, got)
			}
		}
	}
}
