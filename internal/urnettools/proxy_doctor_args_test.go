package urnettools

import "testing"

func TestEmptyProcessOutputIsUnreadable(t *testing.T) {
	for _, out := range []string{"", "\n", "  \r\n"} {
		if args := processArgsFromOutput(out); args != nil {
			t.Errorf("processArgsFromOutput(%q) = %#v, want nil", out, args)
		}
	}
	if args := processArgsFromOutput("provider provide\n"); len(args) != 2 {
		t.Errorf("args = %#v, want two", args)
	}
}
