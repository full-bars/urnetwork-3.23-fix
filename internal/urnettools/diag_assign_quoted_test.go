package urnettools

import (
	"strings"
	"testing"
)

func TestDiagScrubEscapedQuotedAssignment(t *testing.T) {
	for _, in := range []string{
		`msg="token=\"synthetic-a9 synthetic-b9\""`,
		`msg="password='synthetic-a9 synthetic-b9'"`,
		`secret="synthetic-a9 synthetic-b9" next=kept`,
		`token=\\\"synthetic-a9 synthetic-b9\\\"`,
	} {
		out := diagScrubText(in)
		if strings.Contains(out, "synthetic") {
			t.Errorf("%s still shows a secret: %s", in, out)
		}
	}
	if out := diagScrubText(`secret="synthetic-a9" next=kept`); !strings.Contains(out, "next=kept") {
		t.Errorf("the text after the value is gone: %s", out)
	}
}
