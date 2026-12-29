package connect

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// A peer is counted once, when its last session ends, and only if it was
// served and none of its sessions verified.
func TestTLSOnlyPeerCountedOncePerVisit(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := NewClientWithDefaults(ctx, NewId(), NewNoContractClientOob())
	defer client.Cancel()

	for _, test := range []struct {
		name             string
		served, verified bool
		want             int64
	}{
		{"served and never verified", true, false, 1},
		{"not served", false, false, 0},
		{"verified", true, true, 0},
	} {
		settings := DefaultEncryptionSettings()
		settings.Mode = EncryptionModeOpportunistic
		manager := NewEncryptionSessionManager(ctx, client, nil, settings)
		peerId := NewId()
		first := manager.Acquire(peerId, sequenceTlsRoleServer, false)
		second := manager.Acquire(peerId, sequenceTlsRoleServer, true)
		if test.served {
			first.noteServed()
		}
		if test.verified {
			second.stateLock.Lock()
			second.everVerified = true
			second.stateLock.Unlock()
		}
		first.Release()
		waitForSessionCount(t, manager, 1)
		if n := manager.PQECounts().TLSOnlyLifetime; n != 0 {
			t.Fatal(test.name, "counted while the peer was still here", n)
		}
		second.Release()
		waitForSessionCount(t, manager, 0)
		counts := manager.PQECounts()
		if counts.TLSOnlyLifetime != test.want || counts.PQELifetime != 0 || counts.ClasLifetime != 0 {
			t.Fatal(test.name, counts.TLSOnlyLifetime, counts.PQELifetime, counts.ClasLifetime)
		}
	}
}

// The live count is peers being served right now with no verified end to end
// session: a peer enters when application frames are delivered from it and
// leaves when any session of its visit verifies or its last session ends.
func TestTLSOnlyLiveCountTracksVisits(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := NewClientWithDefaults(ctx, NewId(), NewNoContractClientOob())
	defer client.Cancel()

	newManager := func() *EncryptionSessionManager {
		settings := DefaultEncryptionSettings()
		settings.Mode = EncryptionModeOpportunistic
		return NewEncryptionSessionManager(ctx, client, nil, settings)
	}
	live := func(m *EncryptionSessionManager) int64 {
		return m.PQECounts().ActiveTLSOnly
	}

	t.Run("tracker clamps at zero and snapshots", func(t *testing.T) {
		tr := newPQETracker()
		tr.NoteTLSOnlyLive(-1)
		if got := tr.Snapshot().ActiveTLSOnly; got != 0 {
			t.Fatalf("negative delta moved count to %d", got)
		}
		tr.NoteTLSOnlyLive(2)
		if got := tr.Snapshot().ActiveTLSOnly; got != 2 {
			t.Fatalf("count = %d, want 2", got)
		}
	})

	t.Run("enters on served and leaves on verify", func(t *testing.T) {
		m := newManager()
		peerId := NewId()
		s := m.Acquire(peerId, sequenceTlsRoleServer, false)
		if got := live(m); got != 0 {
			t.Fatal("counted before served", got)
		}
		s.noteServed()
		s.noteServed() // a later delivery does not double count
		if got := live(m); got != 1 {
			t.Fatal("after served", got)
		}
		m.noteSessionVerified(s)
		if got := live(m); got != 0 {
			t.Fatal("after verify", got)
		}
		s.Release()
		waitForSessionCount(t, m, 0)
		c := m.PQECounts()
		if c.ActiveTLSOnly != 0 || c.TLSOnlyLifetime != 0 {
			t.Fatal("verified peer counted", c.ActiveTLSOnly, c.TLSOnlyLifetime)
		}
	})

	t.Run("verify before served stays out", func(t *testing.T) {
		m := newManager()
		peerId := NewId()
		s := m.Acquire(peerId, sequenceTlsRoleServer, false)
		m.noteSessionVerified(s)
		s.noteServed()
		if got := live(m); got != 0 {
			t.Fatal("verified peer entered", got)
		}
		s.Release()
		waitForSessionCount(t, m, 0)
	})

	t.Run("stays while another session of the visit lives", func(t *testing.T) {
		m := newManager()
		peerId := NewId()
		first := m.Acquire(peerId, sequenceTlsRoleServer, false)
		second := m.Acquire(peerId, sequenceTlsRoleServer, true)
		first.noteServed()
		second.noteServed()
		if got := live(m); got != 1 {
			t.Fatal("two sessions of one peer", got)
		}
		first.Release()
		waitForSessionCount(t, m, 1)
		if got := live(m); got != 1 {
			t.Fatal("left with a session still live", got)
		}
		if got := m.PQECounts().TLSOnlyLifetime; got != 0 {
			t.Fatal("lifetime counted early", got)
		}
		second.Release()
		waitForSessionCount(t, m, 0)
		c := m.PQECounts()
		if c.ActiveTLSOnly != 0 || c.TLSOnlyLifetime != 1 {
			t.Fatal("after last session", c.ActiveTLSOnly, c.TLSOnlyLifetime)
		}
	})

	t.Run("verification seen at close removes the live peer", func(t *testing.T) {
		m := newManager()
		peerId := NewId()
		s := m.Acquire(peerId, sequenceTlsRoleServer, false)
		s.noteServed()
		s.stateLock.Lock()
		s.everVerified = true
		s.stateLock.Unlock()
		if got := live(m); got != 1 {
			t.Fatal("served", got)
		}
		s.Release()
		waitForSessionCount(t, m, 0)
		c := m.PQECounts()
		if c.ActiveTLSOnly != 0 || c.TLSOnlyLifetime != 0 {
			t.Fatal("verified at close", c.ActiveTLSOnly, c.TLSOnlyLifetime)
		}
	})

	t.Run("identity proof path removes the live peer", func(t *testing.T) {
		sess, _, peerId, peerPriv, cleanup := newTestSessionForIdentityProof(t)
		defer cleanup()
		manager := sess.manager
		manager.stateLock.Lock()
		manager.startVisitWithLock(peerId)
		manager.stateLock.Unlock()
		sess.noteServed()
		if got := live(manager); got != 1 {
			t.Fatal("served before proof", got)
		}
		sess.SetPeerClientPublicKey(peerPriv.Public().(ed25519.PublicKey))
		sess.receivePeerIdentityProof(ed25519.Sign(peerPriv, sess.epoch.tlsExporter))
		if got := live(manager); got != 0 {
			t.Fatal("still live after the identity proof", got)
		}
	})

	t.Run("peers counted separately", func(t *testing.T) {
		m := newManager()
		a, b := NewId(), NewId()
		sa := m.Acquire(a, sequenceTlsRoleServer, false)
		sb := m.Acquire(b, sequenceTlsRoleServer, false)
		sa.noteServed()
		sb.noteServed()
		if got := live(m); got != 2 {
			t.Fatal("two peers", got)
		}
		m.noteSessionVerified(sa)
		if got := live(m); got != 1 {
			t.Fatal("one verified", got)
		}
		sa.Release()
		sb.Release()
		waitForSessionCount(t, m, 0)
		c := m.PQECounts()
		if c.ActiveTLSOnly != 0 || c.TLSOnlyLifetime != 1 {
			t.Fatal("after both leave", c.ActiveTLSOnly, c.TLSOnlyLifetime)
		}
	})
}

