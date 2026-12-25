package connect

import (
	"testing"
	"testing/synctest"
	"time"
)

// A dual mark that has passed, or is older than a family's own, does not
// replace the family's mark.
func TestDohFamilyStatesAfterDualOnlyKeepsALaterFutureMark(t *testing.T) {
	for _, test := range []struct {
		name     string
		dual     time.Duration
		ipv4     time.Duration
		ipv6     time.Duration
		wantIPv4 time.Duration
		wantIPv6 time.Duration
	}{
		{"expired dual keeps fresh family marks", -time.Minute, time.Minute, 2 * time.Minute, time.Minute, 2 * time.Minute},
		{"earlier dual keeps a later family mark", 30 * time.Second, time.Minute, 0, time.Minute, 30 * time.Second},
		{"later dual marks both families", 2 * time.Minute, time.Minute, 0, 2 * time.Minute, 2 * time.Minute},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				now := time.Now()
				states := &dohFamilyStates{}
				states.dual.downUntil.Store(now.Add(test.dual).UnixNano())
				states.ipv4.downUntil.Store(now.Add(test.ipv4).UnixNano())
				states.ipv6.downUntil.Store(now.Add(test.ipv6).UnixNano())
				states.afterDual()
				if got := time.Unix(0, states.ipv4.downUntil.Load()); !got.Equal(now.Add(test.wantIPv4)) {
					t.Errorf("ipv4 down until %v, want %v", got, now.Add(test.wantIPv4))
				}
				if got := time.Unix(0, states.ipv6.downUntil.Load()); !got.Equal(now.Add(test.wantIPv6)) {
					t.Errorf("ipv6 down until %v, want %v", got, now.Add(test.wantIPv6))
				}
			})
		})
	}
}
