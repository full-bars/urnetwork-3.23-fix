package connect

import (
	"context"
	"testing"
	"time"
)

// A candidate limited with Retry-After keeps its deadline while it leaves the
// window: coming back before the deadline must not probe it again.
func TestExtenderProbeAttestationRetrySurvivesWindowChange(t *testing.T) {
	probes := &testLatencyProbes{}
	networkClient, directory, _ := newTestReportingProbeClient(t, probes, "192.0.2.10", "192.0.2.11")
	clock := newTestClock()
	directory.settings.Now = clock.Now
	candidateA := testCandidateByIp(t, directory, "192.0.2.10")
	candidateB := testCandidateByIp(t, directory, "192.0.2.11")
	directory.RecordLatency(candidateA.Ip, 10*time.Millisecond, false)
	directory.RecordLatency(candidateB.Ip, 30*time.Millisecond, false)

	settings := ExtenderProbeAttestationSettingsFor(networkClient.settings)
	settings.Now = clock.Now
	settings.ProbeInterval = 0
	settings.WindowCount = 1
	retryAfter := time.Hour
	probedIps := []string{}
	settings.ProbeLatency = func(ctx context.Context, extenderConfig *ExtenderConfig, attestor *ExtenderProbeAttestor) (*ExtenderLatencyProbe, error) {
		probedIps = append(probedIps, extenderConfig.Ip.String())
		if extenderConfig.Ip.String() == candidateA.Ip.String() {
			return nil, &ExtenderLimitedError{RetryAfter: retryAfter}
		}
		return probes.probe(ctx, extenderConfig, attestor)
	}
	probeAttestation := NewExtenderProbeAttestation(t.Context(), directory, nil, settings)
	t.Cleanup(probeAttestation.Close)
	attestor, _ := newTestProbeAttestor(t)
	probeAttestation.Add(attestor, newTestPingReporter(t, newTestPingPosts(), nil))

	answerTime := clock.Now()
	if probed, _, _ := probeAttestation.attestNext(); !probed {
		t.Fatal("nothing was probed")
	}
	if len(probedIps) != 1 || probedIps[0] != candidateA.Ip.String() {
		t.Fatalf("probed %v, want candidate A first", probedIps)
	}

	// latency changes move B into the single window slot
	directory.RecordLatency(candidateA.Ip, 40*time.Millisecond, false)
	directory.RecordLatency(candidateB.Ip, 5*time.Millisecond, false)
	if probed, _, _ := probeAttestation.attestNext(); !probed || probedIps[len(probedIps)-1] != candidateB.Ip.String() {
		t.Fatalf("probed %v, want candidate B in the window", probedIps)
	}

	// A returns to the window before its Retry-After has passed
	directory.RecordLatency(candidateA.Ip, 10*time.Millisecond, false)
	directory.RecordLatency(candidateB.Ip, 50*time.Millisecond, false)
	probed, dueTime, _ := probeAttestation.attestNext()
	if probed {
		t.Fatalf("limited candidate A was probed again before Retry-After: %v", probedIps)
	}
	if want := answerTime.Add(retryAfter); !dueTime.Equal(want) {
		t.Fatalf("next due = %s, want %s", dueTime.Sub(answerTime), retryAfter)
	}
}

// An extender's Retry-After counts from its answer, so a slow probe that is
// limited comes due that long after the probe ended, not after it began.
func TestExtenderProbeAttestationRetryCountsFromTheAnswer(t *testing.T) {
	probes := &testLatencyProbes{}
	networkClient, directory, _ := newTestReportingProbeClient(t, probes, "192.0.2.10")
	clock := newTestClock()
	directory.settings.Now = clock.Now
	directory.RecordLatency(testCandidateByIp(t, directory, "192.0.2.10").Ip, 10*time.Millisecond, false)

	settings := ExtenderProbeAttestationSettingsFor(networkClient.settings)
	settings.Now = clock.Now
	settings.ProbeInterval = 0
	retryAfter := 2 * settings.RetryTimeout
	var answerTime time.Time
	settings.ProbeLatency = func(context.Context, *ExtenderConfig, *ExtenderProbeAttestor) (*ExtenderLatencyProbe, error) {
		clock.advance(20 * time.Second)
		answerTime = clock.Now()
		return nil, &ExtenderLimitedError{RetryAfter: retryAfter}
	}
	// driven step by step: the loop never runs
	probeAttestation := NewExtenderProbeAttestation(t.Context(), directory, nil, settings)
	t.Cleanup(probeAttestation.Close)
	attestor, _ := newTestProbeAttestor(t)
	probeAttestation.Add(attestor, newTestPingReporter(t, newTestPingPosts(), nil))

	if probed, _, _ := probeAttestation.attestNext(); !probed {
		t.Fatal("nothing was probed")
	}
	probed, dueTime, _ := probeAttestation.attestNext()
	if probed || !dueTime.Equal(answerTime.Add(retryAfter)) {
		t.Fatalf("probed = %t, due %s after the answer, expected %s", probed, dueTime.Sub(answerTime), retryAfter)
	}
}
