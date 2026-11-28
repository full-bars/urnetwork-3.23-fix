package connect

import (
	"sync"
	"sync/atomic"
	"time"
)

// Ack yield per destination.
//
// A provider answers a client by sending it frames and waiting for the client to
// acknowledge them. Per-item timers cannot tell a client that is gone from a slow
// one, and the transfer sequence for a destination comes and goes every minute,
// so nothing remembered "this client has not acknowledged anything for minutes".
// This record does. It lives with the send buffer, keyed by destination, and
// outlives the sequences.
//
// silentSince is the first write after the destination last acknowledged
// anything, and is cleared by any acknowledgement. A destination that is written
// to and never answers keeps its silentSince for as long as it stays silent, so
// the silence is measured in wall time whether or not the backend is degraded.

type destinationYield struct {
	destinationId Id
	// Serializes delivery evidence and the decision to release a silence.
	mutex           sync.Mutex
	retired         bool
	epoch           uint64
	sentBytes       int64
	ackedBytes      int64
	silentSinceNano int64
	lastAckNano     int64
	lastSendNano    int64
	// releasedAtNano is when this destination was last released (or, in shadow,
	// would have been); zero once it has acknowledged since. releasedShadow tells
	// the two apart.
	releasedAtNano int64
	releasedShadow bool
}

func (self *destinationYield) noteSend(byteCount int, nowNano int64) bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if self.retired {
		return false
	}
	self.sentBytes += int64(byteCount)
	self.lastSendNano = nowNano
	if self.silentSinceNano == 0 {
		self.silentSinceNano = nowNano
	}
	return true
}

func (self *destinationYield) noteAckedBytes(byteCount int) bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if self.retired {
		return false
	}
	self.ackedBytes += int64(byteCount)
	return true
}

// noteLive records proof of delivery as soon as a valid acknowledgement is
// admitted. The send owner counts the bytes separately when it settles them.
// Advancing the epoch invalidates a release decision taken before this ack.
func (self *destinationYield) noteLive(nowNano int64) bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if self.retired {
		return false
	}
	self.epoch++
	self.lastAckNano = max(self.lastAckNano, nowNano)
	if released := self.releasedAtNano; released != 0 && released < nowNano {
		recordReturnAfterRelease(self.releasedShadow, time.Duration(nowNano-released))
	}
	if since := self.silentSinceNano; since != 0 && since < nowNano {
		recordRecoveredSilence(time.Duration(nowNano - since))
	}
	self.releasedAtNano = 0
	self.silentSinceNano = 0
	return true
}

// markReleasedWithLock starts timing the return and invalidates earlier views.
func (self *destinationYield) markReleasedWithLock(nowNano int64, shadow bool) {
	self.epoch++
	self.releasedAtNano = nowNano
	self.releasedShadow = shadow
	self.silentSinceNano = 0
}

// destinationYieldView is a point-in-time reading of one destination. Durations
// are zero when the event never happened.
type destinationYieldView struct {
	DestinationId Id
	// owner is the send buffer holding the record, set when views from several
	// send buffers are judged together.
	owner  *SendBuffer
	epoch  uint64
	record *destinationYield
	// SilentFor is how long the destination has been written to without
	// acknowledging anything. Zero when it is not silent.
	SilentFor time.Duration
	// SinceLastAck and SinceLastSend are zero when it never happened.
	SinceLastAck  time.Duration
	SinceLastSend time.Duration
	SentBytes     int64
	AckedBytes    int64
}

func (self *destinationYield) view(now time.Time) destinationYieldView {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return self.viewWithLock(now)
}

func (self *destinationYield) viewWithLock(now time.Time) destinationYieldView {
	age := func(nano int64) time.Duration {
		if nano == 0 {
			return 0
		}
		return max(0, now.Sub(time.Unix(0, nano)))
	}
	return destinationYieldView{
		DestinationId: self.destinationId,
		epoch:         self.epoch,
		record:        self,
		SilentFor:     age(self.silentSinceNano),
		SinceLastAck:  age(self.lastAckNano),
		SinceLastSend: age(self.lastSendNano),
		SentBytes:     self.sentBytes,
		AckedBytes:    self.ackedBytes,
	}
}

