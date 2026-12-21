package urnettools

import (
	"strings"
	"testing"
)

func TestTopCobraHelpLabelsBlendPopupsAndSplitScan(t *testing.T) {
	long := newTopCmd().Long
	for _, want := range []string{
		"N X I E S        blend style popups",
		"S                split style: start a UDP and IPv6 capability scan",
	} {
		if !strings.Contains(long, want) {
			t.Fatalf("top cobra help missing %q:\n%s", want, long)
		}
	}
}
