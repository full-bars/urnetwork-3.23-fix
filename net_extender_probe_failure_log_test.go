package connect

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

type testFailureLogger struct {
	Logger
	lock  sync.Mutex
	lines []string
}

func (self *testFailureLogger) Infof(format string, args ...any) {
	self.lock.Lock()
	defer self.lock.Unlock()
	self.lines = append(self.lines, fmt.Sprintf(format, args...))
}

// The first failure logs once. After it, at most one summary per interval, and
// the counts left when failures stop are still written.
func TestExtenderProbeFailureLogSummarizes(t *testing.T) {
	log := &testFailureLogger{}
	failureLog := &extenderProbeFailureLog{}
	start := time.Unix(1_000_000, 0)

	failureLog.note(log, start, "")
	failureLog.note(log, start, "network unreachable")
	if len(log.lines) != 1 || !strings.Contains(log.lines[0], "network unreachable") {
		t.Fatalf("first failure logged %q", log.lines)
	}

	for range 300 {
		failureLog.note(log, start.Add(time.Second), "network unreachable")
	}
	failureLog.note(log, start.Add(time.Minute), "timeout")
	failureLog.note(log, start.Add(extenderProbeFailureLogInterval-time.Nanosecond), "")
	if len(log.lines) != 1 {
		t.Fatalf("logged %d lines inside the interval", len(log.lines))
	}

	// no new failure: a step of the runner flushes
	failureLog.note(log, start.Add(extenderProbeFailureLogInterval), "")
	if len(log.lines) != 2 || !strings.Contains(log.lines[1], "network unreachable=300, timeout=1") {
		t.Fatalf("summary is %q", log.lines)
	}

	// an empty window writes nothing
	failureLog.note(log, start.Add(3*extenderProbeFailureLogInterval), "")
	if len(log.lines) != 2 {
		t.Fatalf("an empty window logged %q", log.lines[2:])
	}
}

func TestExtenderProbeFailureReason(t *testing.T) {
	dial := func(err error) error {
		return fmt.Errorf("probe: %w", &net.OpError{
			Op:   "dial",
			Net:  "tcp",
			Addr: &net.TCPAddr{IP: net.ParseIP("192.0.2.10"), Port: 443},
			Err:  os.NewSyscallError("connect", err),
		})
	}
	for _, tc := range []struct {
		err  error
		want string
	}{
		{&ExtenderLimitedError{}, "rate limited"},
		{dial(syscall.ENETUNREACH), "network unreachable"},
		{dial(syscall.Errno(10051)), "network unreachable"},
		{dial(syscall.EHOSTUNREACH), "host unreachable"},
		{dial(syscall.ECONNREFUSED), "refused"},
		{dial(syscall.Errno(10061)), "refused"},
		{dial(syscall.ECONNRESET), "reset"},
		{dial(syscall.EADDRNOTAVAIL), "address not available"},
		{dial(syscall.ETIMEDOUT), "timeout"},
		{context.DeadlineExceeded, "timeout"},
		{io.ErrUnexpectedEOF, "closed"},
		{errExtenderNoCarrier, "no usable carrier"},
		{dial(errors.New("bad 192.0.2.10")), "other (*errors.errorString)"},
	} {
		if got := extenderProbeFailureReason(tc.err); got != tc.want {
			t.Errorf("reason of %v = %q, want %q", tc.err, got, tc.want)
		}
	}
}

// The runners of one process write one summary between them: a fleet with a
// runner per proxy does not log one line each.
func TestExtenderProbeAttestationRunnersShareFailureLog(t *testing.T) {
	previous := extenderProbeFailures
	extenderProbeFailures = &extenderProbeFailureLog{}
	t.Cleanup(func() { extenderProbeFailures = previous })

	ips := []string{"192.0.2.10", "192.0.2.11", "192.0.2.12"}
	networkClient, directory, _ := newTestReportingProbeClient(t, &testLatencyProbes{}, ips...)
	clock := newTestClock()
	directory.settings.Now = clock.Now
	for i, ip := range ips {
		directory.RecordLatency(testCandidateByIp(t, directory, ip).Ip, time.Duration(10+i)*time.Millisecond, false)
	}
	log := &testFailureLogger{}
	runners := []*ExtenderProbeAttestation{}
	for range 2 {
		settings := ExtenderProbeAttestationSettingsFor(networkClient.settings)
		settings.Log = log
		settings.Now = clock.Now
		// driven step by step: the loop never runs
		settings.ProbeInterval = 0
		settings.ProbeLatency = func(context.Context, *ExtenderConfig, *ExtenderProbeAttestor) (*ExtenderLatencyProbe, error) {
			return nil, syscall.ENETUNREACH
		}
		runner := NewExtenderProbeAttestation(t.Context(), directory, nil, settings)
		t.Cleanup(runner.Close)
		attestor, _ := newTestProbeAttestor(t)
		runner.Add(attestor, newTestPingReporter(t, newTestPingPosts(), nil))
		runners = append(runners, runner)
	}

	for _, runner := range runners {
		for range ips {
			if probed, _, _ := runner.attestNext(); !probed {
				t.Fatal("a due extender was not probed")
			}
		}
	}
	if len(log.lines) != 1 {
		t.Fatalf("six failed probes logged %q", log.lines)
	}

	clock.advance(extenderProbeFailureLogInterval)
	runners[0].attestNext()
	if len(log.lines) < 2 || !strings.Contains(log.lines[1], "network unreachable=5") {
		t.Fatalf("summary is %q", log.lines)
	}
}