// yieldFor returns the yield record for a destination, creating it on first use.
func (self *SendBuffer) yieldFor(destinationId Id) *destinationYield {
	if existing, ok := self.yields.Load(destinationId); ok {
		return existing.(*destinationYield)
	}
	created, _ := self.yields.LoadOrStore(destinationId, &destinationYield{destinationId: destinationId})
	return created.(*destinationYield)
}

// DestinationYields reads every destination this send buffer has written to. A
// record idle for yieldRetention is dropped.
func (self *SendBuffer) DestinationYields(now time.Time) []destinationYieldView {
	var views []destinationYieldView
	self.visitDestinationYields(now, func(yield *destinationYield) {
		views = append(views, yield.viewWithLock(now))
	})
	return views
}

const (
	// yieldRetention is how long a destination with nothing outstanding is
	// remembered.
	yieldRetention     = 15 * time.Minute
	yieldPruneInterval = time.Minute
)

// A write can trigger pruning even in clients with no provider sweeper. Only
// one writer per buffer scans in an interval and pruning takes no snapshots.
func (self *SendBuffer) pruneDestinationYields(now time.Time) {
	next := self.nextYieldPruneNano.Load()
	if next <= now.UnixNano() && self.nextYieldPruneNano.CompareAndSwap(next, now.Add(yieldPruneInterval).UnixNano()) {
		self.visitDestinationYields(now, nil)
	}
}

func (self *SendBuffer) visitDestinationYields(now time.Time, visit func(*destinationYield)) {
	self.yields.Range(func(key, value any) bool {
		yield := value.(*destinationYield)
		yield.mutex.Lock()
		defer yield.mutex.Unlock()
		if yield.retired {
			return true
		}
		// a destination nothing has been sent to or acknowledged by for a while is
		// forgotten whether or not it was silent: silence only means something
		// while we are still writing to it
		lastActivity := max(yield.lastSendNano, yield.lastAckNano)
		if lastActivity == 0 || yieldRetention < now.Sub(time.Unix(0, lastActivity)) {
			yield.retired = true
			self.yields.CompareAndDelete(key, yield)
		} else if visit != nil {
			visit(yield)
		}
		return true
	})
}

// MarkDestinationReleased forgets a destination's silence after releasing it and
// starts timing how long it takes to come back.
func (self *SendBuffer) MarkDestinationReleased(destinationId Id, now time.Time, shadow bool) {
	if existing, ok := self.yields.Load(destinationId); ok {
		yield := existing.(*destinationYield)
		yield.mutex.Lock()
		defer yield.mutex.Unlock()
		if !yield.retired {
			yield.markReleasedWithLock(now.UnixNano(), shadow)
		}
	}
}

// releaseDestination orders both cancellations and the release mark with
// accepted acknowledgements. The destination lock precedes the send buffer and
// NAT shard locks; their cancellation paths do not wait for ACK workers.
func (self *SendBuffer) releaseDestination(view destinationYieldView, now time.Time, shadow bool, cancel func()) bool {
	yield := view.record
	yield.mutex.Lock()
	defer yield.mutex.Unlock()
	if yield.retired || yield.epoch != view.epoch || yield.silentSinceNano == 0 {
		return false
	}
	if !shadow {
		cancel()
	}
	yield.markReleasedWithLock(now.UnixNano(), shadow)
	return true
}

// HeldBytes is the undelivered bytes queued for resend across every send
// sequence to one destination.
func (self *SendBuffer) HeldBytes(destinationId Id) int64 {
	self.mutex.Lock()
	sequences := []*SendSequence{}
	for id, sendSequence := range self.sendSequences {
		if id.Destination.DestinationId == destinationId {
			sequences = append(sequences, sendSequence)
		}
	}
	self.mutex.Unlock()
	total := int64(0)
	for _, sendSequence := range sequences {
		_, byteCount := sendSequence.resendQueue.QueueSize()
		total += int64(byteCount)
	}
	return total
}

