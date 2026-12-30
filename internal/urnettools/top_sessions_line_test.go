package urnettools

import (
	"strings"
	"testing"

	"github.com/urnetwork/connect/internal/tui"
)

// The Now box names each session count with a word and a space, and never cuts
// the TLS only count off a narrow panel.
func TestNowSessionsLineSpellsAndKeepsEveryCount(t *testing.T) {
	m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	tlsOnly := 93
	for _, tc := range []struct {
		width   int
		labeled bool
	}{{40, true}, {30, true}, {26, false}} {
		m.snap = &NodeSnapshot{Sessions: SnapshotSessions{PQE: 1200, Classical: 14, TLSOnly: &tlsOnly}}
		b := tui.New(tc.width, 30)
		m.drawNow(b)
		text := b.String()
		if !strings.Contains(text, "pqe 1200 cl 14 tls 93") {
			t.Fatalf("width %d: sessions counts missing:\n%s", tc.width, text)
		}
		if strings.Contains(text, "sessions") != tc.labeled {
			t.Fatalf("width %d: label shown = %v, want %v:\n%s", tc.width, !tc.labeled, tc.labeled, text)
		}
	}
}
