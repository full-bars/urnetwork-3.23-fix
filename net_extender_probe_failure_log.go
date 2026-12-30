package connect

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

// The attestation runner's probe failures are counted and written as one
// summary. A provider fleet runs a runner per proxy slot, so one line per
// failed probe is hundreds a minute.

const extenderProbeFailureLogInterval = 5 * time.Minute

var errExtenderNoCarrier = errors.New("no carrier to probe")

// Shared by every runner of the process.
var extenderProbeFailures = &extenderProbeFailureLog{}

type extenderProbeFailureLog struct {
	lock sync.Mutex
	// by reason, since the last line
	counts map[string]int
	// the earliest time of the next line, zero before the first failure
	nextTime time.Time
}

// Counts a failure and writes the summary when one is due. An empty reason
// counts nothing and only writes what is due. The first failure of the process
// is written at once.
func (self *extenderProbeFailureLog) note(log Logger, now time.Time, reason string) {
	self.lock.Lock()
	defer self.lock.Unlock()
	if reason != "" {
		if self.nextTime.IsZero() {
			self.nextTime = now.Add(extenderProbeFailureLogInterval)
			log.Infof("🌉 [extender]attestation probe not completed: %s. It is tried again later (nothing to do). More are summarized every %s\n", reason, extenderProbeFailureLogInterval)
			return
		}
		if self.counts == nil {
			self.counts = map[string]int{}
		}
		self.counts[reason] += 1
	}
	if len(self.counts) == 0 || now.Before(self.nextTime) {
		return
	}
	parts := []string{}
	for _, key := range slices.Sorted(maps.Keys(self.counts)) {
		parts = append(parts, fmt.Sprintf("%s=%d", key, self.counts[key]))
	}
	log.Infof("🌉 [extender]attestation probes not completed since the last summary: %s. They are tried again later (nothing to do)\n", strings.Join(parts, ", "))
	clear(self.counts)
	self.nextTime = now.Add(extenderProbeFailureLogInterval)
}

// The cause class of a failed probe. It is a fixed text or a Go type name, never
// the error's own text, which can hold an address. The raw numbers are the
// winsock codes, which windows returns in place of the syscall names.
func extenderProbeFailureReason(err error) string {
	is := func(targets ...error) bool {
		return slices.ContainsFunc(targets, func(target error) bool {
			return errors.Is(err, target)
		})
	}
	var limitedErr *ExtenderLimitedError
	var timeoutErr interface{ Timeout() bool }
	switch {
	case errors.As(err, &limitedErr):
		return "rate limited"
	case is(errExtenderNoCarrier):
		return "no usable carrier"
	case is(syscall.ENETUNREACH, syscall.Errno(10051)):
		return "network unreachable"
	case is(syscall.EHOSTUNREACH, syscall.Errno(10065)):
		return "host unreachable"
	case is(syscall.ECONNREFUSED, syscall.Errno(10061)):
		return "refused"
	case is(syscall.ECONNRESET, syscall.Errno(10054)):
		return "reset"
	case is(syscall.EADDRNOTAVAIL, syscall.Errno(10049)):
		return "address not available"
	case is(context.DeadlineExceeded, syscall.ETIMEDOUT, syscall.Errno(10060)),
		errors.As(err, &timeoutErr) && timeoutErr.Timeout():
		return "timeout"
	case is(io.EOF, io.ErrUnexpectedEOF):
		return "closed"
	}
	for errors.Unwrap(err) != nil {
		err = errors.Unwrap(err)
	}
	return fmt.Sprintf("other (%T)", err)
}
