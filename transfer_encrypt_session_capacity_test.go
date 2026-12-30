package connect

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func newEncryptionSessionCapacityClient(t *testing.T, maxSessionCount int) (*Client, *EncryptionSessionManager) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	settings := DefaultClientSettings()
	settings.Log = NewNoopLogger()
	settings.EncryptionSettings.Mode = EncryptionModeOpportunistic
	settings.EncryptionSettings.MaxSessionCount = maxSessionCount
	settings.EncryptionSettings.IdleTimeout = 300 * time.Second
	client := NewClient(ctx, NewId(), &closeReportTestOob{}, settings)
	t.Cleanup(func() {
		client.Close()
		cancel()
	})
	return client, client.EncryptionSessionManager()
}

func encryptionSessionCapacityCounts(manager *EncryptionSessionManager) (sessionCount int, liveSessionCount int) {
	manager.stateLock.Lock()
	defer manager.stateLock.Unlock()
	return len(manager.sessions), manager.liveSessionCount
}

func encryptionSessionVisitCount(manager *EncryptionSessionManager, peerId Id) int {
	manager.stateLock.Lock()
	defer manager.stateLock.Unlock()
	if visit := manager.visits[peerId]; visit != nil {
		return visit.sessions
	}
	return 0
}

func TestEncryptionSessionLimitRetiresLeastRecentlyActiveIdleSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, mgr := newEncryptionSessionCapacityClient(t, 3)

		p1, p2, p3, p4, p5 := NewId(), NewId(), NewId(), NewId(), NewId()

		// Create 3 sessions: p1 (idle oldest), p2 (idle newer), p3 (referenced).
		s1 := mgr.Acquire(p1, sequenceTlsRoleServer, false)
		s2 := mgr.Acquire(p2, sequenceTlsRoleServer, false)
		s3 := mgr.Acquire(p3, sequenceTlsRoleServer, false)
		if s1 == nil || s2 == nil || s3 == nil {
			t.Fatalf("expected initial 3 sessions to be admitted")
		}

		// Release s1 and s2 so both are idle with distinct lastActivityTime; keep s3 referenced.
		s1.Release()
		s1.stateLock.Lock()
		s1.lastActivityTime = time.Now().Add(-2 * time.Minute)
		s1.stateLock.Unlock()

		s2.Release()
		s2.stateLock.Lock()
		s2.lastActivityTime = time.Now().Add(-1 * time.Minute)
		s2.stateLock.Unlock()

		// Admitting p4 at limit=3 must retire s1 (oldest idle), keeping s2 and s3.
		s4 := mgr.Acquire(p4, sequenceTlsRoleServer, false)
		if s4 == nil {
			t.Fatalf("expected p4 to retire oldest idle session s1")
		}
		if mgr.Lookup(p1, sequenceTlsRoleServer, false) != nil {
			t.Fatalf("expected s1 to be retired from sessions map")
		}
		if mgr.Lookup(p2, sequenceTlsRoleServer, false) == nil {
			t.Fatalf("expected s2 to remain")
		}

		// Admitting p5 at limit=3 must retire s2 (remaining idle).
		s5 := mgr.Acquire(p5, sequenceTlsRoleServer, false)
		if s5 == nil {
			t.Fatalf("expected p5 to retire idle session s2")
		}
		if mgr.Lookup(p2, sequenceTlsRoleServer, false) != nil {
			t.Fatalf("expected s2 to be retired from sessions map")
		}

		// Now all 3 live sessions (s3, s4, s5) are referenced: a 6th peer must be refused.
		if s6 := mgr.Acquire(NewId(), sequenceTlsRoleServer, false); s6 != nil {
			t.Fatalf("expected refusal when all 3 sessions are referenced")
		}

		// Releasing s3 makes room for a new peer immediately.
		s3.Release()
		s6 := mgr.Acquire(NewId(), sequenceTlsRoleServer, false)
		if s6 == nil {
			t.Fatalf("expected admission after releasing s3")
		}
		s4.Release()
		s5.Release()
		s6.Release()
	})
}

