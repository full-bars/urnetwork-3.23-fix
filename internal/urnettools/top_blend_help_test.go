package urnettools

import (
	"strings"
	"testing"

	"github.com/urnetwork/connect/internal/tui"
)

func TestTopBlendHelpScanShortcutIsStyleAware(t *testing.T) {
	clock := &fakeClock{t: topBase}
	split := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	splitHelp := strings.Join(split.helpText(), "\n")
	if !strings.Contains(splitHelp, "S                start a UDP and IPv6 capability scan on the selected provider") {
		t.Fatalf("split help lost the scan shortcut:\n%s", splitHelp)
	}
	blend := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	blend.viewStyle = topStyleBlend
	blendHelp := strings.Join(blend.helpText(), "\n")
	for _, want := range []string{"Resources popup", "Capability scan"} {
		if !strings.Contains(blendHelp, want) {
			t.Fatalf("blend help missing %q:\n%s", want, blendHelp)
		}
	}
	if strings.Contains(blendHelp, "S                start a UDP") {
		t.Fatalf("blend help still says S starts the scan:\n%s", blendHelp)
	}
}