// CancelDestination cancels every send sequence to one destination and returns
// how many. Cancelling fails each sequence's undelivered items through its normal
// teardown, so held bytes are released and counted as undelivered.
func (self *SendBuffer) CancelDestination(destinationId Id) int {
	self.mutex.Lock()
	sequences := map[*SendSequence]bool{}
	for id, sendSequence := range self.sendSequences {
		if id.Destination.DestinationId == destinationId {
			sequences[sendSequence] = true
		}
	}
	// the contexts are cancelled after the lock is released, so a sequence
	// teardown never waits on a writer holding this buffer
	self.mutex.Unlock()
	for sendSequence := range sequences {
		sendSequence.Cancel()
	}
	return len(sequences)
}

// The dead-client policy.
//
// A destination that is still being written to is released when it has been silent for Silence while the fleet
// looks healthy, meaning other destinations are acknowledging: then the problem
// is that client, not the backend, and its held bytes are not coming back. When
// almost nothing is being acknowledged anywhere the backend or relay is the
// problem and releasing every client would tear down connections that recover
// with it, so release waits, but never past HardSilence.
type deadClientPolicy struct {
	Silence     time.Duration
	HardSilence time.Duration
	// ActiveWindow is how recently a destination must have sent or been
	// acknowledged to count as active.
	ActiveWindow time.Duration
	// AckWindow is how recently an active destination must have acknowledged to
	// count as healthy.
	AckWindow       time.Duration
	HealthyFraction float64
	// MinActive is the fewest active destinations at which a fleet-wide collapse
	// can be declared; with fewer, there is no basis to call it the backend.
	MinActive int
}

func defaultDeadClientPolicy() deadClientPolicy {
	return deadClientPolicy{
		Silence:         180 * time.Second,
		HardSilence:     600 * time.Second,
		ActiveWindow:    120 * time.Second,
		AckWindow:       60 * time.Second,
		HealthyFraction: 0.2,
		MinActive:       5,
	}
}

// Why a destination was released.
const (
	// the fleet is acknowledging, so this client is the problem
	deadClientReasonHealthy = "healthy_fleet"
	// the fleet is collapsed, but the client has been silent past the hard limit
	deadClientReasonHard = "hard_silence"
	// too few active destinations to judge the fleet, silent past the hard limit
	deadClientReasonSmall = "small_fleet"
)

type deadClientRelease struct {
	View   destinationYieldView
	Reason string
}

type deadClientDecision struct {
	Release []deadClientRelease
	// Silent counts destinations still being written to that are past Silence,
	// released or held.
	Silent         int
	FleetCollapsed bool
	Active         int
	Acking         int
}

// decideDeadClients judges the views together. A destination is only a
// candidate while we are still writing to it: silence with nothing outstanding
// is an idle client, not a gone one.
func decideDeadClients(views []destinationYieldView, policy deadClientPolicy) deadClientDecision {
	decision := deadClientDecision{}
	active := map[Id]bool{}
	acking := map[Id]bool{}
	for _, view := range views {
		recentSend := view.SinceLastSend != 0 && view.SinceLastSend <= policy.ActiveWindow
		recentAck := view.SinceLastAck != 0 && view.SinceLastAck <= policy.ActiveWindow
		if !recentSend && !recentAck {
			continue
		}
		active[view.DestinationId] = true
		if view.SinceLastAck != 0 && view.SinceLastAck <= policy.AckWindow {
			acking[view.DestinationId] = true
		}
	}
	decision.Active, decision.Acking = len(active), len(acking)
	judged := policy.MinActive <= decision.Active
	decision.FleetCollapsed = judged &&
		float64(decision.Acking) < policy.HealthyFraction*float64(decision.Active)
	silent := map[Id]bool{}
	for _, view := range views {
		writing := view.SinceLastSend != 0 && view.SinceLastSend <= policy.ActiveWindow
		if !writing || view.SilentFor < policy.Silence {
			continue
		}
		silent[view.DestinationId] = true
		switch {
		case !judged:
			// with few active destinations there is no basis to blame the client
			// rather than the platform, so only the hard limit releases
			if policy.HardSilence <= view.SilentFor {
				decision.Release = append(decision.Release, deadClientRelease{view, deadClientReasonSmall})
			}
		case decision.FleetCollapsed:
			if policy.HardSilence <= view.SilentFor {
				decision.Release = append(decision.Release, deadClientRelease{view, deadClientReasonHard})
			}
		default:
			decision.Release = append(decision.Release, deadClientRelease{view, deadClientReasonHealthy})
		}
	}
	decision.Silent = len(silent)
	return decision
}

