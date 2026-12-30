package main

import (
	"testing"
	"time"
)

// summaryHarness drives a carrier summary with a hand-fired timer.
type summaryHarness struct {
	summary *extenderCarrierSummary
	delays  []time.Duration
	timers  []func()
	lines   []string
}

func newSummaryHarness() *summaryHarness {
	h := &summaryHarness{}
	h.summary = newExtenderCarrierSummary(
		func(d time.Duration, f func()) func() {
			h.delays = append(h.delays, d)
			h.timers = append(h.timers, f)
			return func() {}
		},
		func(line string) { h.lines = append(h.lines, line) },
	)
	return h
}

func (h *summaryHarness) see(up []string, failed ...string) {
	h.summary.observe(func() (map[string]bool, map[string]bool, bool) {
		return carrierSet(up...), carrierSet(failed...), true
	})
}

func (h *summaryHarness) wantLines(t *testing.T, want ...string) {
	t.Helper()
	if len(h.lines) != len(want) {
		t.Fatalf("lines = %q, want %q", h.lines, want)
	}
	for i := range want {
		if h.lines[i] != want[i] {
			t.Fatalf("line %d = %q, want %q", i, h.lines[i], want[i])
		}
	}
}

func TestExtenderCarrierSummaryIsSilentWithoutChanges(t *testing.T) {
	h := newSummaryHarness()
	h.see([]string{"tcp 443", "udp 443"}, "udp 53")
	h.see([]string{"tcp 443", "udp 443"}, "udp 53")
	h.summary.close()
	if len(h.timers) != 0 {
		t.Fatalf("armed %d timers without a change", len(h.timers))
	}
	h.wantLines(t)
}

func TestExtenderCarrierSummaryWritesOneLinePerWindow(t *testing.T) {
	h := newSummaryHarness()
	all := []string{"tcp 443", "udp 443", "udp 4053", "udp 53", "webrtc"}
	h.see(all)
	h.see([]string{"udp 443", "udp 4053", "udp 53", "webrtc"})
	h.see(all)
	h.see([]string{"udp 443", "udp 4053", "udp 53", "webrtc"})
	h.see([]string{"tcp 443", "udp 443", "udp 4053", "webrtc"})
	if len(h.timers) != 1 || h.delays[0] != 5*time.Minute {
		t.Fatalf("timers = %v, want one of 5m", h.delays)
	}
	h.wantLines(t)
	h.timers[0]()
	first := "🌉⚠️ [extender] carrier changes in the last 5 minutes: tcp 443 lost 2, recovered 2 (up now); udp 53 lost 1, recovered 0 (down now).\n"
	h.wantLines(t, first)
	h.see(all)
	if len(h.timers) != 2 {
		t.Fatalf("timers = %d, want a new window", len(h.timers))
	}
	h.timers[1]()
	h.wantLines(t, first, "🌉✅ [extender] carrier changes in the last 5 minutes: udp 53 lost 0, recovered 1 (up now).\n")
}

// A carrier that failed at start and binds later is a recovery. One that was
// not tried yet is not.
func TestExtenderCarrierSummaryCountsRecoveryFromAFailedStart(t *testing.T) {
	h := newSummaryHarness()
	h.see(nil, "tcp 443")
	h.see([]string{"tcp 443", "udp 443"})
	h.summary.flush()
	h.wantLines(t, "🌉✅ [extender] carrier changes in the last 5 minutes: tcp 443 lost 0, recovered 1 (up now).\n")
}

func TestExtenderCarrierSummaryFlushEndsTheWindow(t *testing.T) {
	h := newSummaryHarness()
	h.see([]string{"webrtc"})
	h.see(nil)
	h.summary.flush()
	line := "🌉⚠️ [extender] carrier changes in the last 5 minutes: webrtc lost 1, recovered 0 (down now).\n"
	h.wantLines(t, line)
	h.see([]string{"webrtc"})
	h.timers[0]() // the flushed window's timer must not cut the next one short
	h.wantLines(t, line)
}

func TestExtenderCarrierSummaryCloseFlushesAndStops(t *testing.T) {
	h := newSummaryHarness()
	h.see([]string{"tcp 443"})
	h.see(nil)
	h.summary.close()
	h.see([]string{"tcp 443"})
	h.see(nil)
	h.summary.close()
	h.timers[0]()
	if len(h.timers) != 1 {
		t.Fatalf("timers = %d after close", len(h.timers))
	}
	h.wantLines(t, "🌉⚠️ [extender] carrier changes in the last 5 minutes: tcp 443 lost 1, recovered 0 (down now).\n")
}

// A role that was turned off on purpose lost nothing.
func TestExtenderCarrierSummaryForgetCountsNothing(t *testing.T) {
	h := newSummaryHarness()
	h.see([]string{"tcp 443"})
	h.summary.forget()
	h.see(nil)
	h.see([]string{"tcp 443"})
	h.summary.close()
	h.wantLines(t)
}
