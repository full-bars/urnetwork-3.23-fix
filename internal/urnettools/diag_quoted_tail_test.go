package urnettools

import (
	"strings"
	"testing"
)

// A secret in escaped single quotes, or one that holds a JSON pair, must not
// leave its tail in the text.
func TestDiagScrubKeepsNoTailOfQuotedSecret(t *testing.T) {
	for _, in := range []string{
		`token=\'synthetic-a9 synthetic-b9\' next=kept`,
		`secret="x \"token\":\"synthetic-a9\" synthetic-b9" next=kept`,
		`secret="x \"token\":12345 synthetic-b9" next=kept`,
		`secret="x 'token':'synthetic-a9' synthetic-b9" next=kept`,
	} {
		got := diagScrubText(in)
		if strings.Contains(got, "synthetic-") || !strings.Contains(got, "next=kept") {
			t.Errorf("%s -> %s", in, got)
		}
	}
}