func TestEncryptionSessionLimitPreservesEstablishedSessionBeforeIdleTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, mgr := newEncryptionSessionCapacityClient(t, 2)
		p1, p2, p3 := NewId(), NewId(), NewId()

		s1 := mgr.Acquire(p1, sequenceTlsRoleServer, false)
		s2 := mgr.Acquire(p2, sequenceTlsRoleServer, false)
		if s1 == nil || s2 == nil {
			t.Fatalf("expected initial 2 sessions to be admitted")
		}

		// Let each supervisor take its first idle check now. With the test clock
		// stopped they stay parked on the IdleTimeout timer, so only the capacity
		// path sees the backdating below.
		synctest.Wait()

		// Mark s1 as established and unreferenced, but still within IdleTimeout.
		s1.Release()
		s1.stateLock.Lock()
		s1.establishedEpoch = &tlsHandshakeEpoch{}
		s1.lastActivityTime = time.Now().Add(-1 * time.Minute)
		s1.stateLock.Unlock()

		// Capacity retirement must not drop an established session before IdleTimeout.
		if s3 := mgr.Acquire(p3, sequenceTlsRoleServer, false); s3 != nil {
			t.Fatalf("expected refusal while established session s1 is within IdleTimeout")
		}
		if mgr.Lookup(p1, sequenceTlsRoleServer, false) != s1 {
			t.Fatalf("expected established session s1 to remain registered before IdleTimeout")
		}

		// Once IdleTimeout elapses, s1 may be retired for capacity.
		s1.stateLock.Lock()
		s1.lastActivityTime = time.Now().Add(-6 * time.Minute)
		s1.stateLock.Unlock()

		s3 := mgr.Acquire(p3, sequenceTlsRoleServer, false)
		if s3 == nil {
			t.Fatalf("expected admission once established session s1 exceeded IdleTimeout")
		}
		if mgr.Lookup(p1, sequenceTlsRoleServer, false) != nil {
			t.Fatalf("expected expired established session s1 to be retired")
		}
		mgr.stateLock.Lock()
		capacityRetired := s1.capacityRetired
		mgr.stateLock.Unlock()
		if !capacityRetired {
			t.Fatal("expected s1 to be retired for capacity, not by its idle reaper")
		}
		if sessionCount, liveSessionCount := encryptionSessionCapacityCounts(mgr); sessionCount != 2 || liveSessionCount != 2 {
			t.Fatalf("%d sessions and %d live after retiring the expired session, want 2 and 2", sessionCount, liveSessionCount)
		}
		s2.Release()
		s3.Release()
	})
}

// Every way a session leaves the sessions map frees its capacity slot and ends
// its visit in the same step. The removed session's supervisor is held before
// its cleanup, so nothing it does later can make room for the next session,
// and once released it must not count that session out.
func TestEncryptionSessionRemovalFreesCapacitySlot(t *testing.T) {
	for _, test := range []struct {
		name        string
		idleTimeout time.Duration
		remove      func(t *testing.T, manager *EncryptionSessionManager, session *peerEncryptionSession)
	}{
		{
			name:        "idle reap",
			idleTimeout: 300 * time.Second,
			remove: func(t *testing.T, manager *EncryptionSessionManager, session *peerEncryptionSession) {
				session.Release()
				// the supervisor takes its idle check while the session is
				// fresh, which leaves the reap below to this goroutine
				synctest.Wait()
				session.stateLock.Lock()
				session.lastActivityTime = time.Now().Add(-6 * time.Minute)
				session.stateLock.Unlock()
				if !session.CancelIfIdle() {
					t.Fatal("expected the idle session to be reaped past IdleTimeout")
				}
			},
		},
		{
			name: "immediate release",
			remove: func(t *testing.T, manager *EncryptionSessionManager, session *peerEncryptionSession) {
				session.Release()
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				_, manager := newEncryptionSessionCapacityClient(t, 1)
				synctest.Wait()
				manager.settings.IdleTimeout = test.idleTimeout
				held := make(chan struct{})
				releaseHeld := sync.OnceFunc(func() { close(held) })
				defer releaseHeld()
				manager.beforeWorkerDoneForTest = func(name string) {
					if name == "encryption session" {
						<-held
					}
				}

				peer := NewId()
				session := manager.Acquire(peer, sequenceTlsRoleServer, false)
				if session == nil {
					t.Fatal("expected first session to be admitted")
				}
				synctest.Wait()
				test.remove(t, manager, session)

				if sessionCount, liveSessionCount := encryptionSessionCapacityCounts(manager); sessionCount != 0 || liveSessionCount != 0 {
					t.Fatalf("%d sessions and %d live after the removal, want 0 and 0", sessionCount, liveSessionCount)
				}
				if visitSessions := encryptionSessionVisitCount(manager, peer); visitSessions != 0 {
					t.Fatalf("the peer's visit holds %d sessions after the removal, want 0", visitSessions)
				}
				next := manager.Acquire(peer, sequenceTlsRoleServer, false)
				if next == nil || next == session {
					t.Fatal("a new session was refused at the limit after the removal")
				}

				releaseHeld()
				synctest.Wait()
				if sessionCount, liveSessionCount := encryptionSessionCapacityCounts(manager); sessionCount != 1 || liveSessionCount != 1 {
					t.Fatalf("%d sessions and %d live after the late cleanup, want 1 and 1", sessionCount, liveSessionCount)
				}
				if visitSessions := encryptionSessionVisitCount(manager, peer); visitSessions != 1 {
					t.Fatalf("the peer's visit holds %d sessions after the late cleanup, want 1", visitSessions)
				}
				next.Release()
			})
		})
	}
}
