package urnettools

import (
	"strings"
	"testing"

	"github.com/urnetwork/connect/internal/tui"
)

func TestTopBlendCombinedHistoryOffersDirectionPages(t *testing.T) {
	m, _ := newBlendTestModel(t, true)
	m.snap.Traffic.Directions = nil
	m.viewStyle = topStyleBlend
	if !m.billablePageAvailable(tui.Rect{}) || !m.totalPageAvailable(tui.Rect{}) {
		t.Fatal("blend style should offer Billable and Total for combined history")
	}
	idx, _ := m.pageStrip(m.pageArea())
	for _, id := range []string{"billable", "total"} {
		found := false
		for _, p := range idx {
			if p == pageByID(id) {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("strip offers %v without %s", idx, id)
		}
	}
	for id, want := range map[string]string{"billable": "COMBINED BILLABLE", "total": "COMBINED TOTAL"} {
		m.page = pageByID(id)
		b := tui.New(140, 40)
		renderFresh(m, b)
		if !strings.Contains(b.String(), want) {
			t.Fatalf("%s page missing %q:\n%s", id, want, b.String())
		}
	}
}
