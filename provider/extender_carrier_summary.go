package main

import (
	"fmt"
	"strings"
	"sync"
	"time"
)

// The extender role can lose and recover a carrier many times. Instead of one
// count per event, the changes of a window are written as one line.

// extenderCarrierSummaryWindow starts at the first change, so no change waits
// longer than this for its line. A window without a change writes nothing.
const extenderCarrierSummaryWindow = 5 * time.Minute

// extenderTransports are the transports of the summary, in the order written.
var extenderTransports = []string{"tcp 443", "udp 443", "udp 4053", "udp 53", "webrtc"}

// carrierSet is the set of the named transports.
func carrierSet(names ...string) map[string]bool {
	set := map[string]bool{}
	for _, name := range names {
		set[name] = true
	}
	return set
}

type extenderCarrierCounts struct {
	lost      int
	recovered int
}

// extenderCarrierSummary counts carrier losses and recoveries. A nil summary
// counts nothing.
type extenderCarrierSummary struct {
	after func(time.Duration, func()) (stop func())
	emit  func(line string)

	mu sync.Mutex
	// up holds the last known state of each transport. One that was never
	// bound and never failed has no entry.
	up     map[string]bool
	counts map[string]extenderCarrierCounts
	// window numbers the open window, so that the timer of a window that was
	// already written does nothing
	window int
	stop   func()
	closed bool
}

// newExtenderCarrierSummary returns a summary. A nil after uses the real
// timer and a nil emit writes to the important log.
func newExtenderCarrierSummary(after func(time.Duration, func()) func(), emit func(string)) *extenderCarrierSummary {
	if after == nil {
		after = func(d time.Duration, f func()) func() {
			timer := time.AfterFunc(d, f)
			return func() { timer.Stop() }
		}
	}
	if emit == nil {
		emit = func(line string) { importantLogf("%s", line) }
	}
	return &extenderCarrierSummary{
		after:  after,
		emit:   emit,
		up:     map[string]bool{},
		counts: map[string]extenderCarrierCounts{},
	}
}

// observe takes one reading of the carriers: the ones bound now, and the ones
// that failed to bind. ok is false when the reading says nothing. read runs
// under the summary's lock, so an older reading cannot be applied after a
// newer one.
func (s *extenderCarrierSummary) observe(read func() (up map[string]bool, failed map[string]bool, ok bool)) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	up, failed, ok := read()
	if !ok {
		return
	}
	changed := false
	for _, name := range extenderTransports {
		wasUp, known := s.up[name]
		count := s.counts[name]
		switch {
		case up[name]:
			s.up[name] = true
			if !known || wasUp {
				continue
			}
			count.recovered += 1
		case known && wasUp:
			s.up[name] = false
			count.lost += 1
		default:
			if failed[name] {
				s.up[name] = false
			}
			continue
		}
		s.counts[name] = count
		changed = true
	}
	if changed && s.stop == nil {
		window := s.window
		s.stop = s.after(extenderCarrierSummaryWindow, func() { s.expire(window) })
	}
}

// forget drops the known states, for a role that was stopped on purpose. The
// counts of the open window stay.
func (s *extenderCarrierSummary) forget() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.up)
}

func (s *extenderCarrierSummary) expire(window int) {
	s.mu.Lock()
	if s.closed || window != s.window {
		s.mu.Unlock()
		return
	}
	line := s.takeLocked()
	s.mu.Unlock()
	s.write(line)
}

// flush writes the pending counts now.
func (s *extenderCarrierSummary) flush() {
	if s == nil {
		return
	}
	s.mu.Lock()
	line := s.takeLocked()
	s.mu.Unlock()
	s.write(line)
}

// close writes the pending counts and ignores what comes later, which is the
// teardown of the carriers.
func (s *extenderCarrierSummary) close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.closed = true
	line := s.takeLocked()
	s.mu.Unlock()
	s.write(line)
}

func (s *extenderCarrierSummary) write(line string) {
	if line != "" {
		s.emit(line)
	}
}

// takeLocked ends the open window and returns its line, empty without one.
func (s *extenderCarrierSummary) takeLocked() string {
	if s.stop != nil {
		s.stop()
		s.stop = nil
	}
	s.window += 1
	parts := []string{}
	mark := "🌉✅"
	for _, name := range extenderTransports {
		count, ok := s.counts[name]
		if !ok {
			continue
		}
		part := fmt.Sprintf("%s lost %d, recovered %d", name, count.lost, count.recovered)
		if up, known := s.up[name]; known {
			if up {
				part += " (up now)"
			} else {
				part += " (down now)"
				mark = "🌉⚠️"
			}
		}
		parts = append(parts, part)
	}
	clear(s.counts)
	if len(parts) == 0 {
		return ""
	}
	return fmt.Sprintf("%s [extender] carrier changes in the last 5 minutes: %s.\n", mark, strings.Join(parts, "; "))
}
