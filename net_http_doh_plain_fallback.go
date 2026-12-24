package connect

import (
	"sync/atomic"
	"time"
)

// This many names resolved by plain DNS with no DoH response between them is
// DoH that keeps failing.
const dohPlainFallbackWarnStreak = 5

var (
	dohPlainFallbackTotal  atomic.Int64
	dohPlainFallbackStreak atomic.Int64
	dohPlainFallbackWarn   = newLogThrottle(10 * time.Minute)
)

// GetDohPlainDnsFallbackTotal counts the lookups that plain DNS answered
// because secure DNS could not.
func GetDohPlainDnsFallbackTotal() uint64 {
	return uint64(max(dohPlainFallbackTotal.Load(), 0))
}

func recordDohPlainFallback(log Logger) {
	dohPlainFallbackTotal.Add(1)
	if dohPlainFallbackStreak.Add(1) < dohPlainFallbackWarnStreak {
		return
	}
	if ok, _ := dohPlainFallbackWarn.Allow(time.Now()); ok {
		log.Warningf("[doh]secure DNS keeps failing: %d names in a row were resolved by plain DNS, which the network can read and change. See dns-servers in 'urnet-tools set help'.", dohPlainFallbackStreak.Load())
	}
}

func recordDohResponse() {
	dohPlainFallbackStreak.Store(0)
}
