package urnettools

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestHotSwapSnapshotGate(t *testing.T) {
	cases := []struct {
		name        string
		answers     []bool
		proof       takeoverProof
		wantCalls   int
		wantTrigger bool
	}{
		{"no answer", []bool{false, false, false}, takeoverProof{}, 3, false},
		{"answers on retry", []bool{false, true}, takeoverProof{InstanceID: "parent"}, 2, true},
		{"old format answers", []bool{true}, takeoverProof{BuildVersion: "old"}, 1, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls, sleeps, triggers := 0, 0, 0
			query := func(Provider) (takeoverProof, bool) {
				calls++
				if calls > len(tc.answers) {
					t.Fatal("too many queries")
				}
				return tc.proof, tc.answers[calls-1]
			}
			trigger := func(Provider) error { triggers++; return nil }
			sleep := func(time.Duration) { sleeps++ }
			got, err := triggerHotSwapWithSnapshot(Provider{}, query, trigger, sleep)
			if calls != tc.wantCalls || sleeps != calls-1 {
				t.Errorf("queries=%d sleeps=%d", calls, sleeps)
			}
			if (triggers == 1) != tc.wantTrigger {
				t.Errorf("triggers=%d", triggers)
			}
			if tc.wantTrigger {
				if err != nil || !got.snapshotAnswered || got.InstanceID != tc.proof.InstanceID {
					t.Errorf("snapshot=%+v error=%v", got, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "control socket") {
				t.Errorf("missing reason: %v", err)
			}
		})
	}
	t.Run("trigger error", func(t *testing.T) {
		sentinel := errors.New("trigger failed")
		_, err := triggerHotSwapWithSnapshot(Provider{}, func(Provider) (takeoverProof, bool) { return takeoverProof{}, true }, func(Provider) error { return sentinel }, func(time.Duration) { t.Fatal("unexpected sleep") })
		if !errors.Is(err, sentinel) {
			t.Fatalf("got %v", err)
		}
	})
}
