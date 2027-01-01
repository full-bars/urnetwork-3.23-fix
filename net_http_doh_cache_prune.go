package connect

// Drops a DohCache's expired answers while nothing is stored. A store prunes
// the cache (DohCache.storeLocked), but an idle cache may never store again,
// and each answer it keeps holds its memory. One timer per cache goes by the
// answers' own expiry: it is armed while the cache keeps an answer, never later
// than the first moment one is due (DohResult.pruneTime), and stopped when the
// cache is closed. A timer rather than a goroutine, so a cache that waits holds
// no stack, and one with no answer never wakes.
//
// Close releases it (releasableTimer): the runtime can keep a stopped timer for
// the time to live of an answer, and this one's function reaches the cache.

import (
	"time"
)

// Keeps r as the answer of q, evicting what is due and what the size bound has
// no room for first. An answer that replaces q's takes its place.
func (self *DohCache) storeLocked(q DohKey, r *DohResult, now time.Time) {
	// first, so that a replacement evicts no other answer
	delete(self.queryResultExpiration, q)
	self.pruneCacheLocked(now, 1)
	self.queryResultExpiration[q] = r
	self.armPruneLocked(r.pruneTime(self.settings.MissExpiration))
}

// Has pruneTimer fire no later than pruneTime, when an answer the cache now
// keeps is due. Every kept answer passes here, and one that leaves early only
// leaves the timer early, so the timer is never late for any. A closed cache
// arms none.
func (self *DohCache) armPruneLocked(pruneTime time.Time) {
	if self.lifecycleCtx != nil && self.lifecycleCtx.Err() != nil {
		return
	}
	if !self.pruneTimerTime.IsZero() && !pruneTime.Before(self.pruneTimerTime) {
		return
	}
	self.pruneTimerTime = pruneTime
	// a moment already past fires at once
	timeout := time.Until(pruneTime)
	if self.pruneTimer == nil {
		self.pruneTimer = newReleasableTimer(timeout, self.pruneExpired)
	} else {
		self.pruneTimer.Reset(timeout)
	}
}

// A firing that already waits on the lock finds the cache as it is then.
func (self *DohCache) stopPruneLocked() {
	if self.pruneTimer != nil {
		self.pruneTimer.Stop()
	}
	self.pruneTimerTime = time.Time{}
}

// Stops the timer for good and has it let go of the cache.
func (self *DohCache) closePruneLocked() {
	self.stopPruneLocked()
	if self.pruneTimer != nil {
		self.pruneTimer.Release()
	}
}

// Drops the answers that are due and arms pruneTimer for the first of the
// rest. The prune keeps only answers due after its now, so every firing is
// followed by one at a later moment or by none: at most one for each answer
// stored.
func (self *DohCache) pruneExpired() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	self.stopPruneLocked()
	self.pruneCacheLocked(time.Now(), 0)
	for _, result := range self.queryResultExpiration {
		self.armPruneLocked(result.pruneTime(self.settings.MissExpiration))
	}
}

// The first moment the answer is neither Valid, for the cache's
// missExpiration, nor staleUsable, when the cache drops it: the later of the
// first moments it is not the one and not the other, neither of which it
// becomes again. The zero time for an answer that is never either.
func (self *DohResult) pruneTime(missExpiration time.Duration) time.Time {
	// Valid includes the moment of expiration, staleUsable excludes its bound
	var invalidTime time.Time
	var unusableTime time.Time
	if len(self.AddrExpirations) == 0 {
		if self.Miss {
			invalidTime = self.Time.Add(missExpiration + time.Nanosecond)
		}
	} else {
		var earliest time.Time
		for _, expireTime := range self.AddrExpirations {
			if earliest.IsZero() || expireTime.Before(earliest) {
				earliest = expireTime
			}
		}
		invalidTime = earliest.Add(time.Nanosecond)
		unusableTime = self.Time.Add(dohStaleServeBound)
	}
	// neither outlasts HardExpiration
	if hard := self.HardExpiration; !hard.IsZero() {
		if hard.Before(invalidTime) {
			invalidTime = hard
		}
		if hard.Before(unusableTime) {
			unusableTime = hard
		}
	}
	if invalidTime.Before(unusableTime) {
		return unusableTime
	}
	return invalidTime
}