// A visit whose epoch was verified and promoted stays verified even when a
// restart supersedes the epoch before the post-promotion check: it must not
// be counted as TLS-only.
func TestTLSOnlyVerifiedWhenEpochSupersededAfterPromotion(t *testing.T) {
	sess, _, _, peerPriv, cleanup := newTestSessionForIdentityProof(t)
	defer cleanup()

	original := sess.epoch
	replacement := &tlsHandshakeEpoch{handshakeDone: make(chan struct{})}
	sess.afterIdentityPromotedForTest = func() {
		sess.stateLock.Lock()
		sess.epoch = replacement
		sess.stateLock.Unlock()
	}
	peerPub := peerPriv.Public().(ed25519.PublicKey)
	proof := ed25519.Sign(peerPriv, original.tlsExporter)
	sess.receivePeerIdentityProof(proof)
	sess.SetPeerClientPublicKey(peerPub)

	sess.stateLock.Lock()
	defer sess.stateLock.Unlock()
	if sess.establishedEpoch != original {
		t.Fatalf("established epoch = %v, want the verified epoch promoted", sess.establishedEpoch)
	}
	if sess.epoch != replacement {
		t.Fatal("test did not supersede the epoch after promotion")
	}
	if !sess.everVerified {
		t.Fatal("verified promoted epoch did not mark the visit verified")
	}
}

// An epoch superseded before promotion still must not mark the visit verified.
func TestTLSOnlyEpochSupersededBeforePromotionNotVerified(t *testing.T) {
	sess, _, _, peerPriv, cleanup := newTestSessionForIdentityProof(t)
	defer cleanup()

	peerPub := peerPriv.Public().(ed25519.PublicKey)
	sess.SetPeerClientPublicKey(peerPub)
	stale := sess.epoch
	replacement := &tlsHandshakeEpoch{handshakeDone: make(chan struct{})}
	sess.stateLock.Lock()
	stale.pendingPeerIdentityProof = ed25519.Sign(peerPriv, stale.tlsExporter)
	sess.epoch = replacement
	sess.stateLock.Unlock()

	sess.maybeVerifyPendingPeerIdentityProof(stale)

	sess.stateLock.Lock()
	defer sess.stateLock.Unlock()
	if !stale.peerIdentityVerified {
		t.Fatal("stale epoch proof did not verify")
	}
	if sess.establishedEpoch != nil {
		t.Fatal("stale epoch was promoted")
	}
	if sess.everVerified {
		t.Fatal("superseded epoch marked the visit verified")
	}
}

