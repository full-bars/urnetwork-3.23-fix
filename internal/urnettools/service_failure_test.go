package urnettools

import (
	"errors"
	"strings"
	"testing"

	"github.com/urnetwork/connect/internal/tui"
)

func TestExplainServiceState(t *testing.T) {
	failed := func(result string, status int) serviceState {
		return serviceState{Load: "loaded", Active: "failed", Sub: "failed", Result: result, ExitStatus: status}
	}
	restarting := serviceState{Load: "loaded", Active: "activating", Sub: "auto-restart", Result: "exit-code", ExitStatus: 1}
	cases := []struct {
		name          string
		state         serviceState
		missing       bool
		what, notWhat string
		next          string
	}{
		{"exec", failed("exit-code", 203), false, "can't run on this machine (203/EXEC)", "missing", "installer"},
		{"file missing", failed("exit-code", 203), true, "file is missing: /x/urnetwork", "", "installer"},
		// a MemoryMax limit gives oom-kill too, with free memory on the host
		{"oom", failed("oom-kill", 9), false, "The provider ran out of memory", "system", "free -h`, and any MemoryMax limit"},
		// a SIGKILL is not proof of memory pressure
		{"sigkill", failed("signal", 9), false, "SIGKILL", "memory", "JOURNAL"},
		{"segfault", failed("core-dump", 11), false, "crashed (signal 11, SIGSEGV)", "", "JOURNAL"},
		{"other signal", failed("signal", 15), false, "stopped by signal 15", "", "JOURNAL"},
		{"start limit", failed("start-limit-hit", 1), false, "too many times", "", "RESET"},
		{"user", failed("exit-code", 217), false, "217/USER", "", "JOURNAL"},
		{"namespace", failed("exit-code", 226), false, "226/NAMESPACE", "", "JOURNAL"},
		{"timeout", failed("timeout", 0), false, "too long", "", "JOURNAL"},
		{"raw code", failed("exit-code", 42), false, "exit code 42", "", "JOURNAL"},
		{"raw result", failed("something-new", 7), false, "systemd result something-new, status 7", "", "JOURNAL"},
		{"not installed", serviceState{Load: "not-found", Active: "inactive"}, false, "not installed", "", "installer"},
		{"restarting", restarting, false, "systemd is trying again", "", "JOURNAL"},
	}
	for _, c := range cases {
		f, ok := explainServiceState(c.state, "u.service", "/x/urnetwork", c.missing, "RESET", "JOURNAL")
		if !ok {
			t.Errorf("%s: no message", c.name)
			continue
		}
		if !strings.Contains(f.What, c.what) || !strings.Contains(f.Next, c.next) {
			t.Errorf("%s: got %q / %q", c.name, f.What, f.Next)
		}
		if c.notWhat != "" && strings.Contains(f.What, c.notWhat) {
			t.Errorf("%s: guessed %q in %q", c.name, c.notWhat, f.What)
		}
	}
	for name, st := range map[string]serviceState{
		"running":          {Load: "loaded", Active: "active", Sub: "running", Result: "success"},
		"stopped":          {Load: "loaded", Active: "inactive", Sub: "dead", Result: "success"},
		"clean restarting": {Load: "loaded", Active: "activating", Sub: "auto-restart", Result: "success"},
		"nothing reported": {},
		// a deleted unit file leaves the running service as it was
		"active, not found": {Load: "not-found", Active: "active", Sub: "running"},
	} {
		if f, ok := explainServiceState(st, "u.service", "", false, "RESET", "JOURNAL"); ok {
			t.Errorf("%s: unexpected message %q", name, f.What)
		}
	}
}

// A user unit with no known account cannot be asked about: the system manager
// would answer "not found" for it.
func TestServiceFailureSkipsUserUnitWithoutAccount(t *testing.T) {
	isUserUnitCacheMu.Lock()
	isUserUnitCache["noaccount.service"] = true
	isUserUnitCacheMu.Unlock()
	if out, err := serviceShowFn(Provider{Unit: "noaccount.service"}); err == nil {
		t.Fatalf("asked the system manager: %q", out)
	} else if !errors.Is(err, errNoUnitAccount) {
		t.Fatalf("err = %v", err)
	}
}

type failedServiceSource struct{ asked *int }

func (failedServiceSource) Fetch(Provider) (*NodeSnapshot, error) {
	return nil, errors.New("connection refused")
}

func (s failedServiceSource) ServiceFailure(Provider) (serviceFailure, bool) {
	*s.asked++
	return serviceFailure{"The provider file can't run.", "run the installer again."}, true
}

func TestTopShowsTheServiceFailureInEventsOnce(t *testing.T) {
	m := newTopModel(topProviders(1), 0, topDefaultInterval, tui.DefaultTheme(), nil)
	asked := 0
	src := failedServiceSource{&asked}
	count := func(text string) (n int) {
		for _, e := range m.events {
			if strings.Contains(e.Text, text) {
				n++
			}
		}
		return n
	}
	for i := 0; i < 3; i++ {
		res := fetchTopSnapshot(src, m.providers[0])
		m.apply(m.gen, res.snap, res.err)
		m.applyServiceFailure(m.gen, res.failure)
	}
	if asked != 3 || count("can't run") != 1 || count("next: run the installer") != 1 {
		t.Fatalf("asked %d, events %+v", asked, m.events)
	}
	// the reason reads above its next step, newest first
	sorted := m.sortedEvents()
	if !strings.Contains(sorted[0].Text, "can't run") {
		t.Fatalf("order: %+v", sorted)
	}
	// after the provider has answered, the same failure is news again
	m.apply(m.gen, &NodeSnapshot{State: "idle"}, nil)
	res := fetchTopSnapshot(src, m.providers[0])
	m.apply(m.gen, res.snap, res.err)
	m.applyServiceFailure(m.gen, res.failure)
	if count("can't run") != 2 {
		t.Fatalf("second outage: %+v", m.events)
	}
	// a reply for a provider no longer selected is dropped
	m.applyServiceFailure(m.gen+1, &serviceFailure{"other", "other"})
	if count("other") != 0 {
		t.Fatalf("stale reply shown: %+v", m.events)
	}
}
