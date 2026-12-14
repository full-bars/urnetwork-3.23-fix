package urnettools

import (
	"testing"
	"time"

	"github.com/urnetwork/connect/internal/tui"
)

func actionTexts(m *topModel) []string {
	var out []string
	for _, e := range m.events {
		out = append(out, e.Text)
	}
	return out
}

func hasEvent(m *topModel, text string) int {
	n := 0
	for _, e := range m.events {
		if e.Text == text {
			n++
		}
	}
	return n
}

func actionAt(clock *fakeClock, ago time.Duration) string {
	return clock.Now().Add(-ago).UTC().Format(time.RFC3339Nano)
}

// Operator actions the provider reports show in the Events panel once, and a new
// provider run starts the numbering again.
func TestTopEventsShowProviderActionsOnce(t *testing.T) {
	clock := &fakeClock{t: topBase}
	snap := topFlowing(t)
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)

	snap.Actions = []SnapshotAction{
		{Seq: 1, At: actionAt(clock, 3*time.Minute), Level: "info", Text: "trim: cap 2750 running proxies (was 3000), 3000 running now"},
		{Seq: 2, At: actionAt(clock, 2*time.Minute), Level: "warn", Text: "control: set gogc=banana failed: must be a number"},
	}
	m.apply(0, snap, nil)
	for _, want := range []string{snap.Actions[0].Text, snap.Actions[1].Text} {
		if hasEvent(m, want) != 1 {
			t.Fatalf("event %q shown %d times, want 1; events: %v", want, hasEvent(m, want), actionTexts(m))
		}
	}
	for _, e := range m.events {
		if e.Text == snap.Actions[1].Text && e.Level != topWarn {
			t.Fatalf("a failed action shows at level %v, want warn", e.Level)
		}
	}

	// The same feed on the next poll adds nothing. One new entry adds one event.
	clock.Advance(time.Second)
	snap2 := *snap
	snap2.Actions = append(append([]SnapshotAction(nil), snap.Actions...),
		SnapshotAction{Seq: 3, At: actionAt(clock, 0), Level: "info", Text: "control: set h3=off"})
	m.apply(0, &snap2, nil)
	for _, a := range snap2.Actions {
		if hasEvent(m, a.Text) != 1 {
			t.Fatalf("event %q shown %d times after the second poll, want 1", a.Text, hasEvent(m, a.Text))
		}
	}

	// A provider restart numbers its feed from 1 again. Its entries must show.
	clock.Advance(time.Minute)
	snap3 := *snap
	snap3.StartedAt = clock.Now().UTC().Format(time.RFC3339)
	snap3.Actions = []SnapshotAction{{Seq: 1, At: actionAt(clock, 5*time.Second), Level: "info", Text: "control: set node_name"}}
	m.apply(0, &snap3, nil)
	if hasEvent(m, "control: set node_name") != 1 {
		t.Fatalf("an action after a restart was not shown; events: %v", actionTexts(m))
	}
}

// Opening top shows recent actions, and an old feed is not replayed.
func TestTopEventsBackfillIsLimited(t *testing.T) {
	clock := &fakeClock{t: topBase}
	snap := topFlowing(t)
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	snap.Actions = []SnapshotAction{
		{Seq: 1, At: actionAt(clock, 3*time.Hour), Level: "info", Text: "control: set old"},
		{Seq: 2, At: actionAt(clock, 2*time.Minute), Level: "info", Text: "control: set recent"},
	}
	m.apply(0, snap, nil)
	if hasEvent(m, "control: set old") != 0 {
		t.Fatalf("an action from three hours ago was replayed: %v", actionTexts(m))
	}
	if hasEvent(m, "control: set recent") != 1 {
		t.Fatalf("a recent action was not shown: %v", actionTexts(m))
	}
}