// waitForSessionCount waits for session goroutines to finish their exit.
func waitForSessionCount(t *testing.T, manager *EncryptionSessionManager, count int) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		manager.stateLock.Lock()
		live := manager.liveSessionCount
		manager.stateLock.Unlock()
		if live == count {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("sessions", live, "want", count)
		}
	}
}

// The premise, end to end: a consumer with encryption off and an opportunistic
// provider. The provider counts neither post-quantum nor classical, and counts
// the peer as TLS only once it leaves.
func TestTLSOnlyConsumerWithEncryptionOff(t *testing.T) {
	resetBackendDegradedState()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	consumerId, providerId := NewId(), NewId()
	consumerSend, providerSend := make(chan []byte), make(chan []byte)
	_, providerReceive := newConditioner(ctx, consumerSend)
	_, consumerReceive := newConditioner(ctx, providerSend)

	makeSettings := func(mode EncryptionMode) *ClientSettings {
		s := DefaultClientSettings()
		s.SendBufferSettings.AckTimeout = 30 * time.Second
		s.ReceiveBufferSettings.IdleTimeout = time.Second
		// a session outlives its sequences by this long
		s.EncryptionSettings.IdleTimeout = time.Second
		s.EncryptionSettings.Mode = mode
		s.EncryptionSettings.EncryptionControlUseCompanion = false
		return s
	}
	var consumer, provider *Client
	oob := func(sourceId Id, destination **Client) *grantingClientOob {
		return &grantingClientOob{
			sourceId: sourceId,
			settings: DefaultContractManagerSettings(),
			destSecretKey: func(Id) ([]byte, bool) {
				return (*destination).ContractManager().GetProvideSecretKey(protocol.ProvideMode_Network)
			},
			destClientPublicKey: func(Id) []byte {
				return (*destination).ClientKeyManager().PublicKey()
			},
		}
	}
	consumer = NewClient(ctx, consumerId, oob(consumerId, &provider), makeSettings(EncryptionModeOff))
	defer consumer.Cancel()
	provider = NewClient(ctx, providerId, oob(providerId, &consumer), makeSettings(EncryptionModeOpportunistic))
	defer provider.Cancel()
	for _, side := range []struct {
		client        *Client
		send, receive chan []byte
	}{{consumer, consumerSend, consumerReceive}, {provider, providerSend, providerReceive}} {
		side.client.RouteManager().UpdateTransport(newDataGatewayTransport(), []Route{side.send})
		side.client.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{side.receive})
		blackholeControlId(ctx, side.client.RouteManager())
		side.client.ContractManager().SetProvideModes(map[protocol.ProvideMode]bool{protocol.ProvideMode_Network: true})
	}

	var got int64
	provider.AddReceiveCallback(func(_ TransferPath, frames []*protocol.Frame, _ Peer) {
		countTlsOnlyFrames(frames, &got)
	})
	for i := range 3 {
		frame, err := ToFrame(&protocol.SimpleMessage{Content: fmt.Sprint(i)}, DefaultProtocolVersion)
		if err != nil {
			t.Fatal(err)
		}
		consumer.Send(frame, DestinationId(providerId), func(error) {})
	}
	wait := func(what string, done func() bool) {
		for !done() {
			select {
			case <-ctx.Done():
				t.Fatal(what, provider.EncryptionSessionManager().PQECounts())
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
	wait("not delivered", func() bool { return atomic.LoadInt64(&got) == 3 })
	wait("not live counted", func() bool {
		return provider.EncryptionSessionManager().PQECounts().ActiveTLSOnly == 1
	})
	// the provider's receive sequence idles out and releases the session
	wait("not counted", func() bool {
		return provider.EncryptionSessionManager().PQECounts().TLSOnlyLifetime == 1
	})
	counts := provider.EncryptionSessionManager().PQECounts()
	if counts.PQELifetime != 0 || counts.ClasLifetime != 0 {
		t.Fatal("counted as encrypted", counts.PQELifetime, counts.ClasLifetime)
	}
	if counts.ActiveTLSOnly != 0 {
		t.Fatal("still counted live after leaving", counts.ActiveTLSOnly)
	}
}

func countTlsOnlyFrames(frames []*protocol.Frame, count *int64) {
	for _, frame := range frames {
		if message, err := FromFrame(frame); err == nil {
			if _, ok := message.(*protocol.SimpleMessage); ok {
				atomic.AddInt64(count, 1)
			}
		}
	}
}

// A late report from a session that already left must not change the count of
// the same peer's next visit.
func TestTLSOnlyLateReportIgnoredByNextVisit(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := NewClientWithDefaults(ctx, NewId(), NewNoContractClientOob())
	defer client.Cancel()
	settings := DefaultEncryptionSettings()
	settings.Mode = EncryptionModeOpportunistic
	manager := NewEncryptionSessionManager(ctx, client, nil, settings)
	peerId := NewId()
	old := manager.Acquire(peerId, sequenceTlsRoleServer, false)
	old.Release()
	waitForSessionCount(t, manager, 0)
	next := manager.Acquire(peerId, sequenceTlsRoleServer, false)
	defer next.Release()
	old.noteServed()
	if n := manager.PQECounts().ActiveTLSOnly; n != 0 {
		t.Fatal("late served report counted for the next visit", n)
	}
	next.noteServed()
	manager.noteSessionVerified(old)
	if n := manager.PQECounts().ActiveTLSOnly; n != 1 {
		t.Fatal("late verified report hid the next visit", n)
	}
}

// A peer counts live again when its verified session closes and an unverified
// one stays. The count made when it leaves still skips a visit that verified.
func TestTLSOnlyLiveReturnsWhenVerifiedSessionCloses(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := NewClientWithDefaults(ctx, NewId(), NewNoContractClientOob())
	defer client.Cancel()
	settings := DefaultEncryptionSettings()
	settings.Mode = EncryptionModeOpportunistic
	manager := NewEncryptionSessionManager(ctx, client, nil, settings)
	peerId := NewId()
	verified := manager.Acquire(peerId, sequenceTlsRoleServer, false)
	plain := manager.Acquire(peerId, sequenceTlsRoleServer, true)
	manager.noteSessionVerified(verified)
	manager.noteSessionVerified(verified)
	plain.noteServed()
	if n := manager.PQECounts().ActiveTLSOnly; n != 0 {
		t.Fatal("counted beside a verified session", n)
	}
	verified.Release()
	waitForSessionCount(t, manager, 1)
	if n := manager.PQECounts().ActiveTLSOnly; n != 1 {
		t.Fatal("hidden after the verified session closed", n)
	}
	plain.Release()
	waitForSessionCount(t, manager, 0)
	if c := manager.PQECounts(); c.ActiveTLSOnly != 0 || c.TLSOnlyLifetime != 0 {
		t.Fatal("after the visit", c.ActiveTLSOnly, c.TLSOnlyLifetime)
	}
}

// A session that closes between promotion and the open report counts as opened
// and does not stay in the active count.
func TestCloseDuringPromotionLeavesNoActiveSession(t *testing.T) {
	sess, _, _, peerPriv, cleanup := newTestSessionForIdentityProof(t)
	defer cleanup()
	sess.afterIdentityPromotedForTest = func() { sess.close() }
	sess.SetPeerClientPublicKey(peerPriv.Public().(ed25519.PublicKey))
	sess.receivePeerIdentityProof(ed25519.Sign(peerPriv, sess.epoch.tlsExporter))
	c := sess.manager.PQECounts()
	if c.ActivePQE+c.ActiveClas != 0 || c.PQELifetime+c.ClasLifetime != 1 {
		t.Fatalf("active %d/%d opened %d/%d, want none active and one opened", c.ActivePQE, c.ActiveClas, c.PQELifetime, c.ClasLifetime)
	}
}

// The active count follows the family a rekey negotiated, and the close takes
// the session out of that family. The test epoch has no curve, so it reads as
// classical.
func TestActiveFamilyFollowsRekey(t *testing.T) {
	sess, _, _, peerPriv, cleanup := newTestSessionForIdentityProof(t)
	defer cleanup()
	sess.stateLock.Lock()
	sess.pqeOpenReported, sess.pqeWasOpen = true, true
	sess.stateLock.Unlock()
	sess.manager.notePqeSession(true)
	sess.SetPeerClientPublicKey(peerPriv.Public().(ed25519.PublicKey))
	sess.receivePeerIdentityProof(ed25519.Sign(peerPriv, sess.epoch.tlsExporter))
	c := sess.manager.PQECounts()
	if c.ActivePQE != 0 || c.ActiveClas != 1 || c.PQELifetime != 1 || c.ClasLifetime != 0 {
		t.Fatalf("after rekey active %d/%d opened %d/%d, want 0/1 and 1/0", c.ActivePQE, c.ActiveClas, c.PQELifetime, c.ClasLifetime)
	}
	sess.close()
	if c := sess.manager.PQECounts(); c.ActivePQE+c.ActiveClas != 0 {
		t.Fatalf("after close active %d/%d", c.ActivePQE, c.ActiveClas)
	}
}
