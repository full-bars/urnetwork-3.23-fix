package connect

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// dohFamilyStates is what a caller of one-shot lookups remembers about silent
// default servers: one state per ip family, and one for the lookups that ask
// both. A family that does not work then takes no time from the other.
type dohFamilyStates struct {
	dual dohPrimaryState
	ipv4 dohPrimaryState
	ipv6 dohPrimaryState
}

func (self *dohFamilyStates) family(ipVersion int) *dohPrimaryState {
	if ipVersion == 6 {
		return &self.ipv6
	}
	return &self.ipv4
}

// reset forgets what the last network showed.
func (self *dohFamilyStates) reset() {
	self.dual.reset()
	self.ipv4.reset()
	self.ipv6.reset()
}

// afterDual applies what a lookup over both families showed: servers that are
// all silent are silent in each family. A response does not say which family
// works, so it changes neither, and a family response since the lookup began
// means the defaults are not all silent: its silence says nothing. A mark
// replaces a family's only while it is in the future and later than the
// family's.
func (self *dohFamilyStates) afterDual() {
	self.dual.stateLock.Lock()
	downUntil, startTime := self.dual.downUntil.Load(), self.dual.lookupStart
	self.dual.stateLock.Unlock()
	if downUntil <= time.Now().UnixNano() {
		return
	}
	if self.ipv4.respondedAfter(startTime) || self.ipv6.respondedAfter(startTime) {
		return
	}
	if self.ipv4.downUntil.Load() < downUntil {
		self.ipv4.downUntil.Store(downUntil)
	}
	if self.ipv6.downUntil.Load() < downUntil {
		self.ipv6.downUntil.Store(downUntil)
	}
}

// afterFamily applies what a lookup over one family showed: servers that
// respond in it are not all silent, which a lookup over both families that
// began before the response also sees.
func (self *dohFamilyStates) afterFamily(ipVersion int) {
	if self.family(ipVersion).lastLookupResponded() {
		self.dual.responded()
	}
}

// dohFamilyStage is the default server stage of a lookup over one ip family
// that runs beside the same lookup over the other. When the default servers of
// one family are silent and those of the other respond, the lookup asks those
// before it gives the name to a backup server. A nil stage has no other family.
type dohFamilyStage struct {
	ipVersion int
	other     *dohFamilyStage
	state     atomic.Pointer[dohPrimaryState]

	endOnce sync.Once
	ended   chan struct{}
	// set before ended closes
	responded bool
	answered  bool
}

func (self *dohFamilyStage) setState(state *dohPrimaryState) {
	if self != nil && state != nil {
		self.state.Store(state)
	}
}

// newDohFamilyStages are the stages of the lookups over ipVersions, one or both
// of 4 and 6.
func newDohFamilyStages(ipVersions []int) []*dohFamilyStage {
	stages := make([]*dohFamilyStage, len(ipVersions))
	for i, ipVersion := range ipVersions {
		stages[i] = &dohFamilyStage{ipVersion: ipVersion, ended: make(chan struct{})}
	}
	if len(stages) == 2 {
		stages[0].other, stages[1].other = stages[1], stages[0]
	}
	return stages
}

// end records whether a default server responded and whether it returned an
// address. The first call counts. Every stage must end, since the other
// family's lookup may wait for it.
func (self *dohFamilyStage) end(responded bool, answered bool) {
	if self == nil {
		return
	}
	self.endOnce.Do(func() {
		self.responded = responded
		self.answered = answered
		close(self.ended)
	})
}

// How long a lookup whose default servers of one family gave no response waits
// for the other family's defaults before it asks the backups. A family that is
// silent must not hold the backups back until its stage ends, and a slow but
// working other family still gets this long to respond when the lookup has
// enough time left.
const dohFamilyOtherWait = 3 * time.Second

// dohFamilyOtherWaitFor bounds the wait for the other family's default servers
// to the smaller of dohFamilyOtherWait and a quarter of the lookup's remaining
// deadline, so a short budget still leaves time for the backups.
func dohFamilyOtherWaitFor(ctx context.Context) time.Duration {
	wait := dohFamilyOtherWait
	if deadline, ok := ctx.Deadline(); ok {
		wait = min(wait, max(0, time.Until(deadline)/4))
	}
	return wait
}

// otherResponded waits a short time for the other family's default server
// stage and reports whether one of its servers responded.
func (self *dohFamilyStage) otherResponded(ctx context.Context) bool {
	if self == nil || self.other == nil {
		return false
	}
	select {
	case <-self.other.ended:
		return self.other.responded
	default:
	}
	wait := dohFamilyOtherWaitFor(ctx)
	if wait <= 0 {
		return false
	}
	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	responded, _ := self.waitOther(waitCtx)
	return responded
}

// otherResultWhileDown waits for the other family's default server stage from
// askWhileDown. When the other family is known healthy, it waits longer than
// dohFamilyOtherWait so a slow working family finishes before backups are
// asked. skipBackups is true when the other family already returned an address
// after the normal short wait, so this family neither leaks the name to
// backups nor spends another slow round-trip on the other family's servers.
func (self *dohFamilyStage) otherResultWhileDown(ctx context.Context) (askOther bool, skipBackups bool) {
	if self == nil || self.other == nil {
		return false, false
	}
	select {
	case <-self.other.ended:
		return self.other.responded, false
	default:
	}
	shortWait := dohFamilyOtherWaitFor(ctx)
	if 0 < shortWait {
		shortCtx, cancel := context.WithTimeout(ctx, shortWait)
		responded, _ := self.waitOther(shortCtx)
		cancel()
		if responded {
			return true, false
		}
		select {
		case <-self.other.ended:
			return self.other.responded, false
		default:
		}
	}
	if !self.other.state.Load().knownHealthy() {
		return false, false
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		return false, false
	}
	extraWait := max(0, time.Until(deadline)*3/4)
	if extraWait <= 0 {
		return false, false
	}
	extraCtx, cancel := context.WithTimeout(ctx, extraWait)
	responded, answered := self.waitOther(extraCtx)
	cancel()
	if responded {
		if answered {
			return false, true
		}
		return true, false
	}
	return false, false
}

// waitOther waits for the other family's default server stage until ctx ends
// and reports whether one of its servers responded and whether it returned an
// address.
func (self *dohFamilyStage) waitOther(ctx context.Context) (responded bool, answered bool) {
	if self == nil || self.other == nil {
		return false, false
	}
	select {
	case <-self.other.ended:
		return self.other.responded, self.other.answered
	case <-ctx.Done():
		return false, false
	}
}

// waitOtherRespondedWithoutAddress waits for the other family's default server
// stage until ctx ends and reports whether one of its servers responded with
// no address.
func (self *dohFamilyStage) waitOtherRespondedWithoutAddress(ctx context.Context) bool {
	responded, answered := self.waitOther(ctx)
	return responded && !answered
}

// otherDohServers are the default servers of the other family that primaries does
// not hold.
func (self *dohFamilyStage) otherDohServers(settings *DohSettings, primaries []DohServer) []DohServer {
	if self == nil || self.other == nil {
		return nil
	}
	return slices.DeleteFunc(remoteDohServers(settings, self.other.ipVersion), func(server DohServer) bool {
		return slices.Contains(primaries, server)
	})
}
