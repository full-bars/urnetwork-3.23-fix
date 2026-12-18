package urnettools

import (
	"os"
	"strings"
	"testing"
)

// The guide shows the strip as it looks with every page offered, and it does
// not name a page by a number that moves when a page is left out.
func TestTopDocsPageReferences(t *testing.T) {
	raw, err := os.ReadFile("../../docs/urnet-tools-go.md")
	if err != nil {
		t.Skip("the guide is not in this tree")
	}
	doc := string(raw)
	labels := make([]string, len(topPages))
	for i, p := range topPages {
		labels[i] = topPageLabel(i, p)
	}
	if want := strings.Join(labels, " "); !strings.Contains(doc, want) {
		t.Errorf("the guide's page strip does not match the page table:\n%s", want)
	}
	for _, stale := range []string{"Page 4 has no packet curve", "to open System", "to open Remote", "to open Flow", "to open Panel"} {
		if strings.Contains(doc, stale) {
			t.Errorf("the guide still says %q", stale)
		}
	}
}
