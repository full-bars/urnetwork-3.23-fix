package urnettools

import (
	"strings"
	"testing"

	"github.com/urnetwork/connect/internal/tui"
)

func TestTopBlendFooterHintsFit80Columns(t *testing.T) {
	m, _ := newBlendTestModel(t, true)
	b := tui.New(80, 24)
	m.render(b)
	lines := strings.Split(strings.TrimRight(b.String(), "\n"), "\n")
	footer := lines[len(lines)-1]
	for _, want := range []string{"[/] page", "m menu", "q quit"} {
		if !strings.Contains(footer, want) {
			t.Fatalf("80-col blend footer missing %q: %q", want, footer)
		}
	}
	for _, name := range []string{"footer:pages", "footer:menu", "footer:quit"} {
		r := regionByName(m.regions, name)
		if r == nil {
			t.Fatalf("80-col blend footer recorded no %s hit region", name)
		}
		if got := hitRegion(m.regions, r.Rect.X, r.Rect.Y); got != name {
			t.Fatalf("hit region at %s = %q", name, got)
		}
	}
}
