package urnettools

import "testing"

func TestConnectionRegionIsNotShownInDiag(t *testing.T) {
	if got := diagSettingValue("connection_region", "ir"); got != "(set)" {
		t.Errorf("diag shows %q", got)
	}
	if got := diagSettingValue("connection_region", "off"); got != "off" {
		t.Errorf("diag shows %q for off", got)
	}
}
