package connect

import (
	"testing"
	"testing/synctest"
	"time"
)

// A family that answers while a lookup over both families runs keeps that
// lookup from marking the families down, whether or not the family's own
// lookup has finished when the other ends.
func TestDohFamilyStatesAnsweredFamilyKeepsTheDualMarkOff(t *testing.T) {
	for _, test := range []struct {
		name               string
		finishedBeforeDual bool
	}{
		{"family lookup finished first", true},
		{"family lookup finishes after", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				states := &dohFamilyStates{}
				txtStart := time.Now()
				time.Sleep(time.Second)
				// the ipv4 lookup answered while the txt lookup ran
				states.ipv4.observe(txtStart.Add(-time.Minute), true, false)
				if test.finishedBeforeDual {
					states.afterFamily(4)
				}
				// the txt lookup ends with no answer
				states.dual.observe(txtStart, false, true)
				states.afterDual()
				if !test.finishedBeforeDual {
					states.afterFamily(4)
				}
				if states.dual.downUntil.Load() != 0 {
					t.Error("the dual state is still marked down")
				}
				if states.ipv4.downUntil.Load() != 0 {
					t.Error("the answering ipv4 family was marked down")
				}
				if states.ipv6.downUntil.Load() != 0 {
					t.Error("the ipv6 family was marked down while ipv4 answered")
				}
			})
		})
	}
}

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

// A family lookup that ends without a response, such as a cancelled one, does
// not record a response on the dual state and does not block a concurrent dual
// lookup from marking the silent defaults down.
func TestDohFamilyStatesCancelledFamilyDoesNotClearTheDualMark(t *testing.T) {
	for _, test := range []struct {
		name         string
		priorSuccess bool
	}{
		{"no prior response", false},
		{"after an earlier response", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				states := &dohFamilyStates{}
				if test.priorSuccess {
					states.ipv4.observe(time.Now(), true, false)
					states.afterFamily(4)
					time.Sleep(time.Second)
				}
				txtStart := time.Now()
				time.Sleep(time.Second)
				// the ipv4 lookup is cancelled without any server responding
				states.ipv4.observe(time.Now(), false, false)
				states.afterFamily(4)
				time.Sleep(time.Second)
				// the txt lookup ends with no answer
				states.dual.observe(txtStart, false, true)
				states.afterDual()
				if states.dual.downUntil.Load() == 0 {
					t.Error("the dual state was not marked down")
				}
				if states.ipv4.downUntil.Load() == 0 {
					t.Error("the ipv4 family was not marked down")
				}
				if states.ipv6.downUntil.Load() == 0 {
					t.Error("the ipv6 family was not marked down")
				}
			})
		})
	}
}
