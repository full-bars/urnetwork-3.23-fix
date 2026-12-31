package main

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

type testOfflineNotice struct {
	*offlineNotice
	now   time.Time
	facts offlineFacts
	lines []string
}

func newTestOfflineNotice() *testOfflineNotice {
	n := &testOfflineNotice{now: time.Unix(1_800_000_000, 0)}
	n.offlineNotice = &offlineNotice{
		now:    func() time.Time { return n.now },
		facts:  func() offlineFacts { return n.facts },
		direct: func() bool { return true },
		log:    func(format string, args ...any) { n.lines = append(n.lines, fmt.Sprintf(format, args...)) },
	}
	return n
}

// The log gets the notice once for an outage, not on every retry.
func TestOfflineNoticeOncePerOutage(t *testing.T) {
	n := newTestOfflineNotice()
	n.observe(false)
	n.now = n.now.Add(offlineNoticeAfter - time.Second)
	n.observe(false)
	if len(n.lines) != 0 || n.report() != nil {
		t.Fatalf("early: %v", n.lines)
	}
	// a connection starts the count again
	n.observe(true)
	n.observe(false)
	n.now = n.now.Add(offlineNoticeAfter)
	n.observe(false)
	first := len(n.lines)
	if first == 0 || n.report() == nil {
		t.Fatal("no notice")
	}
	for range 50 {
		n.now = n.now.Add(time.Hour)
		n.observe(false)
		n.failedAttempt(false)
	}
	if len(n.lines) != first {
		t.Fatalf("repeated: %v", n.lines[first:])
	}
	n.observe(true)
	n.observe(true)
	if len(n.lines) != first+1 || n.report() != nil {
		t.Fatalf("after the connection: %v", n.lines[first:])
	}
	// a new outage is told again
	n.observe(false)
	n.now = n.now.Add(offlineNoticeAfter)
	n.observe(false)
	if len(n.lines) != 2*first+1 {
		t.Fatal("the next outage was not told")
	}
}

// A node that never signs in is told after a few sign-ins, before the timer.
func TestOfflineNoticeAfterFailedSignIns(t *testing.T) {
	n := newTestOfflineNotice()
	for i := range offlineNoticeSignIns {
		if n.report() != nil {
			t.Fatalf("told after %d sign-ins", i)
		}
		n.failedAttempt(false)
	}
	report := n.report()
	if report == nil || !strings.Contains(report.Problem, "Sign-in") {
		t.Fatalf("report %+v", report)
	}
	n.signedIn()
	if report := n.report(); !strings.Contains(report.Problem, "carries traffic") {
		t.Fatalf("report %+v", report)
	}
	n.direct = func() bool { return false }
	if n.report() != nil {
		t.Fatal("reported with no direct slot")
	}
}

// Every step says what it reveals, a step in force is not offered, and nothing
// names the region that is set.
func TestOfflineNoticeSteps(t *testing.T) {
	keys := map[string]string{
		"check":    "check your internet",
		"off":      "connection-region off",
		"region":   "set connection-region",
		"resolver": "set dns-servers",
		"recovery": "set connection-recovery on",
		"seed":     "set extender-seed-mirrors",
	}
	for _, test := range []struct {
		facts     offlineFacts
		dnsFailed bool
		problem   string
		want      []string
	}{
		{offlineFacts{}, false, "Sign-in", []string{"check", "region", "resolver", "recovery", "seed"}},
		{offlineFacts{regionSet: true, onlineProxies: 1}, true, "encrypted DNS", []string{"check", "resolver", "off", "recovery", "seed"}},
		{offlineFacts{regionSet: true, recoveryOn: true, noRelays: true}, false, "Sign-in", []string{"check", "seed"}},
		{offlineFacts{regionSet: true, recoveryOn: true}, false, "may be down", []string{"check"}},
		{offlineFacts{regionSet: true, recoveryOn: true, mirrorsSet: true}, false, "Sign-in", []string{"check"}},
	} {
		n := newTestOfflineNotice()
		n.facts = test.facts
		n.dnsFailed = test.dnsFailed
		n.observe(false)
		n.now = n.now.Add(offlineNoticeAfter)
		n.observe(false)
		report := n.report()
		if !strings.Contains(report.Problem, test.problem) || len(report.Steps) != len(test.want) {
			t.Errorf("%+v: %+v", test.facts, report)
			continue
		}
		for i, step := range report.Steps {
			if !strings.Contains(step.Do, keys[test.want[i]]) || step.Reveals == "" {
				t.Errorf("%+v: step %d %+v", test.facts, i, step)
			}
		}
		// the log carries the same text
		log := strings.Join(n.lines, "")
		for _, step := range report.Steps {
			if !strings.Contains(log, step.Do) || !strings.Contains(log, step.Reveals) {
				t.Errorf("the log misses %+v", step)
			}
		}
	}
}
