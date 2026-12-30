package connect

import (
	"errors"
	"testing"
	"time"
)

func TestHeartbeatCallsAWeekOfflineDead(t *testing.T) {
	ResetProxyHealthForTesting()
	t.Cleanup(ResetProxyHealthForTesting)
	NoteLiveProxyHealth("a:1", "offline", time.Now().Add(-8*24*time.Hour))
	report := ProxyHealthHeartbeat(false)
	if len(report.Dead) != 1 || len(report.Degraded) != 0 {
		t.Fatalf("dead %v degraded %v, want it dead as the snapshot says", report.Dead, report.Degraded)
	}
}

func TestPoolSnapshotListsWaitsAndFailedLogins(t *testing.T) {
	ResetProxyHealthForTesting()
	t.Cleanup(ResetProxyHealthForTesting)
	RegisterProxy(1, "a:1", "a:1")
	RegisterProxy(2, "b:1", "b:1")
	markProxyParked(1, true)
	NoteProxyLogin(2, errors.New("auth failed"))
	s := ProxyPoolSnapshotExcluding(nil)
	if len(s.Connecting) != 2 || len(s.Waiting) != 1 || len(s.LoginFailing) != 1 {
		t.Fatalf("connecting %v waiting %v failing %v", s.Connecting, s.Waiting, s.LoginFailing)
	}
}

// The log calls a return after a client limit hold a connection, as the
// lifetime counters do.
func TestHeartbeatDoesNotCallAHoldReleaseARecovery(t *testing.T) {
	ResetProxyHealthForTesting()
	t.Cleanup(ResetProxyHealthForTesting)
	RegisterProxy(1, "a:1", "a:1")
	markProxyUp(1)
	ProxyHealthHeartbeat(false)

	backoff := NewClientLimitBackoff()
	SetProxyClientLimitBackoff(1, "a:1", backoff)
	backoff.status.Set(ClientLimitStatus{Exceeded: true, RetryTime: time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)})
	markProxyDown(1)
	ProxyHealthHeartbeat(false)
	backoff.status.Set(ClientLimitStatus{})
	markProxyUp(1)

	report := ProxyHealthHeartbeat(false)
	if len(report.Recovered) != 1 || report.Recovered[0].After != 0 {
		t.Fatalf("recovered = %+v, want one connection without a down time", report.Recovered)
	}
}

func TestNewIdentityInASlotDoesNotRecover(t *testing.T) {
	ResetProxyHealthForTesting()
	t.Cleanup(ResetProxyHealthForTesting)
	RegisterProxy(1, "a:1", "a:1")
	markProxyUp(1)
	markProxyDown(1)
	RegisterProxy(1, "b:1", "b:1")
	markProxyUp(1)
	if recovered, _ := ProxyRecoveryEvents(); recovered != 0 {
		t.Fatalf("recovered = %d, want 0: b:1 was never down", recovered)
	}
}
