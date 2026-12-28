package connect

import (
	"net/http"
	"sync"
	"time"
)

// What the loops of one extender host do after the operator refuses the token
// they post with (EXTENDER.md G3).
//
// An extender posts to the operator under its client's token from several loops:
// the activation, the ping reports, the camouflage report, and the measurement
// certificate and reports. When its network removes the client, every one of
// those posts is answered 401, and no wait changes that: a removed client does not
// come back, its host signs in again as a new client, with a new token. A loop that
// retries on its own backoff therefore posts for as long as the process runs, and
// the ping reporter's was thirty seconds.
//
// So a refused token is not posted with again. The refusal is of that token alone:
// the first look that reads another one posts it, with nothing to clear.
//
// One loop's refusal is every loop's: a host gives them all one
// ExtenderTokenRefusal. A loop given none keeps its own.
//
// It is safe for concurrent use. It reads no clock; the caller passes its own.

// How long a refused token goes unposted while it is still the host's. No wait makes
// the operator take a removed client's token, so this only bounds a refusal the
// operator got wrong, such as a deploy whose hosts do not all hold the signing key
// yet: a host whose token never changes, as connectctl's, comes back from one within
// the day without being restarted. It is the time every other refusal that no wait
// changes is held for (ExtenderActivator.activate).
const ExtenderTokenRefusalTimeout = 24 * time.Hour

// How many refused tokens are remembered. A token is renewed about twice a day,
// so more than this within a day is not expected.
const extenderTokenRefusalMaxCount = 8

// One token the operator refused.
type extenderRefusedToken struct {
	// with its monotonic reading, when the clock it came from has one
	refusedTime time.Time
	// whether the refusal was logged, so the loops of a host log it once between
	// them, and the daily retry of the same token does not log it again
	logged bool
}

type ExtenderTokenRefusal struct {
	stateLock sync.Mutex
	// by token. Each stands for its own day: an answer about an older token that
	// arrives late does not lift the refusal of a newer one
	refusals map[string]*extenderRefusedToken
	// the time of the latest refusal
	refusedTime time.Time
	// whether a logged refusal has had no accepted post since
	announced bool
	// called outside the lock after each 401 is recorded, with the token it was
	// for. A provider uses it to renew the credential at once.
	onRefused func(byJwt string)
}

func NewExtenderTokenRefusal() *ExtenderTokenRefusal {
	return &ExtenderTokenRefusal{}
}

// SetOnRefused sets the function called outside the lock after each 401 is
// recorded, with the token it carried. A provider uses it to renew the credential
// at once. Set it before the refusal is shared with any loop.
func (self *ExtenderTokenRefusal) SetOnRefused(onRefused func(byJwt string)) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.onRefused = onRefused
}

// Whether the operator refused `byJwt`, so nothing should be posted with it at `now`.
func (self *ExtenderTokenRefusal) Refused(byJwt string, now time.Time) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	refusal, ok := self.refusals[byJwt]
	if !ok {
		return false
	}
	// the wall clock, which runs while the host sleeps
	elapsedTime := now.Round(0).Sub(refusal.refusedTime.Round(0))
	if elapsedTime < 0 {
		// A look that read its clock before the refusal came, as a pass of a loop
		// does, asks under a token refused by now. The monotonic clock tells it from
		// a wall clock set back behind the refusal, which says nothing of how long
		// ago that was, so the token is tried again.
		return hasMonotonicTime(now) && hasMonotonicTime(refusal.refusedTime) && now.Before(refusal.refusedTime)
	}
	return elapsedTime < ExtenderTokenRefusalTimeout
}

// Takes what a request made with `byJwt` came to, and reports whether the operator
// refused the token.
func (self *ExtenderTokenRefusal) Observe(byJwt string, err error, now time.Time) bool {
	if byJwt == "" || !httpTokenRefused(err) {
		return false
	}
	self.stateLock.Lock()
	self.refusedTime = now
	if refusal, ok := self.refusals[byJwt]; ok {
		refusal.refusedTime = now
	} else {
		if self.refusals == nil {
			self.refusals = map[string]*extenderRefusedToken{}
		}
		if extenderTokenRefusalMaxCount <= len(self.refusals) {
			oldestJwt := ""
			var oldestTime time.Time
			for jwt, refusal := range self.refusals {
				if oldestJwt == "" || refusal.refusedTime.Before(oldestTime) {
					oldestJwt, oldestTime = jwt, refusal.refusedTime
				}
			}
			delete(self.refusals, oldestJwt)
		}
		self.refusals[byJwt] = &extenderRefusedToken{refusedTime: now}
	}
	onRefused := self.onRefused
	self.stateLock.Unlock()
	if onRefused != nil {
		onRefused(byJwt)
	}
	return true
}

// Logs a refused token once for all the loops that share this, naming the slot.
// The daily retry of the same token is not logged again.
func (self *ExtenderTokenRefusal) announceRefused(log Logger, label string, byJwt string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	refusal, ok := self.refusals[byJwt]
	if !ok || refusal.logged {
		return
	}
	refusal.logged = true
	self.announced = true
	renewal := ""
	if self.onRefused != nil {
		renewal = " The provider asks the platform to renew it when a post is refused this way."
	}
	log.Infof("🌉⚠️ [extender]%sthe platform refused this slot's login (401). Nothing is posted with it until it changes, and it is tried again once a day.%s With hot restart on (the default), a restart does not replace it until the saved login expires (about 24 h).\n", extenderLogLabel(label), renewal)
}

// Logs, once, that a post was accepted after a logged refusal. `sentTime` is when
// that post was made: an answer to one made before the refusal says nothing of it.
func (self *ExtenderTokenRefusal) announceAccepted(log Logger, label string, sentTime time.Time) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !self.announced || sentTime.Before(self.refusedTime) {
		return
	}
	self.announced = false
	// a later refusal of any token is news again
	for _, refusal := range self.refusals {
		refusal.logged = false
	}
	log.Infof("🌉✅ [extender]%sthis slot's login is accepted again. Posting has resumed.\n", extenderLogLabel(label))
}

// The slot's name ahead of a log message, empty for a host that names none.
func extenderLogLabel(label string) string {
	if label == "" {
		return ""
	}
	return label + ": "
}

// Whether the time carries a monotonic reading, which Round(0) strips.
func hasMonotonicTime(t time.Time) bool {
	return t != t.Round(0)
}

// Whether a request failed because the server refused its token: every cause of the
// failure is a 401. A 401 beside a timeout or a failed dial is not that, since the
// other attempts said nothing of the token, and a 403 refuses what was asked rather
// than who asked.
func httpTokenRefused(err error) bool {
	if err == nil {
		return false
	}
	causes := flattenHttpRequestCauses(err)
	for _, cause := range causes {
		statusError, ok := cause.err.(*HttpStatusError)
		if !ok || statusError.StatusCode != http.StatusUnauthorized {
			return false
		}
	}
	return 0 < len(causes)
}