// recoveredSilenceBounds are the upper bounds of the recovered-silence
// histogram; the last bucket is everything longer.
var recoveredSilenceBounds = []time.Duration{
	10 * time.Second, 30 * time.Second, 60 * time.Second, 120 * time.Second,
	180 * time.Second, 300 * time.Second, 600 * time.Second,
}

var recoveredSilenceCounts [8]atomic.Int64

func recordRecoveredSilence(duration time.Duration) {
	for i, bound := range recoveredSilenceBounds {
		if duration <= bound {
			recoveredSilenceCounts[i].Add(1)
			return
		}
	}
	recoveredSilenceCounts[len(recoveredSilenceBounds)].Add(1)
}

// RecoveredSilenceHistogram is the count of silences that ended in an
// acknowledgement, per bucket (cumulative, Prometheus style), with the bucket
// upper bounds in seconds and +Inf last.
// These buckets are available for applications to collect in-process.
func RecoveredSilenceHistogram() (boundsSeconds []float64, cumulative []int64) {
	total := int64(0)
	for i := range recoveredSilenceCounts {
		total += recoveredSilenceCounts[i].Load()
		cumulative = append(cumulative, total)
		if i < len(recoveredSilenceBounds) {
			boundsSeconds = append(boundsSeconds, recoveredSilenceBounds[i].Seconds())
		}
	}
	return boundsSeconds, cumulative
}

// returnAfterReleaseBounds are the upper bounds of the histogram of how long a
// released destination took to acknowledge again; the last bucket is everything
// longer. One histogram for enforce, one for shadow.
var returnAfterReleaseBounds = []time.Duration{
	30 * time.Second, time.Minute, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute, 30 * time.Minute,
}

var returnAfterReleaseCounts [2][7]atomic.Int64

func recordReturnAfterRelease(shadow bool, duration time.Duration) {
	mode := 0
	if shadow {
		mode = 1
	}
	for i, bound := range returnAfterReleaseBounds {
		if duration <= bound {
			returnAfterReleaseCounts[mode][i].Add(1)
			return
		}
	}
	returnAfterReleaseCounts[mode][len(returnAfterReleaseBounds)].Add(1)
}

// ReturnAfterReleaseHistogram is, for enforce or shadow, how many released
// destinations acknowledged again and how long they took (cumulative buckets,
// bounds in seconds). Every count is a release that was wrong, or in shadow a
// release that would have been.
// These buckets are available for applications to collect in-process.
func ReturnAfterReleaseHistogram(shadow bool) (boundsSeconds []float64, cumulative []int64) {
	mode := 0
	if shadow {
		mode = 1
	}
	total := int64(0)
	for i := range returnAfterReleaseCounts[mode] {
		total += returnAfterReleaseCounts[mode][i].Load()
		cumulative = append(cumulative, total)
		if i < len(returnAfterReleaseBounds) {
			boundsSeconds = append(boundsSeconds, returnAfterReleaseBounds[i].Seconds())
		}
	}
	return boundsSeconds, cumulative
}
