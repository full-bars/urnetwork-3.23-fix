package main

import "time"

// jwtLockRetryInterval is the longest wait between lock attempts. A retry
// wait is capped to what is left of the deadline.
const jwtLockRetryInterval = 10 * time.Millisecond

// jwtLockRetryWait reports how long a lock retry should spend waiting and
// whether another attempt can start inside the shared deadline. The wait never
// runs past what is left of the deadline. retry is false when the budget is
// spent or too short for another attempt, so the caller reports a timeout
// instead of trying the lock after the deadline.
func jwtLockRetryWait(deadline, now time.Time, max time.Duration) (wait time.Duration, retry bool) {
	remaining := deadline.Sub(now)
	if remaining <= 0 {
		return 0, false
	}
	if remaining <= max {
		// Waiting the rest of the budget leaves no time for another
		// attempt: the caller sleeps it out and then reports the timeout.
		return remaining, false
	}
	return max, true
}
