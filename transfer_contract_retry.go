// Pacing for contract requests that the platform did not grant.
//
// A platform deploy reconnects every device at once, so thousands of send
// sequences ask for contracts in the same second and are refused in the same
// second. Two things turned that into waves:
//
//   - every refused sequence asked again on the same fixed schedule, so each
//     retry arrived as one burst. The wait is now drawn around each interval
//     (jitterContractRetryWait).
//   - a 429 counted as a backend failure. Three of them tripped the
//     process-wide degraded-backend gate, which held every sequence, and the
//     next success released them all into the same rate limit. A rate limit
//     now holds only the client that was refused (noteCreateContractRateLimited)
//     and leaves the gate alone.
package connect

import (
	"errors"
	mathrand "math/rand/v2"
	"net/http"
	"strings"
	"time"
)

// oobRateLimitThrottle rate-limits `[contract]oob rate limited`, which every
// client of a proxy fleet can hit in the same second.
var oobRateLimitThrottle = newLogThrottle(time.Minute)

// Uniform in [interval*(1-fraction/2), interval*(1+fraction/2)), so the mean
// wait is the interval: jitter spreads waits without adding requests. `random`
// draws from [0, n) and nil uses math/rand. A nonpositive fraction or interval
// returns the interval, and a fraction above 1 is 1.
func jitterContractRetryWait(interval time.Duration, fraction float64, random func(n int64) int64) time.Duration {
	if interval <= 0 || fraction <= 0 {
		return interval
	}
	spread := time.Duration(float64(interval) * min(fraction, 1.0))
	if spread <= 0 {
		return interval
	}
	if random == nil {
		random = mathrand.Int64N
	}
	// clamp a test source to the documented range
	offset := time.Duration(max(0, min(int64(spread)-1, random(int64(spread)))))
	return interval - spread/2 + offset
}

// The contract retry interval while the backend is degraded is capped at the
// base retry interval, so a sequence checks for recovery at the base cadence
// instead of waiting out the 30 s degraded interval. The cap applies to the
// interval before any jitter is drawn: capping the jittered wait pinned every
// draw past the cap to the same instant, and the sequences retried together.
func capContractRetryInterval(interval time.Duration, base time.Duration, degraded bool) time.Duration {
	if degraded && base > 0 {
		return min(interval, base)
	}
	return interval
}

// Whether a failed control round trip is the platform's rate limit rather than
// an outage. A typed status other than 429 is never a rate limit, and a bare
// "429" in text is not matched: it is as likely a port or a count.
func controlRateLimited(err error) bool {
	if err == nil {
		return false
	}
	var statusErr *HttpStatusError
	if errors.As(err, &statusErr) {
		return statusErr.StatusCode == http.StatusTooManyRequests
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "too many requests") ||
		strings.Contains(message, "rate limit")
}

// The unjittered hold after `count` consecutive rate limits: `minimum`,
// doubling per rate limit, capped at `maximum`.
func createContractRateLimitBackoff(count int, minimum time.Duration, maximum time.Duration) time.Duration {
	if count <= 0 || minimum <= 0 {
		return 0
	}
	maximum = max(minimum, maximum)
	backoff := minimum
	// bounded: the count keeps climbing while the platform keeps refusing
	for i := 1; i < count && backoff < maximum; i += 1 {
		backoff *= 2
	}
	return min(backoff, maximum)
}

// The wait after `current` in a sequence's contract retry schedule. A
// nonpositive maximum keeps the interval fixed.
func nextCreateContractRetryInterval(current time.Duration, maximum time.Duration) time.Duration {
	if maximum <= 0 || maximum <= current {
		return current
	}
	if current <= 0 || maximum/2 < current {
		return maximum
	}
	return 2 * current
}

// Admits one contract request. False while unretired close reports or a
// rate-limit hold stop requests. The returned hold count identifies the round
// the request was sent in, for noteCreateContractRateLimited.
func (self *ContractManager) admitCreateContract(now time.Time) (holdCount uint64, ok bool) {
	if self.closeReportRequestHeld() {
		return 0, false
	}
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if now.Before(self.createContractRateLimitHoldUntil) {
		self.localStats.CreateContractRateLimitDropCount += 1
		return 0, false
	}
	return self.createContractRateLimitHolds, true
}

// How many rate-limit holds have begun.
func (self *ContractManager) createContractRateLimitHoldCount() uint64 {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return self.createContractRateLimitHolds
}

// Records a request refused as a rate limit and holds this client's requests
// for the next step of the backoff. A refusal of a request sent before the
// current or last hold began is ignored: nothing is admitted during a hold, so
// that request belongs to the round the hold already answers. A refusal more
// than the longest step after the last hold ended starts the backoff over.
// Returns the hold this refusal started, 0 when it started none.
func (self *ContractManager) noteCreateContractRateLimited(sentHoldCount uint64, now time.Time) time.Duration {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	holdEnd := self.createContractRateLimitHoldUntil
	if now.Before(holdEnd) || sentHoldCount != self.createContractRateLimitHolds {
		return 0
	}
	minimum := self.settings.CreateContractRateLimitBackoffMin
	maximum := self.settings.CreateContractRateLimitBackoffMax
	if !holdEnd.IsZero() && max(minimum, maximum) < now.Sub(holdEnd) {
		self.createContractRateLimitStreak = 0
	}
	self.createContractRateLimitStreak += 1
	hold := jitterContractRetryWait(
		createContractRateLimitBackoff(self.createContractRateLimitStreak, minimum, maximum),
		self.settings.CreateContractRateLimitJitter,
		nil,
	)
	if hold <= 0 {
		return 0
	}
	self.createContractRateLimitHolds += 1
	self.createContractRateLimitHoldUntil = now.Add(hold)
	self.localStats.CreateContractRateLimitHoldCount += 1
	return hold
}

// A completed request ends the rate-limit streak. A hold already running is
// kept: the request that completed was sent before the refusal.
func (self *ContractManager) noteCreateContractCompleted() {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	self.createContractRateLimitStreak = 0
}
